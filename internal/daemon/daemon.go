// Package daemon puts the parts of onejob together and runs them.
package daemon

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"os"
	"sync"
	"time"

	"github.com/jimeh/onejob/internal/config"
	"github.com/jimeh/onejob/internal/jobs"
	"github.com/jimeh/onejob/internal/pool"
)

// Daemon is a pool with everything that it needs.
type Daemon struct {
	// Version is what the status says about the program. Listen listens where the status is
	// answered, and nobody can ask for it if it is nil. Both must be set before Run.
	Version string
	Listen  func() (net.Listener, error)

	log  *slog.Logger
	pool *pool.Pool
	// collector and shown are for the status and the health check.
	collector *collector
	shown     shown
	// listenTCP and listenDelay are only different in tests.
	listenTCP   func(netip.AddrPort) (net.Listener, error)
	listenDelay time.Duration
	// Only the goroutine of Run uses the rest.

	// parts are those of the config in use.
	parts *parts
	// drivers and providers have the last part that there was of each name since the
	// start, also if the config does not have it anymore. A provider stays for good, and a
	// driver until another one takes over.
	drivers   map[string]*computePart
	providers map[string]*jobsPart
	// key is the locked file with the SSH key, or nil if it could not be locked.
	key *os.File
}

// New checks what the parts say about the config. It sends no request and changes
// nothing.
func New(cfg config.Config, log *slog.Logger) (*Daemon, error) {
	p, err := build(cfg, log)
	if err != nil {
		return nil, err
	}
	return newDaemon(p, log)
}

func newDaemon(p *parts, log *slog.Logger) (*Daemon, error) {
	cfg := p.pool
	cfg.Logger = log
	made, err := pool.New(cfg)
	if err != nil {
		return nil, err
	}
	d := &Daemon{
		log: log, pool: made, parts: p, drivers: maps.Clone(p.compute), providers: maps.Clone(p.jobs),
		listenTCP: listenTCP, listenDelay: listenDelay,
	}
	d.collector = newCollector(d.collect)
	d.shown.config = p.pool
	return d, nil
}

var errEnded = errors.New("a jobs provider ended although it should run")

// Run serves jobs until ctx is canceled, and then returns once all calls in progress
// have ended. Machines and their jobs go on. It must be called only once.
//
// For each signal, it applies what has changed in the config that load returns, next to
// its warnings. If there is an error, the config in use stays. Nothing else reloads, so
// there is never more than one reload at a time. If the channel has a buffer of one, all
// signals during a reload lead to a single one after it.
func (d *Daemon) Run(
	ctx context.Context, signals <-chan os.Signal, load func() (config.Config, []string, error),
) error {
	key, err := d.lock(d.parts.config.KeyFile)
	if err != nil {
		return err
	}
	d.key = key
	defer func() { _ = d.key.Close() }()

	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	started := time.Now()
	d.shown.update(func(f *facts) { f.started = started })
	if d.Listen != nil {
		defer d.startServer("status", d.Listen, http.HandlerFunc(d.answerStatus)).stop()
	}
	health := healthCheck{daemon: d, handler: d.newHealth(ctx, started)}
	health.update()
	defer health.stop()
	d.log.Info("onejob has started")
	var running sync.WaitGroup
	running.Go(func() { d.pool.Run(ctx) })
	prepare := func(c *computePart) {
		ctx, stop := context.WithCancel(ctx)
		c.stop = stop
		running.Go(func() {
			defer stop()
			c.driver.Prepare(ctx)
		})
	}
	serve := func(name string, provider jobs.Provider) {
		running.Go(func() {
			err := provider.Run(ctx, d.pool.For(name))
			if ctx.Err() == nil {
				// Without it, its queues would get no machines anymore.
				d.log.Error("the jobs provider ended although it should run", "jobs", name, "error", err)
				cancel(errEnded)
			}
		})
	}
	for _, c := range d.parts.compute {
		prepare(c)
	}
	for name, j := range d.parts.pool.Jobs {
		serve(name, j.Provider)
	}

	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
		case <-signals:
			added := d.reload(ctx, load)
			for _, c := range added.compute {
				prepare(c)
			}
			for name, j := range added.jobs {
				serve(name, j.provider)
			}
			health.update()
		}
	}
	stopping, unreachable := time.Now(), d.unreachable()
	d.shown.update(func(f *facts) { f.stopping, f.unreachable = stopping, unreachable })
	d.log.Info("stopping: jobs that run go on, and onejob waits for its calls in progress")
	running.Wait()
	d.log.Info("onejob has stopped")
	if errors.Is(context.Cause(ctx), errEnded) {
		return errEnded
	}
	return nil
}
