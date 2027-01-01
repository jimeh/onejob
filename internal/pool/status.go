package pool

import (
	"slices"
	"time"
)

// Status is what a pool knows at one moment. It is a copy, in no particular order. Names
// and failures are texts from the providers, and none of them is a secret.
type Status struct {
	Services []ServiceStatus
	Sets     []SetStatus // only those in the config
	// Queues are only those that have jobs or a machine, or failed recently. One whose
	// demand was not reported since the start is missing, even if a machine has it.
	Queues   []QueueStatus
	Machines []MachineStatus
	// Reasons are why jobs wait although no machine is on its way for them.
	Reasons []Reason
}

// ServiceStatus is the state of a compute config.
type ServiceStatus struct {
	Name          string
	Machines, Max int
	// Used is false if no runner set has a target on it. Removed means that the config
	// does not have it anymore, and then it has no Max.
	Used, Removed bool
	// Since is when the pool began to list its machines, or later.
	Since time.Time
	// ListedAt is when a list last succeeded, or zero.
	ListedAt time.Time
	// FailingSince and Failure are empty unless the last list failed.
	FailingSince time.Time
	Failure      string
	// NeededSince is since when it was listed for a runner set that can get machines
	// there. It is zero if none can.
	NeededSince time.Time
	// Removable means that it can be removed from the config, because no machine is left.
	Removable bool
	// RemovableAt is when that can be at the earliest, if it has no machine and gets none.
	// It also takes a list that begins after it.
	RemovableAt time.Time
}

// Paused reports whether its max is 0.
func (s ServiceStatus) Paused() bool { return !s.Removed && s.Max == 0 }

// SetStatus is the state of a runner set.
type SetStatus struct {
	Jobs, Name string
	Min, Max   int
	// Waiting is how many jobs have no machine yet, and Running and Idle are how many
	// machines are in these states.
	Waiting, Running, Idle int
}

// QueueStatus is the state of a queue.
type QueueStatus struct {
	Jobs, Set, Name string
	// Waiting is how many jobs have no machine yet.
	Waiting int
}

// MachineState is the state of a machine in a Status.
type MachineState string

// The states of a machine.
const (
	Creating MachineState = "creating"
	// Unclear is a machine whose creation failed, so that nobody knows whether it exists.
	Unclear MachineState = "unclear"
	Booting MachineState = "booting"
	// Checking is a machine of an earlier process that was not ready yet since then.
	Checking MachineState = "checking"
	Idle     MachineState = "idle"
	Starting MachineState = "starting"
	// Running is a machine that has a runner.
	Running MachineState = "running"
	// Uncertain is a machine that was given to a queue, but whose runner may not take a job
	// anymore.
	Uncertain MachineState = "uncertain"
	Deleting  MachineState = "deleting"
)

// Trouble is what keeps a machine from doing its work or from being deleted.
type Trouble string

// The kinds of trouble. Each has lasted for a while, except for the first three.
const (
	NoTrouble Trouble = ""
	// NotDeleted means that its deletion failed.
	NotDeleted Trouble = "not deleted"
	// NoSet means that it has a runner, but belongs to no runner set that was in the config
	// since the start.
	NoSet      Trouble = "no runner set"
	NotCreated Trouble = "not created" // See Unclear.
	// NotReady has the reason from the provider as the failure.
	NotReady   Trouble = "not ready"
	NotChecked Trouble = "not checked"
	// NotRemoved means that its runner can be neither used nor removed.
	NotRemoved Trouble = "runner not removed"
)

// MachineStatus is the state of a machine.
type MachineStatus struct {
	Name, Compute string
	// Jobs and Set are empty if this process never had the runner set in its config.
	Jobs, Set string
	// Queue is the queue that it was given to. With Claimed, only the machine says so, and
	// a job can have put any text there.
	Queue   string
	Claimed bool
	State   MachineState
	// CreatedAt is when its creation began, if the service did not report it yet.
	CreatedAt time.Time
	Trouble   Trouble
	// Failure is why the last call for it failed or why it is not ready, and Since is since
	// when that is so.
	Failure string
	Since   time.Time
}

// Cause is a kind of reason why jobs wait.
type Cause string

// The causes. The first ones are about the whole runner set, and the others about one of
// its targets or queues.
const (
	// SetUnlisted means that the first list of the compute config has to end, or to succeed
	// if the runner set has a maximum.
	SetUnlisted Cause = "the first list"
	// SetUnchecked means that machines that were found have to be checked.
	SetUnchecked Cause = "the first check"
	SetFull      Cause = "the maximum of the runner set"
	SetPaused    Cause = "all compute configs are paused"

	TargetPaused  Cause = "the compute config is paused"
	TargetFailing Cause = "the compute config cannot be listed"
	TargetFull    Cause = "the compute config is full"
	// TargetRests means that nothing is created there for a while after a failure.
	TargetRests Cause = "the target rests"
	// TargetAvoided means that jobs rather wait for another target.
	TargetAvoided Cause = "the target is avoided"

	// QueueFailed means that no runner could be prepared for the queue.
	QueueFailed Cause = "no runner for the queue"
)

// Reason is why jobs of a runner set wait.
type Reason struct {
	Jobs, Set string
	Cause     Cause
	// Queue is only set for QueueFailed.
	Queue string
	// Compute and Variant are empty if the cause is not about one.
	Compute, Variant string
	// Failure is what failed, if something did. Since is when that began, and Until is when
	// it ends at the latest.
	Failure      string
	Since, Until time.Time
}

