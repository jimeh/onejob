package daemon

import (
	"cmp"
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/jimeh/onejob/internal/compute"
	"github.com/jimeh/onejob/internal/jobs"
	"github.com/jimeh/onejob/internal/pool"
	"github.com/jimeh/onejob/internal/status"
)

const (
	// reuse is for how long the same state answers everyone who asks.
	reuse = time.Second
	// listLimit is how old the last list of machines may be. One starts every 10 seconds
	// and has a minute.
	listLimit = 2 * time.Minute
)

// shown is what the status says about the daemon itself. Only the goroutine of Run
// changes it.
type shown struct {
	mu sync.Mutex
	facts
}

type facts struct {
	started, stopping time.Time
	// unreachable is what each jobs provider that can tell said about that when onejob began
	// to stop. Nothing asks for jobs after that, so its silence then is no outage.
	unreachable map[string]time.Time
	// reloaded is when a config was last applied or found to be the same. refused is when
	// the last one was not used, or zero if it was, and refusal says why.
	reloaded, refused time.Time
	refusal           []string
	// config has the providers in use. It is replaced as a whole.
	config pool.Config
	health *server // or nil
}

func (s *shown) update(change func(*facts)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	change(&s.facts)
}

func (s *shown) get() facts {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.facts
}

// snapshot is the state of all parts at about one moment.
type snapshot struct {
	at     time.Time
	daemon facts
	health string // why the health check does not work
	pool   pool.Status
	// reports has the jobs providers that can tell, and problems is about the compute
	// configs, both by name.
	reports  map[string]jobs.Report
	problems map[string][]string
}

// collect asks one part after another, so that it never has two locks. Each returns at
// once.
//
// The pool comes between two reports of the jobs providers, because one can report a demand
// or give it up at any time. The pool has a demand for sure if both say that it is known.
func (d *Daemon) collect() *snapshot {
	s := &snapshot{daemon: d.shown.get(), problems: map[string][]string{}}
	if s.daemon.health != nil {
		if problem := s.daemon.health.problem.Load(); problem != nil {
			s.health = *problem
		}
	}
	known := map[queueID]bool{}
	for name, r := range s.daemon.reports() {
		for _, q := range r.Queues {
			known[queueID{name, q.Queue.RunnerSet, q.Queue.Name}] = q.DemandKnown
		}
	}
	for name, c := range s.daemon.config.Compute {
		if r, ok := c.Provider.(compute.Reporter); ok {
			s.problems[name] = r.Problems()
		}
	}
	s.pool = d.pool.Status()
	s.reports = s.daemon.reports()
	for name, r := range s.reports {
		r.Queues = slices.Clone(r.Queues)
		for i, q := range r.Queues {
			r.Queues[i].DemandKnown = q.DemandKnown && known[queueID{name, q.Queue.RunnerSet, q.Queue.Name}]
		}
		s.reports[name] = r
	}
	s.at = time.Now()
	return s
}

// reports returns what the jobs providers say that can tell.
func (f *facts) reports() map[string]jobs.Report {
	reports := map[string]jobs.Report{}
	for name, j := range f.config.Jobs {
		if r, ok := j.Provider.(jobs.Reporter); ok {
			report := r.Report()
			if !f.stopping.IsZero() {
				report.Unreachable = f.unreachable[name]
			}
			reports[name] = report
		}
	}
	return reports
}

// unreachable returns since when each jobs provider in use gets no answer. Only the
// goroutine of Run calls it.
func (d *Daemon) unreachable() map[string]time.Time {
	since := map[string]time.Time{}
	for name, j := range d.parts.pool.Jobs {
		if r, ok := j.Provider.(jobs.Reporter); ok {
			since[name] = r.Report().Unreachable
		}
	}
	return since
}

// collector lets any number of callers have the state without more work for the pool.
type collector struct {
	collect func() *snapshot
	// turn has a value while someone uses the rest. Waiting for it can be canceled, unlike
	// for a mutex.
	turn chan struct{}
	last *snapshot
}

func newCollector(collect func() *snapshot) *collector {
	return &collector{collect: collect, turn: make(chan struct{}, 1)}
}

