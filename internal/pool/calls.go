package pool

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/jimeh/onejob/internal/compute"
	"github.com/jimeh/onejob/internal/jobs"
)

// deletionTime is how long a deletion may take before the log has an error, if the
// provider says that it only needs more time.
const deletionTime = 10 * time.Minute

func (p *Pool) list(ctx context.Context, s *service) {
	began := time.Now()
	clear(s.deleted)
	var found []compute.Machine
	var err error
	p.call(ctx, p.cfg.CallTimeout, &s.listing, func(ctx context.Context) {
		found, err = s.provider.List(ctx)
	}, func() {
		if err != nil {
			p.log.Error("cannot list machines", "compute", s.name, "error", err)
			if s.failingSince.IsZero() {
				s.failingSince = time.Now()
			}
			return
		}
		s.listed = true
		s.failingSince = time.Time{}
		p.applyList(s, found, began)
		p.logDrained(s, began)
	})
}

// logDrained says once that a compute config is not needed anymore. A machine
// that an earlier process requested right before it was killed can appear late.
func (p *Pool) logDrained(s *service, began time.Time) {
	if s.used || s.drained || p.count(at(s)) > 0 || began.Sub(p.started) < p.cfg.ReadyTimeout {
		return
	}
	s.drained = true
	p.log.Info("no runner set uses this compute config, and it has no machine left, "+
		"so it can be removed", "compute", s.name)
}

// applyList updates the machines of a service. Other calls may have ended since
// the List began, so what it says can be older than what the pool already knows.
func (p *Pool) applyList(s *service, found []compute.Machine, began time.Time) {
	now := time.Now()

	listed := make(map[*machine]bool, len(found))
	for _, f := range found {
		if s.deleted[f.ID] {
			continue
		}
		m := p.find(s, f)
		if m == nil {
			m = p.newMachine(f, unknown, s, p.setOf(f.Name))
			m.setDefaultAge(now)
			m.log.Info("found machine", "state", m.State)
		}
		listed[m] = true

		switch m.phase {
		case creating, deleting:
			// Create or Delete will report it.
		case lost:
			m.Machine = f
			m.failed = true
			m.discard("its creation failed")
		case booting, unknown, idle, starting, assigned:
			m.State = f.State
			m.Handle = f.Handle
		}
	}

	p.machines = slices.DeleteFunc(p.machines, func(m *machine) bool {
		switch {
		case m.service != s, listed[m], m.phase == creating, m.phase == deleting:
			return false
		case m.phase == starting:
			// Forgetting it now and finding it again could give it a second runner
			// while the first one is still being started.
			return false
		case began.Before(m.since.Add(p.cfg.CreateGrace)):
			// A new machine may not be visible yet, and must keep its slot.
			return false
		}
		m.log.Info("machine is gone", "phase", m.phase, "queue", m.queue)
		if m.phase == booting {
			p.fail(m.set, m.target, now)
		}
		return true
	})
}

// find returns the machine that List found, or nil if it is new.
func (p *Pool) find(s *service, f compute.Machine) *machine {
	for _, m := range p.machines {
		if m.service != s {
			continue
		}
		if m.ID == f.ID {
			return m
		}
		if (m.phase == creating || m.phase == lost) && m.Name == f.Name {
			return m
		}
	}
	return nil
}

// setOf returns the runner set that a machine was created for, or nil if there is
// none with that name anymore. A job cannot change the name of its machine.
func (p *Pool) setOf(machine string) *set {
	_, tag, _ := compute.ParseName(machine)
	for _, s := range p.sets {
		if s.tag == tag {
			return s
		}
	}
	return nil
}

// setDefaultAge keeps a provider that does not report the age of a machine from
// making it look too old.
func (m *machine) setDefaultAge(now time.Time) {
	if m.CreatedAt.IsZero() {
		m.CreatedAt = now
	}
}

func (p *Pool) create(ctx context.Context, s *set, t *target) {
	name := compute.NewName(t.service.tag, s.tag)
	m := p.newMachine(compute.Machine{Name: name}, creating, t.service, s)
	m.target = t

	var got compute.Machine
	var err error
	p.call(ctx, t.service.createTimeout, &m.busy, func(ctx context.Context) {
		got, err = t.service.provider.Create(ctx, compute.CreateRequest{
			Name: name, Variant: t.variant, SetupScript: s.jobs.SetupScript(s.name),
		})
	}, func() {
		m.since = time.Now()
		if err != nil {
			m.log.Error("cannot create machine", "variant", t.variant, "error", err)
			p.fail(s, t, m.since)
			t.restUntil = m.since.Add(p.cfg.CreateGrace)
			m.phase = lost
			if errors.Is(err, compute.ErrNotCreated) {
				p.forget(m)
			}
			return
		}
		m.log.Info("created machine", "variant", t.variant)
		m.Machine = got
		m.Name = name
		m.setDefaultAge(m.since)
		m.phase = booting
	})
}

