package pool

import (
	"context"
	"crypto/rand"
	"slices"
	"strings"
	"time"

	"github.com/jimeh/onejob/internal/access"
	"github.com/jimeh/onejob/internal/compute"
	"github.com/jimeh/onejob/internal/jobs"
)

func (p *Pool) list(ctx context.Context) {
	began := time.Now()
	clear(p.deleted)
	var found []compute.Machine
	var err error
	p.call(ctx, &p.listing, func(ctx context.Context) {
		found, err = p.compute.List(ctx)
	}, func() {
		if err != nil {
			p.log.Error("cannot list machines", "error", err)
			return
		}
		p.applyList(found, began)
	})
}

// applyList updates the machines. Other calls may have ended since the List
// began, so what it says can be older than what the pool already knows.
func (p *Pool) applyList(found []compute.Machine, began time.Time) {
	now := time.Now()
	p.listed = true

	listed := make(map[*machine]bool, len(found))
	for _, f := range found {
		if p.deleted[f.ID] {
			continue
		}
		m := p.find(f)
		if m == nil {
			m = &machine{Machine: f, phase: unknown}
			m.setDefaultAge(now)
			p.machines = append(p.machines, m)
			p.log.Info("found machine", "machine", m.Name, "state", m.State)
		}
		listed[m] = true

		switch m.phase {
		case creating, deleting:
			// Create or Delete will report it.
		case lost:
			m.Machine = f
			m.failed = true
			p.discard(m, "its creation failed")
		case booting, unknown, idle, starting, assigned:
			m.State = f.State
			m.Address = f.Address
		}
	}

	p.machines = slices.DeleteFunc(p.machines, func(m *machine) bool {
		switch {
		case listed[m], m.phase == creating, m.phase == deleting:
			return false
		case m.phase == starting:
			// Forgetting it now and finding it again could give it a second runner
			// while the first one is still being started.
			return false
		case began.Before(m.since.Add(p.cfg.CreateGrace)):
			// A new machine may not be visible yet, and must keep its slot.
			return false
		}
		p.log.Info("machine is gone", "machine", m.Name, "phase", m.phase, "queue", m.queue)
		return true
	})
}

// find returns the machine that List found, or nil if it is new.
func (p *Pool) find(f compute.Machine) *machine {
	for _, m := range p.machines {
		if m.ID == f.ID {
			return m
		}
		if (m.phase == creating || m.phase == lost) && m.Name == f.Name {
			return m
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

func (p *Pool) create(ctx context.Context) {
	name := "onejob-" + strings.ToLower(rand.Text()[:12])
	m := &machine{Machine: compute.Machine{Name: name}, phase: creating}
	p.machines = append(p.machines, m)

	var got compute.Machine
	var err error
	p.call(ctx, &m.busy, func(ctx context.Context) {
		var userData string
		userData, err = p.access.UserData(name, p.jobs.SetupScript())
		if err != nil {
			return
		}
		got, err = p.compute.Create(ctx, compute.CreateRequest{Name: name, UserData: userData})
	}, func() {
		m.since = time.Now()
		if err != nil {
			p.log.Error("cannot create machine", "machine", name, "error", err)
			m.phase = lost
			return
		}
		p.log.Info("created machine", "machine", name)
		m.Machine = got
		m.Name = name
		m.setDefaultAge(m.since)
		m.phase = booting
	})
}

func (p *Pool) check(ctx context.Context, m *machine) {
	target := m.Machine
	var status access.Status
	var err error
	p.call(ctx, &m.busy, func(ctx context.Context) {
		status, err = p.access.Check(ctx, target)
	}, func() {
		switch {
		case err != nil:
			p.log.Warn("cannot check machine", "machine", m.Name, "error", err)
			m.retryAt = p.pause()
		case !status.Ready:
			m.retryAt = p.pause()
		case status.Queue == "" && m.phase == unknown:
			// A job with root access can remove the record of its queue, so this
			// machine may have run one.
			p.discard(m, "found without a queue")
		case status.Queue == "":
			p.log.Info("machine is idle", "machine", m.Name)
			m.phase = idle
		default:
			p.log.Info("machine has a runner", "machine", m.Name, "queue", status.Queue)
			m.phase = assigned
			m.queue = status.Queue
			// The machine does not know whether its runner was removed or ever
			// started. Only RemoveRunner can tell.
			m.doubtful = true
		}
	})
}

// newRunner prepares a runner for the machine and then starts it.
func (p *Pool) newRunner(ctx context.Context, m *machine, q *queue) {
	var runner jobs.Runner
	var err error
	p.call(ctx, &m.busy, func(ctx context.Context) {
		runner, err = p.jobs.NewRunner(ctx, q.name, m.Name)
	}, func() {
		if err != nil {
			// The machine was not touched, so another queue can have it.
			p.log.Error("cannot prepare runner",
				"machine", m.Name, "queue", q.name, "error", err)
			m.phase = idle
			m.queue = ""
			q.retryAt = p.pause()
			return
		}
		// This took a while, and the machine was not looked at since.
		if reason := p.unusable(m, time.Now()); reason != "" {
			p.discard(m, reason)
			return
		}
		p.startRunner(ctx, m, runner)
	})
}

func (p *Pool) startRunner(ctx context.Context, m *machine, runner jobs.Runner) {
	target, queue := m.Machine, m.queue
	var err error
	p.call(ctx, &m.busy, func(ctx context.Context) {
		err = p.access.Start(ctx, target, queue, runner)
	}, func() {
		m.phase = assigned
		if err != nil {
			p.log.Error("cannot start runner",
				"machine", m.Name, "queue", queue, "error", err)
			m.doubtful = true
			m.retryAt = p.pause()
			return
		}
		p.log.Info("started runner", "machine", m.Name, "queue", queue)
	})
}

func (p *Pool) removeRunner(ctx context.Context, m *machine, now time.Time) {
	m.askedAt = now
	queue := m.queue
	var removed bool
	var err error
	p.call(ctx, &m.busy, func(ctx context.Context) {
		removed, err = p.jobs.RemoveRunner(ctx, queue, m.Name)
	}, func() {
		m.doubtful = err != nil
		switch {
		case err != nil:
			p.log.Error("cannot remove runner",
				"machine", m.Name, "queue", queue, "error", err)
			m.retryAt = p.pause()
		case removed:
			p.discard(m, "its runner is not needed")
		default:
			m.retryAt = p.pause()
		}
	})
}

func (p *Pool) delete(ctx context.Context, m *machine) {
	var err error
	p.call(ctx, &m.busy, func(ctx context.Context) {
		err = p.compute.Delete(ctx, m.ID)
	}, func() {
		if err != nil {
			p.log.Error("cannot delete machine", "machine", m.Name, "error", err)
			m.retryAt = p.pause()
			return
		}
		p.log.Info("deleted machine", "machine", m.Name)
		p.deleted[m.ID] = true
		if m.failed {
			m.Machine = compute.Machine{Name: m.Name}
			m.phase = lost
			m.since = time.Now()
			return
		}
		p.forget(m)
	})
}