// get returns a state that is at most a second old. It gives up when ctx ends, also if the
// collection hangs. That one then keeps the turn, so there is never more than one.
func (c *collector) get(ctx context.Context) (*snapshot, error) {
	select {
	case c.turn <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if last := c.last; last != nil && time.Since(last.at) < reuse {
		<-c.turn
		return last, nil
	}
	result := make(chan *snapshot, 1)
	go func() {
		s := c.collect()
		c.last = s
		<-c.turn
		result <- s
	}()
	select {
	case s := <-result:
		return s, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// answerStatus is the handler of the socket.
func (d *Daemon) answerStatus(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.URL.Path != "/status":
		reply(w, http.StatusNotFound, "not found")
		return
	case r.Method != http.MethodGet:
		w.Header().Set("Allow", "GET")
		reply(w, http.StatusMethodNotAllowed, "only GET")
		return
	}
	s, err := d.collector.get(r.Context())
	if err != nil {
		reply(w, http.StatusServiceUnavailable, "fail")
		return
	}
	data, err := json.Marshal(s.status(d.Version))
	if err != nil {
		reply(w, http.StatusInternalServerError, "fail")
		return
	}
	setHeaders(w, "application/json")
	_, _ = w.Write(data) // The client is gone if this fails.
}

// status returns what onejob tells about the state.
func (s *snapshot) status(version string) *status.Status {
	all := &status.Status{
		Format: status.Format, Onejob: status.Text(version), Time: wire(s.at),
		StartedAt: wire(s.daemon.started), StoppingSince: wire(s.daemon.stopping),
		Reload:  status.Reload{LastSuccessAt: wire(s.daemon.reloaded), RefusedAt: wire(s.daemon.refused)},
		Compute: []status.Compute{}, RunnerSets: []status.RunnerSet{}, Queues: []status.Queue{},
		Machines: []status.Machine{}, Problems: []status.Problem{},
	}
	for _, problem := range s.daemon.refusal {
		all.Reload.Problems = append(all.Reload.Problems, status.Text(problem))
	}
	for _, c := range s.pool.Services {
		all.Compute = append(all.Compute, s.compute(c))
	}
	slices.SortFunc(all.Compute, func(a, b status.Compute) int { return cmp.Compare(a.Name, b.Name) })

	queues := s.queues()
	type key struct{ jobs, set string }
	served, connected := map[key]int{}, map[key]int{}
	waiting := map[key]*int{} // without those of which no queue has a number
	for id, q := range queues {
		set := key{id.jobs, id.set}
		if q.Connected != nil {
			served[set]++
			if *q.Connected {
				connected[set]++
			}
		}
		if q.Waiting != nil {
			if waiting[set] == nil {
				waiting[set] = new(0)
			}
			*waiting[set] += *q.Waiting
		}
		all.Queues = append(all.Queues, *q)
	}
	slices.SortFunc(all.Queues, func(a, b status.Queue) int {
		return cmp.Or(cmp.Compare(a.Jobs, b.Jobs), cmp.Compare(a.RunnerSet, b.RunnerSet), cmp.Compare(a.Name, b.Name))
	})

	for _, set := range s.pool.Sets {
		id := key{set.Jobs, set.Name}
		r := status.RunnerSet{
			Jobs: status.Text(set.Jobs), Name: status.Text(set.Name),
			Waiting: waiting[id], Running: set.Running, Idle: set.Idle, Min: set.Min,
		}
		if set.Max > 0 {
			r.Max = &set.Max
		}
		if _, tells := s.reports[set.Jobs]; tells {
			r.Queues, r.ConnectedQueues = new(served[id]), new(connected[id])
		} else if _, asked := s.daemon.config.Jobs[set.Jobs]; asked && r.Waiting == nil {
			// The pool may not have a queue without jobs. A provider that was not asked is from a
			// config that came meanwhile.
			r.Waiting = new(0)
		}
		all.RunnerSets = append(all.RunnerSets, r)
	}
	slices.SortFunc(all.RunnerSets, func(a, b status.RunnerSet) int {
		return cmp.Or(cmp.Compare(a.Jobs, b.Jobs), cmp.Compare(a.Name, b.Name))
	})

	for _, m := range s.pool.Machines {
		one := status.Machine{
			Name: status.Text(m.Name), Compute: status.Text(m.Compute),
			Jobs: status.Text(m.Jobs), RunnerSet: status.Text(m.Set), Queue: status.Text(m.Queue),
			State: string(m.State), CreatedAt: wire(m.CreatedAt), Error: status.Text(m.Failure),
		}
		if m.Claimed {
			// A job can have put any name there, so only one that the provider has is fine.
			if q := queues[queueID{m.Jobs, m.Set, m.Queue}]; q == nil || q.Connected == nil {
				one.Queue = ""
			}
		}
		all.Machines = append(all.Machines, one)
	}
	slices.SortFunc(all.Machines, func(a, b status.Machine) int {
		return cmp.Or(
			cmp.Compare(a.Jobs, b.Jobs), cmp.Compare(a.RunnerSet, b.RunnerSet),
			a.CreatedAt.Compare(b.CreatedAt), cmp.Compare(a.Name, b.Name),
		)
	})
	all.Problems = append(all.Problems, s.findProblems(all.SetLabel())...)
	return all
}

// wire returns a time as the JSON has it. Zero stays zero.
func wire(t time.Time) time.Time { return t.UTC().Truncate(time.Second) }

func (s *snapshot) compute(c pool.ServiceStatus) status.Compute {
	state, since := s.listing(c)
	one := status.Compute{
		Name: status.Text(c.Name), Machines: c.Machines, State: state,
		ListedAt: wire(c.ListedAt), FailingSince: wire(since), Error: status.Text(c.Failure),
		Paused: c.Paused(), Removed: c.Removed, Used: c.Used,
		Removable: c.Removable, RemovableAt: wire(c.RemovableAt),
	}
	if !c.Removed {
		one.Max = &c.Max
	}
	return one
}

// active returns when onejob last asked the services all the time. That ends once it stops,
// so their silence after that is no outage.
func (s *snapshot) active() time.Time {
	if s.daemon.stopping.IsZero() {
		return s.at
	}
	return s.daemon.stopping
}

// listing returns whether the machines of a compute config can be listed, and if not,
// since when.
func (s *snapshot) listing(c pool.ServiceStatus) (state string, since time.Time) {
	last := c.ListedAt
	if last.IsZero() {
		last = c.Since
	}
	switch {
	case !c.FailingSince.IsZero():
		return status.StateFailing, c.FailingSince
	case s.active().Sub(last) > listLimit: // It hangs.
		return status.StateFailing, last
	case c.ListedAt.IsZero():
		return status.StateWaiting, time.Time{}
	}
	return status.StateOK, time.Time{}
}

type queueID struct{ jobs, set, name string }

// queues returns the queues that a provider serves, which are those with Connected, and
// the others that the pool knows.
func (s *snapshot) queues() map[queueID]*status.Queue {
	queues := map[queueID]*status.Queue{}
	unknown := map[queueID]bool{} // the provider does not know how many jobs there are
	add := func(id queueID) *status.Queue {
		if queues[id] == nil {
			queues[id] = &status.Queue{
				Jobs: status.Text(id.jobs), RunnerSet: status.Text(id.set), Name: status.Text(id.name),
			}
		}
		return queues[id]
	}
	for name, r := range s.reports {
		for _, q := range r.Queues {
			id := queueID{name, q.Queue.RunnerSet, q.Queue.Name}
			one := add(id)
			if unknown[id] = !q.DemandKnown; q.DemandKnown {
				one.Waiting = new(0) // The pool may not have a queue without jobs.
			}
			one.Connected, one.AnsweredAt = &q.Connected, wire(q.Answered)
			one.FailingSince, one.Error = wire(q.Failing), status.Text(q.Failure)
			one.NextAttemptAt = wire(q.NextAttempt)
		}
	}
	for _, q := range s.pool.Queues {
		id := queueID{q.Jobs, q.Set, q.Name}
		if one := add(id); !unknown[id] {
			one.Waiting = &q.Waiting
		}
	}
	for _, m := range s.pool.Machines {
		// The pool may not know the queue of a machine from before a restart. A name that only
		// the machine has can be forged, and makes no row.
		if q := queues[queueID{m.Jobs, m.Set, m.Queue}]; q != nil && m.State == pool.Running {
			q.Running++
		}
	}
	return queues
}

// sortedNames returns the keys of a map in order.
func sortedNames[T any](m map[string]T) []string { return slices.Sorted(maps.Keys(m)) }
