package pool

import (
	"slices"
	"time"
)

// maxDoublings limits for how long a target that keeps failing is avoided.
const maxDoublings = 4

// recent reports whether something failed so short a time ago that it probably
// still does not work. It may then not take places from others.
func (p *Pool) recent(failedAt, now time.Time) bool {
	return now.Sub(failedAt) < p.cfg.ReadyTimeout
}

// avoided reports whether a job should rather wait for another target than use this
// one. The time doubles with each failure in a row. A machine that probably fails
// counts as one to come, so a target that never works would otherwise keep jobs
// from getting the next free place on one that works, again and again.
func (p *Pool) avoided(t *target, now time.Time) bool { return now.Before(p.avoidedUntil(t)) }

// avoidedUntil returns until when a target is avoided, or the zero Time if it never was.
func (p *Pool) avoidedUntil(t *target) time.Time {
	if t.failures == 0 {
		return time.Time{}
	}
	return t.failedAt.Add(p.cfg.ReadyTimeout << min(t.failures-1, maxDoublings))
}

// fail records that a machine of a target did not work, and why. Failures while the target
// is avoided, such as those of machines that were created together, count as one.
//
// The attempt used up the turn of the queues that have a place in the line, unless there is
// a good target for which they can wait. This includes those without a job that waits right
// now, because the next one would take over their place. Broken targets would otherwise keep
// the first place in the line, and all others could never use the place that they share.
//
// A target that the set does not have anymore says nothing about those that it has.
func (p *Pool) fail(s *set, t *target, now time.Time, why string) {
	if !slices.Contains(s.targets, t) {
		return
	}
	if !p.avoided(t, now) {
		t.failures++
	}
	t.failedAt = now
	t.failure, t.failureAt = why, now
	s.failedAt = now
	if good, _, _ := p.usable(s, now); len(good) > 0 || p.held(s) {
		return
	}
	for _, q := range p.inOrder(func(q *queue) bool { return q.set == s }) {
		p.places++
		q.place = p.places
	}
}

// down reports whether nobody can rely on the machines of a service, because
// what happened to them was not seen for a while.
func (p *Pool) down(s *service, now time.Time) bool {
	return !s.failingSince.IsZero() && now.Sub(s.failingSince) >= p.cfg.RetireAfter
}

// unseen reports whether a runner set may have machines that no List has shown yet. A
// service that cannot be listed only counts if the set has a maximum and still uses it.
// Otherwise one that is gone for good would stop the set forever.
func (s *set) unseen() bool { return len(s.unseenServices()) > 0 }

// unseenServices returns the services that unseen is about.
func (s *set) unseenServices() []*service {
	var unseen []*service
	for _, service := range s.services {
		if !service.answered() || s.max > 0 && !service.listed {
			unseen = append(unseen, service)
		}
	}
	for _, service := range s.former {
		if !service.answered() && !slices.Contains(unseen, service) {
			unseen = append(unseen, service)
		}
	}
	return unseen
}

// unanswered reports whether the first List of a service that may have machines of the
// runner set has not ended.
func (s *set) unanswered() bool {
	waits := func(service *service) bool { return !service.answered() }
	return slices.ContainsFunc(s.services, waits) || slices.ContainsFunc(s.former, waits)
}

// held reports whether a runner set must wait after a restart or a change of the config,
// because one of its queues may already have a machine for its job, or because the set may
// already have as many machines as it can.
func (p *Pool) held(s *set) bool {
	return s.unseen() || p.unchecked(s)
}

// unchecked reports whether a machine of a runner set waits for its first check after
// List found it. That settles whether it runs the job that a queue seems to wait for, or
// sets retryAt if it could not tell.
func (p *Pool) unchecked(s *set) bool {
	return slices.ContainsFunc(p.machines, func(m *machine) bool {
		return m.set == s && m.phase == unknown && m.canCheck() && m.retryAt.IsZero()
	})
}

// usable returns the targets on which a machine may be created if there is room,
// in the order in which to try them: those that have not failed, those that failed
// a while ago, and those that failed recently. The one that failed longest ago is
// the first of its kind, so that they take turns and each of them is tried.
//
// Targets that are avoided are left out if there is any other, even if that is
// full. Those that failed recently are also left out if there is any other. One on a
// service that is paused is always left out, and does not count as another one.
func (p *Pool) usable(s *set, now time.Time) (good, old, recent []*target) {
	var avoided []*target
	for _, t := range s.targets {
		switch {
		case t.service.paused(), !t.service.listed, !t.service.failingSince.IsZero(), p.resting(t, now):
		case t.failedAt.IsZero():
			good = append(good, t)
		case p.recent(t.failedAt, now):
			recent = append(recent, t)
		case p.avoided(t, now):
			avoided = append(avoided, t)
		default:
			old = append(old, t)
		}
	}
	if len(good)+len(old) == 0 {
		old = avoided
	}
	if len(good)+len(old) > 0 {
		recent = nil
	}
	byAge := func(a, b *target) int { return a.failedAt.Compare(b.failedAt) }
	slices.SortStableFunc(old, byAge)
	slices.SortStableFunc(recent, byAge)
	return good, old, recent
}

// resting keeps a creation or a build that always fails from being repeated at
// once. A machine that cannot be deleted for long does not hold up a job. Neither does
// one that another provider created, because what has changed may be the fix.
func (p *Pool) resting(t *target, now time.Time) bool { return now.Before(p.restsUntil(t)) }

// restsUntil returns until when a target rests, unless its failed machine is deleted
// earlier.
func (p *Pool) restsUntil(t *target) time.Time {
	until := t.restUntil
	for _, m := range p.machines {
		if m.target == t && m.failed && m.phase == deleting && m.creator == t.service.provider {
			until = latest(until, m.since.Add(p.cfg.ReadyTimeout))
		}
	}
	return until
}

func latest(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

// succeeded forgets that the target of a machine failed, once a runner started on
// it. A machine that is only ready does not prove that it works. The set can also
// afford to prefer its other targets again that are not avoided anymore. Without a
// success they keep their order, so that all of them get a turn.
//
// A target still rests after a creation that failed. A machine that was created
// before does not prove that another one can be. One that is outdated proves nothing
// about the targets that the set has now.
func (p *Pool) succeeded(m *machine, now time.Time) {
	if m.outdated() {
		return
	}
	m.target.failures = 0
	for _, t := range m.set.targets {
		if !p.avoided(t, now) {
			t.failedAt = time.Time{}
		}
	}
}
