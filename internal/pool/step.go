package pool

import (
	"context"
	"slices"
	"time"

	"github.com/jimeh/onejob/internal/compute"
)

// step is the only place that decides what happens to machines. It starts calls
// but does not wait for them. The result of a call leads to another step.
func (p *Pool) step(ctx context.Context, now time.Time) {
	if !p.listed {
		// Machines of an earlier process may exist.
		return
	}

	p.expire(now)
	for _, q := range p.queues {
		p.track(q, now)
	}
	p.retire(ctx, now)
	if !p.recovering() {
		p.assign(ctx, now)
		p.resize(ctx, now)
	}

	for _, m := range p.machines {
		if !m.due(now) {
			continue
		}
		switch m.phase {
		case booting, unknown:
			if m.canCheck() {
				p.check(ctx, m)
			}
		case deleting:
			p.delete(ctx, m)
		case creating, lost, idle, starting, assigned:
		}
	}
}

// expire gives up machines that are stopped or too old.
func (p *Pool) expire(now time.Time) {
	for _, m := range p.machines {
		if m.busy || m.phase == lost || m.phase == deleting {
			continue
		}
		if reason := p.unusable(m, now); reason != "" {
			m.failed = m.phase == booting && m.State == compute.StateStopped
			if m.phase == booting {
				// The setup may be broken, or the machine cannot be reached.
				p.log.Warn("machine was never ready", "machine", m.Name, "reason", reason)
			}
			p.discard(m, reason)
		}
	}
}

// unusable returns why a machine must be given up, or nothing if it is fine.
func (p *Pool) unusable(m *machine, now time.Time) string {
	age := now.Sub(m.CreatedAt)
	switch {
	case m.State == compute.StateStopped:
		return "stopped"
	case age >= p.cfg.MaxLifetime:
		return "reached the maximum lifetime"
	case m.phase == booting && now.Sub(m.since) >= p.cfg.ReadyTimeout:
		return "not ready in time"
	case (m.phase == idle || m.phase == starting) && age >= p.cfg.MaxIdle:
		return "idle for too long"
	}
	return ""
}

// track updates the place of a queue in the line, and since when it has more
// runners than jobs.
func (p *Pool) track(q *queue, now time.Time) {
	covered := p.covered(q.name)

	if q.demand <= covered {
		q.place = 0
	} else if q.place == 0 {
		p.places++
		q.place = p.places
	}

	if q.demand >= covered {
		q.surplusSince = time.Time{}
	} else if q.surplusSince.IsZero() {
		q.surplusSince = now
	}
}

// retire takes back machines from queues that have more runners than jobs. Such
// a runner would wait for a job until its machine is too old.
func (p *Pool) retire(ctx context.Context, now time.Time) {
	// A doubtful runner may be removed already, so its queue cannot rely on it
	// even if it has enough jobs again.
	for _, m := range p.machines {
		if m.phase == assigned && m.doubtful && m.due(now) {
			p.removeRunner(ctx, m, now)
		}
	}

	for _, q := range p.queues {
		if q.surplusSince.IsZero() || now.Sub(q.surplusSince) < p.cfg.RetireAfter {
			continue
		}
		surplus := p.covered(q.name) - q.demand
		var candidates []*machine
		for _, m := range p.machines {
			if m.phase != assigned || m.queue != q.name {
				continue
			}
			if m.busy || m.doubtful {
				// This one may go already. Asking another one as well could remove
				// the runner that a remaining job needs.
				surplus--
			} else if m.due(now) {
				candidates = append(candidates, m)
			}
		}
		// Runners that have a job are asked again and again, so the others must
		// get their turn first.
		slices.SortStableFunc(candidates, func(a, b *machine) int {
			return a.askedAt.Compare(b.askedAt)
		})
		for _, m := range candidates[:min(len(candidates), max(0, surplus))] {
			p.removeRunner(ctx, m, now)
		}
	}
}

// recovering reports whether a machine that List found was not checked yet. It
// may already run the job that a queue seems to wait for. The first check settles
// that, or sets retryAt if it could not tell.
func (p *Pool) recovering() bool {
	return slices.ContainsFunc(p.machines, func(m *machine) bool {
		return m.phase == unknown && m.canCheck() && m.retryAt.IsZero()
	})
}

// assign gives idle machines to the queues that have waited longest.
func (p *Pool) assign(ctx context.Context, now time.Time) {
	// Idle machines are only created below the maximum. The limit here matters if
	// the provider does not list a machine for a while, and it shows up again.
	for p.taken() < p.cfg.Max {
		q, m := p.nextQueue(now), p.oldestIdle()
		if q == nil || m == nil {
			return
		}
		m.phase = starting
		m.queue = q.name
		q.place = 0 // It joins the end of the line if it still waits.
		p.track(q, now)
		p.newRunner(ctx, m, q)
	}
}

func (p *Pool) nextQueue(now time.Time) *queue {
	var next *queue
	for _, q := range p.queues {
		if q.place == 0 || now.Before(q.retryAt) {
			continue
		}
		if next == nil || q.place < next.place {
			next = q
		}
	}
	return next
}

func (p *Pool) oldestIdle() *machine {
	var oldest *machine
	for _, m := range p.machines {
		if m.phase == idle && (oldest == nil || m.CreatedAt.Before(oldest.CreatedAt)) {
			oldest = m
		}
	}
	return oldest
}

// resize deletes machines that nobody needs, and creates those that are missing.
func (p *Pool) resize(ctx context.Context, now time.Time) {
	need := p.cfg.Min
	for _, q := range p.queues {
		need += p.waiting(q)
	}

	keep := max(0, min(need, p.cfg.Max-p.taken()))
	excess := p.count(booting, idle) - keep
	for _, ph := range []phase{booting, idle} {
		for _, m := range slices.Backward(p.machines) {
			if m.phase != ph || excess <= 0 {
				continue
			}
			excess--
			if !m.busy { // Otherwise it goes once its check ended.
				p.discard(m, "not needed")
			}
		}
	}

	// A lost machine counts as one to come, so that a Create that always fails is
	// not repeated until the maximum is reached.
	coming := p.count(idle, booting, creating, lost)
	for _, m := range p.machines {
		// A failed machine will be lost once it is deleted. One that cannot be
		// deleted for long must not hold up a job.
		if m.phase == deleting && m.failed && now.Sub(m.since) < p.cfg.ReadyTimeout {
			coming++
		}
	}
	for range min(need-coming, p.cfg.Max-len(p.machines)) {
		p.create(ctx)
	}
}

// discard marks a machine for deletion.
func (p *Pool) discard(m *machine, reason string) {
	p.log.Info("deleting machine",
		"machine", m.Name, "phase", m.phase, "queue", m.queue, "reason", reason)
	m.phase = deleting
	m.retryAt = time.Time{}
}