// Status returns the state of the pool. It changes nothing and calls no provider.
func (p *Pool) Status() Status {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	var s Status
	for _, service := range p.services {
		s.Services = append(s.Services, p.serviceStatus(service))
	}
	waiting := map[*set]int{}
	for _, q := range p.queues {
		n := p.waiting(q)
		waiting[q.set] += n
		mine := func(m *machine) bool { return m.set == q.set && m.queue == q.name }
		s.Queues = append(s.Queues, QueueStatus{
			Jobs: q.set.provider, Set: q.set.name, Name: q.name,
			Waiting: n,
		})
		// While it is tried again, the machine covers the job.
		if !q.failedAt.IsZero() && (n > 0 || p.count(mine, starting) > 0) {
			s.Reasons = append(s.Reasons, Reason{
				Jobs: q.set.provider, Set: q.set.name, Cause: QueueFailed,
				Queue: q.name, Failure: q.failure, Since: q.failedAt, Until: q.retryAt,
			})
		}
	}
	for _, set := range p.sets {
		s.Sets = append(s.Sets, SetStatus{
			Jobs: set.provider, Name: set.name, Min: set.min, Max: set.max,
			Waiting: waiting[set], Running: p.running(of(set)), Idle: p.count(of(set), idle),
		})
		if waiting[set] > p.coming(set, now) {
			s.Reasons = append(s.Reasons, p.reasons(set, now)...)
		}
	}
	for _, m := range p.machines {
		s.Machines = append(s.Machines, p.machineStatus(m, now))
	}
	return s
}

func (p *Pool) serviceStatus(s *service) ServiceStatus {
	status := ServiceStatus{
		Name: s.name, Machines: p.count(at(s)), Max: s.max, Used: s.used, Removed: s.removed,
		Since: latest(s.since, p.started), ListedAt: s.listedAt, FailingSince: s.failingSince, Failure: s.failure,
	}
	if s.removed {
		status.Max = 0
	}
	if s.needed() {
		status.NeededSince = latest(s.neededSince, p.started)
	}
	if !s.needed() && !s.removed && status.Machines == 0 {
		status.Removable = s.drained // A machine can have appeared after that.
		if !s.drained {
			status.RemovableAt = p.emptyFrom(s)
		}
	}
	return status
}

// running returns how many machines have a runner that is not doubtful.
func (p *Pool) running(match filter) int {
	return p.count(func(m *machine) bool { return match(m) && !m.doubtful }, assigned)
}

func (m *machine) state() MachineState {
	switch m.phase {
	case creating:
		return Creating
	case lost:
		return Unclear
	case booting:
		return Booting
	case unknown:
		return Checking
	case idle:
		return Idle
	case starting:
		return Starting
	case assigned:
		if m.doubtful {
			return Uncertain
		}
		return Running
	case deleting:
	}
	return Deleting
}

func (p *Pool) machineStatus(m *machine, now time.Time) MachineStatus {
	s := MachineStatus{
		Name: m.Name, Compute: m.service.name, Queue: m.queue, Claimed: m.claimed, State: m.state(),
		CreatedAt: m.CreatedAt, Failure: m.failure, Since: m.failingSince,
	}
	if s.CreatedAt.IsZero() {
		s.CreatedAt = m.began
	}
	if m.set != nil {
		s.Jobs, s.Set = m.set.provider, m.set.name
	}
	lasts := m.failure != "" && now.Sub(m.failingSince) >= p.cfg.ReadyTimeout/2
	switch {
	case m.phase == deleting && m.failure != "":
		s.Trouble = NotDeleted
	case m.phase == deleting:
	case m.phase == lost:
		s.Trouble = NotCreated
	case m.phase == assigned && m.set == nil:
		s.Trouble = NoSet
	case m.phase == assigned && lasts:
		s.Trouble = NotRemoved
	case lasts:
		s.Trouble = NotChecked
	case m.warned:
		s.Trouble, s.Failure, s.Since = NotReady, m.reason, m.reasonSince
	}
	return s
}

// reasons returns why no machine is on its way for jobs of a runner set that wait. It
// follows the same rules as grow. There can be none for a moment, because a step is
// still to come.
func (p *Pool) reasons(s *set, now time.Time) []Reason {
	var reasons []Reason
	add := func(r Reason) {
		r.Jobs, r.Set = s.provider, s.name
		reasons = append(reasons, r)
	}
	for _, service := range s.unseenServices() {
		add(Reason{Cause: SetUnlisted, Compute: service.name, Since: service.failingSince, Failure: service.failure})
	}
	if p.unchecked(s) {
		add(Reason{Cause: SetUnchecked})
	}
	switch {
	case len(reasons) > 0:
		return reasons
	case s.paused():
		add(Reason{Cause: SetPaused})
		return reasons
	case s.max > 0 && p.count(of(s)) >= s.max:
		add(Reason{Cause: SetFull})
		return reasons
	}

	good, old, recent := p.usable(s, now)
	usable := slices.Concat(good, old, recent)
	for _, t := range s.targets {
		r := Reason{Compute: t.service.name, Variant: t.variant}
		switch {
		case t.service.paused():
			r.Cause = TargetPaused
		case !t.service.failingSince.IsZero():
			r.Cause, r.Since, r.Failure = TargetFailing, t.service.failingSince, t.service.failure
		case p.resting(t, now):
			r.Cause, r.Since, r.Until, r.Failure = TargetRests, t.failureAt, p.restsUntil(t), t.failure
		case !slices.Contains(usable, t):
			r.Cause, r.Since, r.Until, r.Failure = TargetAvoided, t.failureAt, p.avoidedUntil(t), t.failure
		case p.count(at(t.service)) >= t.service.max:
			r.Cause = TargetFull
		default:
			continue
		}
		add(r)
	}
	return reasons
}
