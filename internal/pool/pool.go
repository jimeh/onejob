// Package pool shares a limited number of machines between all queues.
package pool

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/jimeh/onejob/internal/compute"
	"github.com/jimeh/onejob/internal/jobs"
)

// maxDemand is far above any real number of machines. It keeps sums of demands
// from overflowing.
const maxDemand = 1_000_000

// Pool decides how many machines exist and which queue gets one.
type Pool struct {
	cfg     Config
	log     *slog.Logger
	started time.Time // when Run was called

	wake  chan struct{}
	calls sync.WaitGroup

	// mu guards everything below. It is never held during a call to a provider,
	// so SetDemand and Capacity always return at once.
	mu       sync.Mutex
	services []*service
	sets     []*set
	machines []*machine // in the order in which they became known
	queues   []*queue   // only those that have jobs or a machine, or failed recently
	places   int        // the last place given out in the line of queues
}

// service is what the pool knows about a compute config.
type service struct {
	name, tag     string
	provider      compute.Provider
	max           int
	createTimeout time.Duration
	used          bool // a runner set has a target on it

	listing bool // a List is in progress
	listed  bool // a List has succeeded
	// failingSince is when the first List failed after the last one that
	// succeeded. It is zero if the last one succeeded.
	failingSince time.Time
	// deleted holds the IDs of machines deleted since the last List began. That
	// List may still show them.
	deleted map[string]bool
	drained bool // the log says that the config can be removed
}

// set is what the pool knows about a runner set.
type set struct {
	name, tag string
	provider  string // the name of the jobs provider
	jobs      jobs.Provider
	min, max  int
	targets   []*target
	services  []*service // those of the targets, without repetition
	// failedAt is when a machine of any target last failed to work.
	failedAt time.Time
}

// target is what the pool knows about a target of one runner set. Another set
// with the same target has its own, because the setup script can be what fails.
type target struct {
	service *service
	variant string
	// failedAt is when a machine of this target last failed to work. It is zero if
	// none did, or if the failure was forgotten.
	failedAt time.Time
	// failures is how often in a row the target failed after it was not avoided
	// anymore. Only a runner that starts on it ends the row.
	failures int
	// restUntil is when the target can be used again after a failure that would
	// otherwise repeat at once.
	restUntil time.Time
}

// queue is what the pool knows about one queue.
type queue struct {
	set    *set
	name   string
	demand int
	// place is the position in the line of queues that wait for a machine. The
	// lowest one is next, and 0 is a queue that does not wait.
	place int
	// failedAt is when NewRunner last failed. It is zero if it succeeded since.
	failedAt time.Time
	// retryAt is when NewRunner may be called again after it failed.
	retryAt time.Time
	// surplusSince is when the queue got more runners than jobs. It is zero if
	// it does not have more.
	surplusSince time.Time
	// fell has the time of each job by which the demand fell and that nothing
	// explains yet, the oldest first.
	fell []time.Time
	// covered is how many jobs had a machine when track last looked.
	covered int
}

// New returns a pool that does nothing until Run is called.
func New(cfg Config) (*Pool, error) {
	if err := cfg.setDefaults(); err != nil {
		return nil, err
	}
	services, err := newServices(cfg)
	if err != nil {
		return nil, err
	}
	sets, err := newSets(cfg, services)
	if err != nil {
		return nil, err
	}
	return &Pool{
		cfg:      cfg,
		log:      cfg.Logger,
		wake:     make(chan struct{}, 1),
		services: services,
		sets:     sets,
	}, nil
}

// Run manages the machines until ctx is canceled, and then returns once the
// calls in progress have ended. It leaves all machines as they are, so that the
// next process can take over. It must be called only once.
func (p *Pool) Run(ctx context.Context) {
	defer p.calls.Wait()

	p.started = time.Now()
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

	for _, s := range p.services {
		if look && !s.listing {
			p.list(ctx, s)
		}
	}
	p.step(ctx, time.Now())
}

// For returns what the jobs provider with that name in the configuration sees of
// the pool.
func (p *Pool) For(provider string) jobs.Pool { return view{p, provider} }

type view struct {
	pool     *Pool
	provider string
}

// SetDemand implements jobs.Pool.
func (v view) SetDemand(id jobs.Queue, demand int) { v.pool.setDemand(v.provider, id, demand) }

// Capacity implements jobs.Pool.
func (v view) Capacity(id jobs.Queue) int { return v.pool.capacity(v.provider, id) }

func (p *Pool) setDemand(provider string, id jobs.Queue, demand int) {
	if id.Name == "" {
		// A machine given to a queue without a name would look unused.
		p.log.Error("ignored the demand of a queue without a name")
		return
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	s := p.set(provider, id.RunnerSet)
	if s == nil {
		p.log.Error("ignored the demand for an unknown runner set",
			"jobs", provider, "runner_set", id.RunnerSet)
		return
	}
	q := p.queue(s, id.Name)
	if q == nil {
		q = &queue{set: s, name: id.Name}
		p.queues = append(p.queues, q)
	}
	now := time.Now()
	demand = min(max(0, demand), maxDemand)
	for range min(q.demand-demand, len(p.machines)) { // There are no more to keep.
		q.fell = append(q.fell, now)
	}
	q.fell = q.fell[min(len(q.fell), max(0, demand-q.demand)):]
	q.demand = demand
	// Joining the line here and not in the next step keeps the order of two
	// queues that report shortly after each other.
	p.track(q, now)
	p.wakeUp()
}

// capacity counts machines that are being created or deleted as available,
// because they are done before a long poll ends.
func (p *Pool) capacity(provider string, id jobs.Queue) int {
	p.mu.Lock()
	defer p.mu.Unlock()

	s := p.set(provider, id.RunnerSet)
	if s == nil {
		return 0
	}
	room := 0
	for _, service := range s.services {
		if service.listed {
			room += max(0, service.max-p.taken(at(service)))
		}
	}
	if s.max > 0 {
		room = min(room, max(0, s.max-p.taken(of(s))))
	}
	return p.covered(s, id.Name) + room
}

// call starts one call to a provider and returns at once. Once the call ended,
// apply runs with the lock held. No call starts after ctx is canceled, but one
// in progress goes on, so that a creation or a start is not cut in half.
func (p *Pool) call(
	ctx context.Context,
	timeout time.Duration,
	busy *bool,
	do func(context.Context),
	apply func(),
) {
	if ctx.Err() != nil {
		return
	}
	*busy = true
	p.calls.Go(func() {
		callCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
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

func (p *Pool) set(provider, name string) *set {
	for _, s := range p.sets {
		if s.provider == provider && s.name == name {
			return s
		}
	}
	return nil
}

func (p *Pool) queue(s *set, name string) *queue {
	for _, q := range p.queues {
		if q.set == s && q.name == name {
			return q
		}
	}
	return nil
}
