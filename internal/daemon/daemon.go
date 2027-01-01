// Package daemon puts the parts of onejob together and runs them.
package daemon

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sync"

	"github.com/jimeh/onejob/internal/access/ssh"
	"github.com/jimeh/onejob/internal/compute"
	"github.com/jimeh/onejob/internal/compute/vm"
	"github.com/jimeh/onejob/internal/compute/vm/krystal"
	"github.com/jimeh/onejob/internal/config"
	"github.com/jimeh/onejob/internal/jobs/github"
	"github.com/jimeh/onejob/internal/pool"
)

// Daemon is a pool with everything that it needs.
type Daemon struct {
	log     *slog.Logger
	pool    *pool.Pool
	jobs    map[string]pool.Jobs
	keyFile string
	// tasks run next to the pool. They end when they are done or ctx is canceled.
	tasks []func(ctx context.Context)
}

// New checks what the parts say about the config. It sends no request and changes
// nothing.
func New(cfg config.Config, log *slog.Logger) (*Daemon, error) {
	var problems []error
	access, err := ssh.New(cfg.SSH)
	if err != nil {
		problems = append(problems, err)
	}
	var publicKey []byte // stays empty if there is a problem, and is then not used
	if access != nil {
		publicKey = access.PublicKey()
	}

	// The config stays as it is.
	var tasks []func(context.Context)
	services, providers := maps.Clone(cfg.Pool.Compute), maps.Clone(cfg.Pool.Jobs)
	for _, name := range slices.Sorted(maps.Keys(cfg.Krystal)) {
		settings := cfg.Krystal[name]
		settings.Installation = compute.InstallationTag(publicKey)
		settings.AllowedSources = cfg.SSH.AllowedSources
		settings.Port = cmp.Or(cfg.SSH.Port, ssh.DefaultPort)
		settings.Logger = log.With("compute", name)
		driver, err := krystal.New(settings)
		if err != nil {
			problems = append(problems, fmt.Errorf("compute config %q: %w", name, err))
			continue
		}
		service := services[name]
		service.Provider = vm.New(driver, access)
		services[name] = service
		tasks = append(tasks, driver.Prepare)
	}
	for _, name := range slices.Sorted(maps.Keys(cfg.GitHub)) {
		settings := cfg.GitHub[name]
		settings.Logger = log.With("jobs", name)
		provider, err := github.New(settings)
		if err != nil {
			problems = append(problems, fmt.Errorf("jobs provider %q: %w", name, err))
			continue
		}
		j := providers[name]
		j.Provider = provider
		providers[name] = j
	}
	if len(problems) > 0 {
		return nil, errors.Join(problems...)
	}
	cfg.Pool.Compute, cfg.Pool.Jobs, cfg.Pool.Logger = services, providers, log
	return newDaemon(cfg.Pool, cfg.KeyFile, tasks)
}

func newDaemon(cfg pool.Config, keyFile string, tasks []func(context.Context)) (*Daemon, error) {
	p, err := pool.New(cfg)
	if err != nil {
		return nil, err
	}
	return &Daemon{log: cfg.Logger, pool: p, jobs: cfg.Jobs, keyFile: keyFile, tasks: tasks}, nil
}

var errEnded = errors.New("a jobs provider ended although it should run")

// Run serves jobs until ctx is canceled, and then returns once all calls in progress
// have ended. Machines and their jobs go on. It must be called only once.
func (d *Daemon) Run(ctx context.Context) error {
	unlock, err := d.lock()
	if err != nil {
		return err
	}
	defer unlock()

	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	d.log.Info("onejob has started")
	var parts sync.WaitGroup
	parts.Go(func() { d.pool.Run(ctx) })
	for _, task := range d.tasks {
		parts.Go(func() { task(ctx) })
	}
	for name, j := range d.jobs {
		parts.Go(func() {
			err := j.Provider.Run(ctx, d.pool.For(name))
			if ctx.Err() == nil {
				// Without it, its queues would get no machines anymore.
				d.log.Error("the jobs provider ended although it should run", "jobs", name, "error", err)
				cancel(errEnded)
			}
		})
	}

	<-ctx.Done()
	d.log.Info("stopping: jobs that run go on, and onejob waits for its calls in progress")
	parts.Wait()
	d.log.Info("onejob has stopped")
	if errors.Is(context.Cause(ctx), errEnded) {
		return errEnded
	}
	return nil
}