func (p *Pool) check(ctx context.Context, m *machine) {
	target := m.Machine
	var status compute.Status
	var err error
	p.call(ctx, p.cfg.CallTimeout, &m.busy, func(ctx context.Context) {
		status, err = m.service.provider.Check(ctx, target)
	}, func() {
		if err != nil {
			status = compute.Status{}
		}
		p.noteReason(m, status.Reason)
		switch {
		case err != nil:
			m.log.Warn("cannot check machine", "error", err)
			m.retryAt = p.pause()
		case !status.Ready:
			m.retryAt = p.pause()
		case status.Queue == "" && m.phase == unknown:
			// A job with root access can remove the record of its queue, so this
			// machine may have run one.
			m.discard("found without a queue")
		case status.Queue == "":
			m.log.Info("machine is idle")
			m.phase = idle
		default:
			m.log.Info("machine has a runner", "queue", status.Queue)
			m.phase = assigned
			m.queue = status.Queue
			// The machine does not know whether its runner was removed or ever
			// started. Only RemoveRunner can tell.
			m.doubtful = true
		}
	})
}

// noteReason keeps why a machine is not ready, and warns once if that lasts. The
// cause may be a setting that keeps onejob from reaching all machines. A machine that
// was found would otherwise hold its place without a word.
func (p *Pool) noteReason(m *machine, reason string) {
	m.reason = reason
	switch now := time.Now(); {
	case reason == "":
		m.reasonSince, m.warned = time.Time{}, false
	case m.reasonSince.IsZero():
		m.reasonSince = now
	case !m.warned && now.Sub(m.reasonSince) >= p.cfg.ReadyTimeout/2:
		m.warned = true
		m.log.Warn("machine is still not ready", "reason", reason)
	}
}

// newRunner prepares a runner for the machine and then starts it.
func (p *Pool) newRunner(ctx context.Context, m *machine, q *queue) {
	var runner jobs.Runner
	var err error
	id := jobs.Queue{RunnerSet: q.set.name, Name: q.name}
	p.call(ctx, p.cfg.CallTimeout, &m.busy, func(ctx context.Context) {
		runner, err = q.set.jobs.NewRunner(ctx, id, m.Name)
	}, func() {
		if m.State == compute.StateStopped {
			p.fail(m.set, m.target, time.Now())
		}
		if err != nil {
			// The machine was not touched, so another queue of its runner
			// set can have it.
			m.log.Error("cannot prepare runner", "queue", q.name, "error", err)
			m.phase = idle
			m.queue = ""
			q.returned()
			q.failedAt = time.Now()
			q.retryAt = p.pause()
			return
		}
		q.failedAt = time.Time{}
		// This took a while. The machine was not looked at since, and a List may
		// have found others that have a job.
		reason := p.unusable(m, time.Now())
		if p.taken(at(m.service)) > m.service.max || m.set.max > 0 && p.taken(of(m.set)) > m.set.max {
			reason = "other machines already have the maximum number of jobs"
		}
		if reason != "" {
			m.discard(reason)
			return
		}
		p.startRunner(ctx, m, runner)
	})
}

func (p *Pool) startRunner(ctx context.Context, m *machine, runner jobs.Runner) {
	target, queue := m.Machine, m.queue
	var err error
	p.call(ctx, p.cfg.CallTimeout, &m.busy, func(ctx context.Context) {
		err = m.service.provider.Start(ctx, target, queue, runner)
	}, func() {
		m.phase = assigned
		m.askedAt = time.Now()
		if err != nil {
			m.log.Error("cannot start runner", "queue", queue, "error", err)
			p.fail(m.set, m.target, m.askedAt)
			m.doubtful = true
			m.retryAt = p.pause()
			return
		}
		m.log.Info("started runner", "queue", queue)
		p.succeeded(m, m.askedAt)
	})
}

func (p *Pool) removeRunner(ctx context.Context, m *machine, now time.Time) {
	m.askedAt = now
	queue := jobs.Queue{RunnerSet: m.set.name, Name: m.queue}
	var removed bool
	var err error
	p.call(ctx, p.cfg.CallTimeout, &m.busy, func(ctx context.Context) {
		removed, err = m.set.jobs.RemoveRunner(ctx, queue, m.Name)
	}, func() {
		m.doubtful = err != nil
		switch {
		case err != nil:
			m.log.Error("cannot remove runner", "queue", queue.Name, "error", err)
			m.retryAt = p.pause()
		case removed:
			m.discard("its runner was removed")
		default:
			m.retryAt = p.pause()
		}
	})
}

func (p *Pool) delete(ctx context.Context, m *machine) {
	if m.deletingSince.IsZero() {
		m.deletingSince = time.Now()
	}
	var err error
	p.call(ctx, p.cfg.CallTimeout, &m.busy, func(ctx context.Context) {
		err = m.service.provider.Delete(ctx, m.ID)
	}, func() {
		if err != nil {
			if errors.Is(err, compute.ErrDeleting) && time.Since(m.deletingSince) < deletionTime {
				m.log.Info("machine is not deleted yet", "error", err)
			} else {
				m.log.Error("cannot delete machine", "error", err)
			}
			m.retryAt = p.pause()
			return
		}
		m.log.Info("deleted machine")
		m.service.deleted[m.ID] = true
		p.forget(m)
	})
}
