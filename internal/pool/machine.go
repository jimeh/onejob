package pool

import (
	"log/slog"
	"slices"
	"time"

	"github.com/jimeh/onejob/internal/compute"
)

// phase is what the pool knows about a machine. Machines count towards every
// maximum in every phase.
type phase string

const (
	// creating is a machine whose Create is in progress.
	creating phase = "creating"
	// lost is a machine whose Create failed, so that it may exist anyway. It keeps
	// its slot until a List would show it.
	lost phase = "lost"
	// booting is a machine that this process created and that was never ready.
	// It has no runner.
	booting phase = "booting"
	// unknown is a machine that List found. It may have a runner, and never
	// becomes idle.
	unknown phase = "unknown"
	// idle is a machine that this process created, that is ready, and that was
	// never given to a queue.
	idle phase = "idle"
	// starting is a machine that is being given to a queue.
	starting phase = "starting"
	// assigned is a machine that was given to a queue. It never gets another
	// runner, even if the first one did not start.
	assigned phase = "assigned"
	// deleting is a machine that only remains to be deleted.
	deleting phase = "deleting"
)

type machine struct {
	// Machine is what the compute provider last reported. It has only a name
	// while the machine is creating or lost.
	compute.Machine

	log     *slog.Logger // names the machine
	service *service
	// set is the runner set that the machine was created for. It is nil if that is
	// not configured anymore.
	set *set
	// target is nil if this process did not create the machine.
	target *target

	phase phase
	// since is when Create ended. It is zero if this process did not create the
	// machine.
	since time.Time

	// queue is the queue of a machine that is starting or assigned.
	queue string
	// doubtful is set while it is not known whether the runner can still take a
	// job, because Start or RemoveRunner failed, or because an earlier process
	// started the runner.
	doubtful bool
	// failed is set if Create failed but made the machine anyway, or if the
	// machine stopped before it was ever ready.
	failed bool
	// reason is why the machine is not ready, if the last check said so, and
	// reasonSince is when the first check in a row did. warned is set once the log
	// has it.
	reason      string
	reasonSince time.Time
	warned      bool
	// deletingSince is when Delete was first called.
	deletingSince time.Time
	// askedAt is when RemoveRunner was last called, or when the runner started.
	askedAt time.Time

	// busy is set while a call is in progress. A machine has one at a time.
	busy bool
	// retryAt is when the next call may start after one that did not succeed.
	retryAt time.Time
}

// due reports whether a call for the machine may start.
func (m *machine) due(now time.Time) bool {
	return !m.busy && !now.Before(m.retryAt)
}

// canCheck reports whether the machine is up as far as the compute provider
// knows.
func (m *machine) canCheck() bool {
	return m.State == compute.StateRunning
}

// discard marks the machine for deletion.
func (m *machine) discard(reason string) {
	m.log.Info("deleting machine", "phase", m.phase, "queue", m.queue, "reason", reason)
	m.phase = deleting
	m.retryAt = time.Time{}
}

// newMachine adds a machine. The runner set is nil if it is not known.
func (p *Pool) newMachine(m compute.Machine, ph phase, at *service, of *set) *machine {
	log := p.log.With("machine", m.Name, "compute", at.name)
	if of != nil {
		log = log.With("jobs", of.provider, "runner_set", of.name)
	}
	added := &machine{Machine: m, log: log, service: at, set: of, phase: ph}
	p.machines = append(p.machines, added)
	return added
}

// filter selects machines.
type filter func(*machine) bool

// at selects the machines of a service.
func at(s *service) filter { return func(m *machine) bool { return m.service == s } }

// of selects the machines of a runner set.
func of(s *set) filter { return func(m *machine) bool { return m.set == s } }

// reliable selects the machines of a runner set without those that may never
// become ready: one that boots while its service is down, and one whose creation
// failed long enough ago for another attempt.
func (p *Pool) reliable(s *set, now time.Time) filter {
	return func(m *machine) bool {
		doubtful := m.phase == booting && p.down(m.service, now) ||
			m.phase == lost && now.Sub(m.since) >= p.cfg.CreateGrace
		return m.set == s && !doubtful
	}
}

// count returns the number of machines that match, in any of the phases. Without
// phases, it is all of them.
func (p *Pool) count(match filter, phases ...phase) int {
	n := 0
	for _, m := range p.machines {
		if match(m) && (len(phases) == 0 || slices.Contains(phases, m.phase)) {
			n++
		}
	}
	return n
}

// taken returns the number of machines that have a runner or may have one,
// without those that are being deleted.
func (p *Pool) taken(match filter) int {
	return p.count(match, starting, assigned, unknown)
}

// unused returns the machines that wait for a queue, in the order in which they
// are given up: those that still boot first, and then the newest.
func (p *Pool) unused(match filter) []*machine {
	var machines []*machine
	for _, ph := range []phase{booting, idle} {
		for _, m := range slices.Backward(p.machines) {
			if m.phase == ph && match(m) {
				machines = append(machines, m)
			}
		}
	}
	return machines
}

// covered returns how many jobs of the queue have a machine.
func (p *Pool) covered(s *set, queue string) int {
	// Only machines that are starting or assigned cover a job. The others may
	// still name the queue they had.
	return p.count(func(m *machine) bool {
		return m.set == s && m.queue == queue
	}, starting, assigned)
}

// waiting returns how many jobs of the queue have no machine yet.
func (p *Pool) waiting(q *queue) int {
	return max(0, q.demand-p.covered(q.set, q.name))
}

// needed returns for how many jobs of the queue unused machines are kept, which is
// how many waited at any time in the last minute, without those that got a machine
// since. If fewer wait now, a job may have ended whose machine still seems to cover
// another one, or more may wait again soon.
func (q *queue) needed() int {
	if len(q.waited) == 0 {
		return 0
	}
	return q.waited[0].jobs
}

// returned undoes what track did when the queue got a machine that it did not use.
func (q *queue) returned() {
	q.covered--
	for i := range q.waited {
		q.waited[i].jobs++
	}
}

// neededIn returns for how many jobs of the runner set unused machines are kept.
func (p *Pool) neededIn(s *set) int {
	n := 0
	for _, q := range p.queues {
		if q.set == s {
			n += q.needed()
		}
	}
	return n
}

func (p *Pool) forget(m *machine) {
	p.machines = slices.DeleteFunc(p.machines, func(other *machine) bool {
		return other == m
	})
}
