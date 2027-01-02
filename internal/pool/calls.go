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
	began, provider := time.Now(), s.provider
	clear(s.deleted)
	var found []compute.Machine
	var err error
	p.call(ctx, p.cfg.CallTimeout, &s.listing, func(ctx context.Context) {
		found, err = provider.List(ctx)
	}, func() {
		if err != nil {
			p.log.Error("cannot list machines", "compute", s.name, "error", err)
			if s.failingSince.IsZero() {
				s.failingSince = time.Now()
			}
			s.failure = err.Error()
			return
		}
		s.listed, s.listedAt = true, time.Now()
		s.failingSince, s.failure = time.Time{}, ""
		p.applyList(s, found, began)
		p.noteEmpty(s, began)
	})
}

// noteEmpty notes that a compute config that is paused or that no runner set uses has no
// machine left. It says so once, or forgets the config if that was removed. A machine that
// was requested right before that can appear late, and so can one that an earlier process
// requested right before it was killed. If the log had said so before the config was
// removed, one more list is enough, but not one that began before the removal.
func (p *Pool) noteEmpty(s *service, began time.Time) {
	if s.needed() || s.drained && !s.removed || p.count(at(s)) > 0 || began.Before(p.emptyFrom(s)) {
		return
	}
	if s.removed {
		p.services = slices.DeleteFunc(p.services, func(other *service) bool { return other == s })
		p.log.Info("the compute config that was removed has no machine left", "compute", s.name)
		return
	}
	s.drained = true
	if s.used {
		p.log.Info("this compute config has a max of 0 and no machine left, "+
			"so it can be removed together with all targets on it", "compute", s.name)
		return
	}
	p.log.Info("no runner set uses this compute config, and it has no machine left, "+
		"so it can be removed", "compute", s.name)
}

