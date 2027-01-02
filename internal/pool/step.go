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
		return q.demand == 0 && p.covered(q.set, q.name) == 0 && q.needed() == 0 && !p.recent(q.failedAt, now)
	})
	p.retire(ctx, now)
	p.assign(ctx, now)
	p.shrink(now)
	p.grow(ctx, now)
	p.warnPaused()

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

// configChanged is why an outdated machine is deleted.
const configChanged = "the config has changed"

// expire gives up machines that are stopped or too old, and unused ones that are
// outdated.
func (p *Pool) expire(now time.Time) {
	for _, m := range p.machines {
		if m.busy || m.phase == lost || m.phase == deleting {
			continue
		}
		if m.outdated() && (m.phase == booting || m.phase == idle) {
			m.discard(configChanged)
			continue
		}
		if reason := p.unusable(m, now); reason != "" {
			if m.phase == booting {
				// The setup may be broken, or the machine cannot be reached.
				log, failure := m.log, "its machine was never ready: "+reason
				// If the machine stopped, the cause is its setup and not what the last
				// check found.
				if m.reason != "" && m.State != compute.StateStopped {
					log = log.With("last_check", m.reason)
					failure += ": " + m.reason
				}
				log.Warn("machine was never ready", "reason", reason)
				p.fail(m.set, m.target, now, failure)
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

// track updates since when a queue has more runners than jobs, how many of its jobs
// waited lately, and its place in the line, which it keeps as long as one of those got no
// machine.
func (p *Pool) track(q *queue, now time.Time) {
	covered := p.covered(q.set, q.name)

	if q.jobs() >= covered {
		q.surplusSince = time.Time{}
	} else if q.surplusSince.IsZero() {
		q.surplusSince = now
	}

	if n := len(q.waited); n > 0 {
		q.waited[n-1].at = now // It was so until now.
	}
	for i := range q.waited {
		// A job that got a machine does not need another one.
		q.waited[i].jobs = max(0, q.waited[i].jobs-max(0, covered-q.covered))
	}
	q.covered = covered
	q.waited = slices.DeleteFunc(q.waited, func(w waited) bool {
		return now.Sub(w.at) >= p.cfg.RetireAfter
	})
	// A job that comes now must not take over the place of one that waited too long ago.
	if q.needed() == 0 {
		q.place = 0
	}

	// Much more than can have a machine makes no difference, and could be a long list. One
	// more keeps the place while all compute configs are paused, and when one machine turns
	// out to have a runner although others still wait.
	limit := 1
	for _, service := range q.set.services {
		limit += service.max
	}
	current := waited{min(p.waiting(q), limit), now}
	q.waited = slices.DeleteFunc(q.waited, func(w waited) bool { return w.jobs <= current.jobs })
	q.waited = append(q.waited, current)
	if q.place == 0 && p.waiting(q) > 0 {
		p.places++
		q.place = p.places
	}
}

// retire takes back machines from queues that have more runners than jobs. Such
// a runner would wait for a job until its machine is too old.
func (p *Pool) retire(ctx context.Context, now time.Time) {
	for _, m := range p.machines {
		// Without a runner set there is nobody to ask, so the machine is left alone
		// until it stops or the set comes back.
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
		surplus := p.covered(q.set, q.name) - q.jobs()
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

// line returns the queues that wait for a machine now and may get one, those that
// have waited longest first. One that only keeps its place does not hold up the others.
func (p *Pool) line() []*queue {
	return p.inOrder(func(q *queue) bool { return p.waiting(q) > 0 && !p.held(q.set) })
}

// inOrder returns the queues that match and have a place, in the order of their places.
func (p *Pool) inOrder(match func(*queue) bool) []*queue {
	var queues []*queue
	for _, q := range p.queues {
		if q.place != 0 && match(q) {
			queues = append(queues, q)
		}
	}
	slices.SortFunc(queues, func(a, b *queue) int { return cmp.Compare(a.place, b.place) })
	return queues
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
	for _, q := range p.line() {
		if now.Before(q.retryAt) {
			continue
		}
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
			p.trim(p.reliable(s, now), p.neededIn(s)+s.min)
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

// grow creates machines that are missing. What works comes first: something that
// failed recently only gets a place that is free and that nobody else can use for
// a job. Otherwise it could take places from the others again and again.
func (p *Pool) grow(ctx context.Context, now time.Time) {
	coming := map[*set]int{}
	for _, s := range p.sets {
		coming[s] = p.coming(s, now)
	}

	// The machine for a place that is not free yet is only created in a later step,
	// but already counts towards the maximum of its runner set.
	planned := map[*set]int{}
	full := func(s *set) bool { return s.max > 0 && p.count(of(s))+planned[s] >= s.max }
	create := func(s *set, targets []*target) bool {
		i := slices.IndexFunc(targets, func(t *target) bool {
			return p.count(at(t.service)) < t.service.max
		})
		if i < 0 || full(s) {
			return false
		}
		p.create(ctx, s, targets[i])
		return true
	}
	findRoom := p.roomMaker(now)
	makeRoom := func(s *set, targets []*target) bool {
		if full(s) || !findRoom(targets) {
			return false
		}
		planned[s]++
		return true
	}
	onAny := func(s *set) bool {
		good, old, recent := p.usable(s, now)
		return create(s, slices.Concat(good, old, recent))
	}

	var ready, failed []want
	for _, q := range p.line() {
		if w := (want{q.set, p.waiting(q)}); p.recent(q.failedAt, now) {
			failed = append(failed, w)
		} else {
			ready = append(ready, w)
		}
	}
	// All ways to get a machine are tried for one job before the next one has its
	// turn, so that nobody behind it can take the place that is made for it.
	left := fill(ready, coming, func(s *set) bool {
		good, old, _ := p.usable(s, now)
		if create(s, good) || makeRoom(s, good) {
			return true
		}
		// These take turns. If a free place on one were better than making room on
		// another, the other might never get its turn.
		for i := range old {
			if one := old[i : i+1]; create(s, one) || makeRoom(s, one) {
				return true
			}
		}
		return false
	})
	fill(left, coming, onAny)
	fill(failed, coming, onAny)

	// Jobs come first, so what is left can wait for them.
	var spare []want
	for _, s := range p.sets {
		if !p.held(s) {
			spare = append(spare, want{s, s.min})
		}
	}
	// A set whose target failed must not take the only place again before the others
	// had their turn.
	slices.SortStableFunc(spare, func(a, b want) int { return a.set.failedAt.Compare(b.set.failedAt) })
	for i := range 3 {
		spare = fill(spare, coming, func(s *set) bool {
			good, old, recent := p.usable(s, now)
			return create(s, [][]*target{good, old, recent}[i])
		})
	}
}

// warnPaused says once for a runner set that its jobs wait because all of its compute
// configs are paused. A job that seems to wait may already have a machine that was not
// found or checked yet.
func (p *Pool) warnPaused() {
	for _, s := range p.sets {
		if s.warned || !s.paused() || s.unanswered() || p.unchecked(s) ||
			!slices.ContainsFunc(p.queues, func(q *queue) bool { return q.set == s && p.waiting(q) > 0 }) {
			continue
		}
		s.warned = true
		p.log.Warn("jobs wait because all compute configs of their runner set have a max of 0",
			"jobs", s.provider, "runner_set", s.name)
	}
}

// fill uses up machines to come for the ones that are wanted, and calls get for
// the others, one for each want and round. A want for which get does nothing is
// given up, so it neither blocks the others nor costs more the larger it is. The
// result is what is left of those.
func fill(wants []want, coming map[*set]int, get func(*set) bool) (left []want) {
	for len(wants) > 0 {
		var next []want
		for _, w := range wants {
			switch {
			case w.n == 0:
				continue
			case coming[w.set] > 0:
				coming[w.set]--
			case !get(w.set):
				left = append(left, w)
				continue
			}
			next = append(next, want{w.set, w.n - 1})
		}
		wants = next
	}
	return left
}

// roomMaker returns a function that finds a place for a job on one of some
// targets that are full. The machine for the job is created in a later step, once
// the place is free. Until then every step finds the same place again.
func (p *Pool) roomMaker(now time.Time) func([]*target) bool {
	// A queue that cannot get runners has no use for a machine.
	needed := map[*set]int{}
	for _, q := range p.queues {
		if !p.recent(q.failedAt, now) {
			needed[q.set] += q.needed()
		}
	}
	planned := map[*service]int{}
	return func(targets []*target) bool {
		i := slices.IndexFunc(targets, func(t *target) bool {
			return p.count(func(m *machine) bool {
				// A place may not become free soon if the deletion failed before.
				return m.service == t.service && m.retryAt.IsZero()
			}, deleting) > planned[t.service]
		})
		if i < 0 {
			i = slices.IndexFunc(targets, func(t *target) bool {
				m := p.dispensable(t.service, needed, now)
				if m != nil {
					m.discard("a job of another runner set needs its place")
				}
				return m != nil
			})
		}
		if i < 0 {
			return false
		}
		planned[targets[i].service]++
		return true
	}
}

// dispensable returns a machine that can be deleted at a service without a job
// having to wait for it, or nil if there is none. The jobs of each runner set need
// a number of machines, and keep those that are ready first.
func (p *Pool) dispensable(s *service, needed map[*set]int, now time.Time) *machine {
	for _, m := range p.unused(at(s)) {
		all := p.unused(p.reliable(m.set, now))
		if !m.busy && slices.Contains(all[:max(0, len(all)-needed[m.set])], m) {
			return m
		}
	}
	return nil
}
