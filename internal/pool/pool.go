// Package pool shares a limited number of machines between all queues.
package pool

import (
	"context"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jimeh/onejob/internal/compute"
	"github.com/jimeh/onejob/internal/jobs"
)

// maxDemand is far above any real number of machines. It keeps sums of demands
// from overflowing.
const maxDemand = 1_000_000

// Pool decides how many machines exist and which queue gets one.
type Pool struct {
	log   *slog.Logger
	wake  chan struct{}
	calls sync.WaitGroup
	// turned is when the last turn ended. Only Run sets it.
	turned atomic.Pointer[time.Time]

	// mu guards everything below. It is never held during a call to a provider,
	// so SetDemand and Capacity always return at once. The only exceptions are
	// SetupScript and ReadNote, which return at once too. With the lock, no change of the
	// config comes between the decision that a note is current and the call.
	mu       sync.Mutex
	cfg      Config
	started  time.Time  // when Run was called
	look     bool       // the next turn lists all machines
	services []*service // also those that were removed and may still have machines
	sets     []*set
	// removed has the runner sets that were in the config before. Their machines may
	// have a runner, and only the jobs provider can tell.
	removed  []*set
	machines []*machine // in the order in which they became known
	queues   []*queue   // only those that have jobs or a machine, or failed recently
	places   int        // the last place given out in the line of queues
}

// service is what the pool knows about a compute config.
type service struct {
	name, tag     string
	provider      compute.Provider
	place         string
	max           int
	createTimeout time.Duration
	used          bool // a runner set has a target on it
	// removed is set while the config only has the service because it may still have
	// machines. No runner set uses it then.
	removed bool
	// since is when the service was added, removed, or last able to get a machine.
	since time.Time
	// neededSince is since when a runner set can get machines there, because the config is
	// used and not paused. It is zero if none can.
	neededSince time.Time

	listing  bool      // a List is in progress
	listed   bool      // a List has succeeded
	listedAt time.Time // when the last one ended that did
	// failingSince is when the first List failed after the last one that
	// succeeded. It is zero if the last one succeeded.
	failingSince time.Time
	failure      string // why the last List failed, if it did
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
	// former has services that the set had targets on before, whose first List had not
	// ended when the config changed. They may still show machines of the set.
	former []*service
	// setupScript is for new machines.
	setupScript string
	// removed is set if the set is not in the config anymore. It then has no targets, no
	// services, and no min and max.
	removed bool
	// failedAt is when a machine of any target last failed to work.
	failedAt time.Time
	warned   bool // the log says that jobs wait because all services are paused
}

// answered reports whether the first List has ended, successfully or not.
func (s *service) answered() bool { return s.listed || !s.failingSince.IsZero() }

// paused reports whether the service may not have any machine.
func (s *service) paused() bool { return s.max == 0 }

// needed reports whether a runner set can get machines there.
func (s *service) needed() bool { return s.used && !s.paused() }

// paused reports whether the runner set cannot get a machine, because all of its
// services are paused.
func (s *set) paused() bool {
	return !slices.ContainsFunc(s.services, func(service *service) bool { return !service.paused() })
}

// target is what the pool knows about a target of one runner set. Another set
// with the same target has its own, because the setup script can be what fails.
//
// It is replaced if its description or the setup script of the set changes, or while its
// service is paused. A machine is therefore only used if its target is still one of its
// set.
type target struct {
	service     *service
	variant     string
	description string // what a new machine is like
	// failedAt is when a machine of this target last failed to work. It is zero if
	// none did, or if the failure was forgotten.
	failedAt time.Time
	// failures is how often in a row the target failed after it was not avoided
	// anymore. Only a runner that starts on it ends the row.
	failures int
	// failure is why it last failed, and failureAt is when. They are only for the status,
	// and mean nothing once the target neither rests nor is avoided. Unlike failedAt, they
	// stay after a success, because the target can still rest then.
	failure   string
	failureAt time.Time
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
	// lowest one is next, and 0 is a queue that has none. A queue keeps its place until it
	// is given a machine, or until none of its jobs without one waited in the last minute.
	// It is only in the line while a job waits now.
	place int
	// failedAt is when NewRunner last failed. It is zero if it succeeded since.
	failedAt time.Time
	failure  string // why it failed then
	// retryAt is when NewRunner may be called again after it failed.
	retryAt time.Time
	// surplusSince is when the queue got more runners than jobs. It is zero if
	// it does not have more.
	surplusSince time.Time
	// waited has how many jobs waited lately, and when that was last so. The numbers
	// fall and the times rise, so the first one is the highest of the last minute,
	// and the last one is the current one. They decide for how many jobs unused machines
	// are kept, and whether the queue keeps its place. There are at most as many as there
	// were demands in that minute.
	waited []waited
	// covered is how many jobs had a machine when track last looked.
	covered int
}

type waited struct {
	jobs int
	at   time.Time
}

// New returns a pool that does nothing until Run is called.
func New(cfg Config) (*Pool, error) {
	services, sets, err := read(&cfg)
	if err != nil {
		return nil, err
	}
	p := &Pool{log: cfg.Logger, wake: make(chan struct{}, 1)}
	p.apply(cfg, services, sets)
	return p, nil
}

// Run manages the machines until ctx is canceled, and then returns once the
// calls in progress have ended. It leaves all machines as they are, so that the
// next process can take over. It must be called only once.
func (p *Pool) Run(ctx context.Context) {
	defer p.warnRemoved()
	defer p.calls.Wait()

	p.mu.Lock()
	p.started = time.Now()
	ticker := time.NewTicker(p.cfg.Interval)
	p.mu.Unlock()
	defer ticker.Stop()

	look := true
	for ctx.Err() == nil {
		p.turn(ctx, look)
		now := time.Now()
		p.turned.Store(&now)

		select {
		case <-ctx.Done():
		case <-ticker.C:
			look = true
		case <-p.wake:
			look = false
		}
	}
}

// LastTurn returns when the pool last looked at everything and decided what to do. It is
// zero before the first time. While Run goes on, that happens at least once per interval,
// because a turn never waits for a provider. LastTurn takes no lock.
func (p *Pool) LastTurn() time.Time {
	if at := p.turned.Load(); at != nil {
		return *at
	}
	return time.Time{}
}

func (p *Pool) turn(ctx context.Context, look bool) {
	p.mu.Lock()
	defer p.mu.Unlock()

	look = look || p.look
	p.look = false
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
	q.demand = min(max(0, demand), maxDemand)
	// Joining the line here and not in the next step keeps the order of two
	// queues that report shortly after each other.
	p.track(q, time.Now())
	p.wakeUp()
}

// capacity counts machines that are being created or deleted as available,
// because they are done before a long poll ends.
func (p *Pool) capacity(provider string, id jobs.Queue) int {
	p.mu.Lock()
	defer p.mu.Unlock()

	s := p.set(provider, id.RunnerSet)
	if s == nil || s.removed {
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

// set returns a runner set, also one that was removed.
func (p *Pool) set(provider, name string) *set {
	return p.findSet(func(s *set) bool { return s.provider == provider && s.name == name })
}

func (p *Pool) findSet(match func(*set) bool) *set {
	for _, sets := range [][]*set{p.sets, p.removed} {
		if i := slices.IndexFunc(sets, match); i >= 0 {
			return sets[i]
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