// emptyFrom returns when a List must begin at the earliest to show that no machine of a
// compute config can appear anymore that gets none.
func (p *Pool) emptyFrom(s *service) time.Time {
	since := latest(s.since, p.started)
	if s.removed && s.drained {
		return since
	}
	return since.Add(p.cfg.ReadyTimeout)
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
			p.fail(m.set, m.target, now, "its machine disappeared before it was ready")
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

// setOf returns the runner set that a machine was created for, or nil if this process
// never had it in its config. A job cannot change the name of its machine.
func (p *Pool) setOf(machine string) *set {
	_, tag, _ := compute.ParseName(machine)
	return p.findSet(func(s *set) bool { return s.tag == tag })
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
	m.target, m.creator, m.began = t, t.service.provider, time.Now()
	provider := m.creator
	request := compute.CreateRequest{Name: name, Variant: t.variant, SetupScript: s.setupScript}

	var got compute.Machine
	var err error
	p.call(ctx, t.service.createTimeout, &m.busy, func(ctx context.Context) {
		got, err = provider.Create(ctx, request)
	}, func() {
		m.since = time.Now()
		if err != nil {
			m.log.Error("cannot create machine", "variant", t.variant, "error", err)
			if provider == t.service.provider { // Otherwise what has changed may be the fix.
				p.fail(s, t, m.since, err.Error())
				t.restUntil = m.since.Add(p.cfg.CreateGrace)
			}
			m.phase = lost
			m.noteFailure(err.Error())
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
	target, provider := m.Machine, m.service.provider
	var status compute.Status
	var err error
	p.call(ctx, p.cfg.CallTimeout, &m.busy, func(ctx context.Context) {
		status, err = provider.Check(ctx, target)
	}, func() {
		if err != nil {
			status = compute.Status{}
		}
		p.noteReason(m, status.Reason)
		if err == nil {
			m.noteSuccess()
		}
		switch {
		case err != nil:
			m.log.Warn("cannot check machine", "error", err)
			m.noteFailure("the machine cannot be checked, see the log")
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
			// The note of an outdated machine is from another setup script.
			if reader, ok := m.set.jobs.(jobs.NoteReader); ok && !m.outdated() {
				reader.ReadNote(m.set.name, status.Note)
			}
		default:
			m.log.Info("machine has a runner", "queue", status.Queue)
			m.phase = assigned
			m.queue, m.claimed = status.Queue, true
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
	id, provider := jobs.Queue{RunnerSet: q.set.name, Name: q.name}, q.set.jobs
	p.call(ctx, p.cfg.CallTimeout, &m.busy, func(ctx context.Context) {
		runner, err = provider.NewRunner(ctx, id, m.Name)
	}, func() {
		if m.State == compute.StateStopped {
			p.fail(m.set, m.target, time.Now(), "its machine stopped before its runner was started")
		}
		if err != nil {
			// The machine was not touched, so another queue of its runner
			// set can have it.
			m.log.Error("cannot prepare runner", "queue", q.name, "error", err)
			m.phase = idle
			m.queue = ""
			q.returned()
			q.failedAt, q.failure = time.Now(), err.Error()
			q.retryAt = p.pause()
			return
		}
		q.failedAt, q.failure = time.Time{}, ""
		// This took a while. The machine was not looked at since, a List may have found
		// others that have a job, and the config may have changed.
		reason := p.unusable(m, time.Now())
		if m.set.max > 0 && m.set.unseen() {
			reason = "its runner set may already have the maximum number of machines"
		}
		if p.taken(at(m.service)) > m.service.max || m.set.max > 0 && p.taken(of(m.set)) > m.set.max {
			reason = "other machines already have the maximum number of jobs"
		}
		if m.outdated() {
			reason = configChanged
		}
		if reason != "" {
			m.discard(reason)
			return
		}
		p.startRunner(ctx, m, runner)
	})
}

func (p *Pool) startRunner(ctx context.Context, m *machine, runner jobs.Runner) {
	target, queue, provider := m.Machine, m.queue, m.service.provider
	var err error
	p.call(ctx, p.cfg.CallTimeout, &m.busy, func(ctx context.Context) {
		err = provider.Start(ctx, target, queue, runner)
	}, func() {
		m.phase = assigned
		m.askedAt = time.Now()
		if err != nil {
			m.log.Error("cannot start runner", "queue", queue, "error", err)
			m.noteFailure(err.Error())
			p.fail(m.set, m.target, m.askedAt, err.Error())
			m.doubtful = true
			m.retryAt = p.pause()
			return
		}
		m.log.Info("started runner", "queue", queue)
		p.succeeded(m, m.askedAt)
	})
}

// removeRunner asks whether the runner of a machine can go. The log has a failure once, and
// again only if it is another one or after a success, because this can go on for as long as
// the machine exists.
func (p *Pool) removeRunner(ctx context.Context, m *machine, now time.Time) {
	m.askedAt = now
	queue, provider := jobs.Queue{RunnerSet: m.set.name, Name: m.queue}, m.set.jobs
	var removed bool
	var err error
	p.call(ctx, p.cfg.CallTimeout, &m.busy, func(ctx context.Context) {
		removed, err = provider.RemoveRunner(ctx, queue, m.Name)
	}, func() {
		m.doubtful = err != nil
		if err == nil {
			m.notRemoved = ""
		}
		switch {
		case err != nil:
			if text := err.Error(); text != m.notRemoved {
				m.notRemoved = text
				m.log.Warn("cannot remove runner, so its machine stays until it stops or is too old, "+
					"or until a later attempt succeeds, and a job on it goes on",
					"queue", queue.Name, "error", err)
			}
			m.noteFailure(err.Error())
			m.retryAt = p.pause()
		case removed:
			m.discard("its runner was removed")
		default:
			m.noteSuccess()
			m.retryAt = p.pause()
		}
	})
}

func (p *Pool) delete(ctx context.Context, m *machine) {
	if m.deletingSince.IsZero() {
		m.deletingSince = time.Now()
	}
	id, provider := m.ID, m.service.provider
	var err error
	p.call(ctx, p.cfg.CallTimeout, &m.busy, func(ctx context.Context) {
		err = provider.Delete(ctx, id)
	}, func() {
		if err != nil {
			if errors.Is(err, compute.ErrDeleting) && time.Since(m.deletingSince) < deletionTime {
				m.log.Info("machine is not deleted yet", "error", err)
				m.noteSuccess() // An earlier error is over.
			} else {
				m.log.Error("cannot delete machine", "error", err)
				m.failure, m.failingSince = err.Error(), m.deletingSince
			}
			m.retryAt = p.pause()
			return
		}
		m.log.Info("deleted machine")
		m.service.deleted[m.ID] = true
		p.forget(m)
	})
}
