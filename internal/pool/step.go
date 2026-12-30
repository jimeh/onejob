package pool

import (
	"cmp"
	"context"
	"slices"
	"time"

	"github.com/jimeh/onejob/internal/compute"
)

// step is the only place that decides what happens to machines. It starts calls
// but does not wait for them. The result of a call leads to another step.
func (p *Pool) step(ctx context.Context, now time.Time) {
	p.expire(now)
	for _, q := range p.queues {
		p.track(q, now)
	}
	p.queues = slices.DeleteFunc(p.queues, func(q *queue) bool {
		return q.demand == 0 && p.covered(q.set, q.name) == 0 && !now.Before(q.retryAt)
	})
	p.retire(ctx, now)
	p.assign(ctx, now)
	p.shrink(now)
	p.grow(ctx, now)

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
			if m.phase == booting {
				// The setup may be broken, or the machine cannot be reached.
				m.log.Warn("machine was never ready", "reason", reason)
				m.target.failedAt = now
				if m.State == compute.StateStopped {
					m.failed = true
					m.target.restUntil = now.Add(p.cfg.CreateGrace)
				}
			}
			m.discard(reason)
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
	covered := p.covered(q.set, q.name)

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
	for _, m := range p.machines {
		// Without a runner set there is nobody to ask, so the machine is left alone
		// until it stops.
		if m.phase != assigned || m.set == nil || !m.due(now) {
			continue
		}
		// A doubtful runner may be removed already, so its queue cannot rely on it
		// even if it has enough jobs again. While the service is down, nothing else
		// shows that a runner is done.
		if m.doubtful || p.down(m.service, now) && now.Sub(m.askedAt) >= p.cfg.RetireAfter {
			p.removeRunner(ctx, m, now)
		}
	}

	for _, q := range p.queues {
		if q.surplusSince.IsZero() || now.Sub(q.surplusSince) < p.cfg.RetireAfter {
			continue
		}
		surplus := p.covered(q.set, q.name) - q.demand
		var candidates []*machine
		for _, m := range p.machines {
			if m.phase != assigned || m.set != q.set || m.queue != q.name {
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

// line returns the queues that wait for a machine and may get one, those that
// have waited longest first. Queues that cannot get a runner at the moment are
// separate, because they must not hold up others.
func (p *Pool) line(now time.Time) (ready, paused []*queue) {
	for _, q := range p.queues {
		switch {
		case q.place == 0 || p.held(q.set):
		case now.Before(q.retryAt):
			paused = append(paused, q)
		default:
			ready = append(ready, q)
		}
	}
	byPlace := func(a, b *queue) int { return cmp.Compare(a.place, b.place) }
	slices.SortFunc(ready, byPlace)
	slices.SortFunc(paused, byPlace)
	return ready, paused
}

// assign gives idle machines to the queues that have waited longest.
func (p *Pool) assign(ctx context.Context, now time.Time) {
	for {
		q, m := p.nextStart(now)
		if q == nil {
			return
		}
		m.phase = starting
		m.queue = q.name
		q.place = 0 // It joins the end of the line if it still waits.
		p.track(q, now)
		p.newRunner(ctx, m, q)
	}
}

// nextStart returns the first queue in the line that can have a machine, and the
// oldest machine for it.
func (p *Pool) nextStart(now time.Time) (*queue, *machine) {
	ready, _ := p.line(now)
	for _, q := range ready {
		// Idle machines are only created below the maximum. The limits here matter
		// if a provider does not list a machine for a while, and it shows up again.
		if q.set.max > 0 && p.taken(of(q.set)) >= q.set.max {
			continue
		}
		var oldest *machine
		for _, m := range p.machines {
			if m.set == q.set && m.phase == idle && p.taken(at(m.service)) < m.service.max &&
				(oldest == nil || m.CreatedAt.Before(oldest.CreatedAt)) {
				oldest = m
			}
		}
		if oldest != nil {
			return q, oldest
		}
	}
	return nil, nil
}

// shrink deletes machines without a queue that are above a limit, or that nobody
// needs.
func (p *Pool) shrink(now time.Time) {
	for _, s := range p.services {
		p.trim(at(s), s.max-p.taken(at(s)))
	}
	for _, s := range p.sets {
		if s.max > 0 {
			p.trim(of(s), s.max-p.taken(of(s)))
		}
		if !p.held(s) {
			p.trim(p.reliable(s, now), p.waitingIn(s)+s.min)
		}
	}
}

// trim deletes machines without a queue until only so many are left.
func (p *Pool) trim(match filter, keep int) {
	machines := p.unused(match)
	for _, m := range machines[:max(0, len(machines)-max(0, keep))] {
		if !m.busy { // Otherwise it goes once its check ended.
			m.discard("not needed")
		}
	}
}

// want is a number of machines that a runner set should have for one purpose.
type want struct {
	set *set
	n   int
}

// grow creates machines that are missing.
func (p *Pool) grow(ctx context.Context, now time.Time) {
	createOn := func(targets func(*set) []*target) func(*set) bool {
		return func(s *set) bool {
			if s.max > 0 && p.count(of(s)) >= s.max {
				return false
			}
			for _, t := range targets(s) {
				if p.count(at(t.service)) < t.service.max {
					p.create(ctx, s, t)
					return true
				}
			}
			return false
		}
	}
	// A failed target comes after the good ones of all sets. Otherwise a set that
	// always fails could take a shared place again and again.
	onGood := createOn(func(s *set) []*target { good, _ := p.usable(s, now); return good })
	onFailed := createOn(func(s *set) []*target { _, failed := p.usable(s, now); return failed })

	ready, paused := p.line(now)
	var waiting []want
	for _, q := range slices.Concat(ready, paused) {
		waiting = append(waiting, want{q.set, p.waiting(q)})
	}
	p.fill(waiting, now, onGood)
	p.fill(waiting, now, onFailed)
	p.fill(waiting[:len(ready)], now, p.roomMaker(now))

	// Jobs come first, so what is left can wait for them.
	var spare []want
	for _, s := range p.sets {
		if s.min > 0 && !p.held(s) {
			spare = append(spare, want{s, p.waitingIn(s) + s.min})
		}
	}
	p.fill(spare, now, onGood)
	p.fill(spare, now, onFailed)
}

// fill calls get for the machines that are wanted and not to come yet, one for
// each want and round. A want for which get does nothing is given up, so it
// neither blocks the others nor costs more the larger it is.
func (p *Pool) fill(wants []want, now time.Time, get func(*set) bool) {
	coming := map[*set]int{}
	for _, w := range wants {
		coming[w.set] = p.count(p.reliable(w.set, now), idle, booting, creating, lost)
	}
	for len(wants) > 0 {
		var next []want
		for _, w := range wants {
			if w.n == 0 {
				continue
			}
			if coming[w.set] > 0 {
				coming[w.set]--
			} else if !get(w.set) {
				continue
			}
			next = append(next, want{w.set, w.n - 1})
		}
		wants = next
	}
}

// roomMaker returns a function that finds a place for a job on a service that is
// full. The machine for the job is created in a later step, once the place is
// free. Until then every step finds the same place again.
func (p *Pool) roomMaker(now time.Time) func(*set) bool {
	plannedAt := map[*service]int{}
	plannedFor := map[*set]int{}
	return func(s *set) bool {
		if s.max > 0 && p.count(of(s))+plannedFor[s] >= s.max {
			return false
		}
		// All of them are full, because the job did not get a machine.
		good, failed := p.usable(s, now)
		targets := slices.Concat(good, failed)

		i := slices.IndexFunc(targets, func(t *target) bool {
			return p.count(func(m *machine) bool {
				// A place may not become free soon if the deletion failed before.
				return m.service == t.service && m.retryAt.IsZero()
			}, deleting) > plannedAt[t.service]
		})
		if i < 0 {
			i = slices.IndexFunc(targets, func(t *target) bool {
				m := p.dispensable(t.service, now)
				if m != nil {
					m.discard("a job of another runner set needs its place")
				}
				return m != nil
			})
		}
		if i < 0 {
			return false
		}
		plannedAt[targets[i].service]++
		plannedFor[s]++
		return true
	}
}

// dispensable returns a machine that can be deleted at a service without a job
// having to wait for it, or nil if there is none.
func (p *Pool) dispensable(s *service, now time.Time) *machine {
	for _, m := range p.unused(at(s)) {
		if m.busy {
			continue
		}
		needed := 0
		for _, q := range p.queues {
			if q.set == m.set && !now.Before(q.retryAt) {
				needed += p.waiting(q)
			}
		}
		if p.count(p.reliable(m.set, now), idle, booting) > needed {
			return m
		}
	}
	return nil
}
