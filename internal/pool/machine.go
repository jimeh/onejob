package pool

import (
	"slices"
	"time"

	"github.com/jimeh/onejob/internal/compute"
)

// phase is what the pool knows about a machine. Machines count towards the
// maximum in every phase.
type phase string

const (
	// creating is a machine whose Create is in progress.
	creating phase = "creating"
	// lost is a machine whose Create failed, so that it may exist anyway, or one
	// that was deleted because its creation or build failed. It keeps its slot for
	// a while, so that a failure that repeats does not lead to one creation after
	// another.
	lost phase = "lost"
	// booting is a machine that this process created and that was never ready.
	// It has no runner.
	booting phase = "booting"
	// unknown is a machine that List found. It may have a runner.
	unknown phase = "unknown"
	// idle is a machine that is ready and was never given to a queue.
	idle phase = "idle"
	// starting is a machine that is being given to a queue.
	starting phase = "starting"
	// assigned is a machine that was given to a queue. It never gets another
	// runner, even if the first one did not start.
	assigned phase = "assigned"
	// deleting is a machine that only remains to be deleted. If it reached the
	// maximum lifetime, it may still run a job.
	deleting phase = "deleting"
)

type machine struct {
	// Machine is what the compute provider last reported. It has only a name
	// while the machine is creating or lost.
	compute.Machine

	phase phase
	// created is true if this process created the machine.
	created bool
	// since is when Create ended, when List found a machine that this process did
	// not create, or when a failed machine was deleted.
	since time.Time

	// queue is the queue of a machine that is starting or assigned.
	queue string
	// doubtful is set while it is not known whether the runner can still take a
	// job, because Start or RemoveRunner failed, or because an earlier process
	// started the runner. On a machine that is deleting, it means that the runner
	// may still have a job.
	doubtful bool
	// failed is set if Create failed but made the machine anyway, or if the
	// machine stopped before it was ever ready.
	failed bool
	// askedAt is when RemoveRunner was last called.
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
	return m.State == compute.StateRunning && m.Address.IsValid()
}

// count returns the number of machines in any of the phases.
func (p *Pool) count(phases ...phase) int {
	n := 0
	for _, m := range p.machines {
		if slices.Contains(phases, m.phase) {
			n++
		}
	}
	return n
}

// taken returns the number of machines that have a runner or may have one.
func (p *Pool) taken() int {
	n := p.count(starting, assigned, unknown)
	for _, m := range p.machines {
		if m.phase == deleting && m.doubtful && m.State != compute.StateStopped {
			n++
		}
	}
	return n
}

// covered returns how many jobs of the queue have a machine.
func (p *Pool) covered(queue string) int {
	n := 0
	for _, m := range p.machines {
		// Only machines that are starting or assigned cover a job. The others
		// may still name the queue they had.
		if (m.phase == starting || m.phase == assigned) && m.queue == queue {
			n++
		}
	}
	return n
}

// waiting returns how many jobs of the queue have no machine yet.
func (p *Pool) waiting(q *queue) int {
	return max(0, q.demand-p.covered(q.name))
}

func (p *Pool) forget(m *machine) {
	p.machines = slices.DeleteFunc(p.machines, func(other *machine) bool {
		return other == m
	})
}
