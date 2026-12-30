// Package pool shares a limited number of machines between all queues.
package pool

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/jimeh/onejob/internal/access"
	"github.com/jimeh/onejob/internal/compute"
	"github.com/jimeh/onejob/internal/jobs"
)

// Config is the configuration of a Pool. A duration of zero means its default.
type Config struct {
	// Min is the number of idle machines to keep waiting.
	Min int
	// Max is the number of machines that may exist in total.
	Max int
	// UserData is the cloud-init user data of every machine.
	UserData string

	// Interval is the time between two looks at the machines, and the time
	// before a failed call is repeated. The default is 10 seconds.
	Interval time.Duration
	// CallTimeout limits one call to a provider. The default is 1 minute.
	CallTimeout time.Duration
	// CreateGrace is how long a machine may take to be listed after the call
	// that creates it returned. The default is 2 minutes.
	CreateGrace time.Duration
	// ReadyTimeout is how long a new machine may take to become ready before it
	// is replaced. The default is 10 minutes.
	ReadyTimeout time.Duration
	// MaxIdle is the age at which a machine that no queue got is replaced. It
	// leaves a job at least MaxLifetime - MaxIdle if it is picked up at once. The
	// default is 4 hours.
	MaxIdle time.Duration
	// MaxLifetime is the age at which every machine is deleted, even if it has a
	// job. The default is 12 hours.
	MaxLifetime time.Duration
	// RetireAfter is how long a queue must have more runners than jobs before
	// one is retired. The default is 1 minute.
	RetireAfter time.Duration

	// Logger is where the pool reports what it does. The default discards it.
	Logger *slog.Logger
}

// Pool decides how many machines exist and which queue gets one.
type Pool struct {
	cfg     Config
	log     *slog.Logger
	compute compute.Provider
	jobs    jobs.Provider
	access  access.Provider

	wake  chan struct{}
	calls sync.WaitGroup

	// mu guards everything below. It is never held during a call to a provider,
	// so SetDemand and Capacity always return at once.
	mu       sync.Mutex
	machines []*machine // in the order in which they became known
	queues   []*queue   // only those that reported their demand
	places   int        // the last place given out in the line of queues
	listing  bool       // a List is in progress
	listed   bool       // a List has succeeded
	// deleted holds the IDs of machines deleted since the last List began. That
	// List may still show them.
	deleted map[string]bool
}

var _ jobs.Pool = (*Pool)(nil)

// queue is what the pool knows about one queue.
type queue struct {
	name   string
	demand int
	// place is the position in the line of queues that wait for a machine. The
	// lowest one is next, and 0 is a queue that does not wait.
	place int
	// retryAt is when NewRunner may be called again after it failed.
	retryAt time.Time
	// surplusSince is when the queue got more runners than jobs. It is zero if
	// it does not have more.
	surplusSince time.Time
}

// New returns a pool that does nothing until Run is called.
func New(
	cfg Config,
	machines compute.Provider,
	runners jobs.Provider,
	access access.Provider,
) (*Pool, error) {
	if machines == nil || runners == nil || access == nil {
		return nil, errors.New("pool: a provider is missing")
	}
	if cfg.Max < 1 {
		return nil, fmt.Errorf("pool: max is %d, but must be at least 1", cfg.Max)
	}
	if cfg.Min < 0 || cfg.Min > cfg.Max {
		return nil, fmt.Errorf("pool: min is %d, but must be from 0 to max (%d)", cfg.Min, cfg.Max)
	}
	for _, d := range []struct {
		name     string
		value    *time.Duration
		standard time.Duration
	}{
		{"interval", &cfg.Interval, 10 * time.Second},
		{"call timeout", &cfg.CallTimeout, time.Minute},
		{"create grace", &cfg.CreateGrace, 2 * time.Minute},
		{"ready timeout", &cfg.ReadyTimeout, 10 * time.Minute},
		{"max idle", &cfg.MaxIdle, 4 * time.Hour},
		{"max lifetime", &cfg.MaxLifetime, 12 * time.Hour},
		{"retire after", &cfg.RetireAfter, time.Minute},
	} {
		if *d.value < 0 {
			return nil, fmt.Errorf("pool: %s is negative: %s", d.name, *d.value)
		}
		if *d.value == 0 {
			*d.value = d.standard
		}
	}
	if cfg.MaxIdle >= cfg.MaxLifetime {
		return nil, fmt.Errorf(
			"pool: max idle (%s) must be shorter than max lifetime (%s)",
			cfg.MaxIdle, cfg.MaxLifetime,
		)
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}

	return &Pool{
		cfg:     cfg,
		log:     cfg.Logger,
		compute: machines,
		jobs:    runners,
		access:  access,
		wake:    make(chan struct{}, 1),
		deleted: make(map[string]bool),
	}, nil
}

// Run manages the machines until ctx is canceled, and then returns once the
// calls in progress have ended. It leaves all machines as they are, so that the
// next process can take over. It must be called only once.
func (p *Pool) Run(ctx context.Context) {
	defer p.calls.Wait()

	ticker := time.NewTicker(p.cfg.Interval)
	defer ticker.Stop()

	look := true
	for ctx.Err() == nil {
		p.turn(ctx, look)

		select {
		case <-ctx.Done():
		case <-ticker.C:
			look = true
		case <-p.wake:
			look = false
		}
	}
}

func (p *Pool) turn(ctx context.Context, look bool) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if look && !p.listing {
		p.list(ctx)
	}
	p.step(ctx, time.Now())
}

// SetDemand implements jobs.Pool.
func (p *Pool) SetDemand(name string, demand int) {
	if name == "" {
		// A machine given to a queue without a name would look unused.
		p.log.Error("ignored the demand of a queue without a name")
		return
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	q := p.queue(name)
	if q == nil {
		q = &queue{name: name}
		p.queues = append(p.queues, q)
	}
	q.demand = max(0, demand)
	// Joining the line here and not in the next step keeps the order of two
	// queues that report shortly after each other.
	p.track(q, time.Now())
	p.wakeUp()
}

// Capacity implements jobs.Pool. Machines that are being created or deleted
// count as available, because they are done before a long poll ends. One that may
// still run a job does not.
func (p *Pool) Capacity(name string) int {
	p.mu.Lock()
	defer p.mu.Unlock()

	if !p.listed {
		return 0
	}
	return max(0, p.cfg.Max-(p.taken()-p.covered(name)))
}

// call starts one call to a provider and returns at once. Once the call ended,
// apply runs with the lock held. No call starts after ctx is canceled, but one
// in progress goes on, so that a creation or a start is not cut in half.
func (p *Pool) call(
	ctx context.Context,
	busy *bool,
	do func(context.Context),
	apply func(),
) {
	if ctx.Err() != nil {
		return
	}
	*busy = true
	p.calls.Go(func() {
		callCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), p.cfg.CallTimeout)
		defer cancel()
		do(callCtx)

		p.mu.Lock()
		defer p.mu.Unlock()
		*busy = false
		apply()
		p.wakeUp()
	})
}

// pause returns when a call may be repeated, and wakes the loop at that time.
func (p *Pool) pause() time.Time {
	until := time.Now().Add(p.cfg.Interval)
	time.AfterFunc(p.cfg.Interval, p.wakeUp)
	return until
}

func (p *Pool) wakeUp() {
	select {
	case p.wake <- struct{}{}:
	default: // The loop already has a reason to wake up.
	}
}

func (p *Pool) queue(name string) *queue {
	for _, q := range p.queues {
		if q.name == name {
			return q
		}
	}
	return nil
}
