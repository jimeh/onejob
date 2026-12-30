package pool

import (
	"slices"
	"time"
)

// forgetAfter is how old the failure of a target must be before the success of
// another one makes the pool prefer it again.
const forgetAfter = 30 * time.Minute

// recent reports whether something failed so short a time ago that it probably
// still does not work. It may then not take places from others.
func (p *Pool) recent(failedAt, now time.Time) bool {
	return now.Sub(failedAt) < p.cfg.ReadyTimeout
}

// down reports whether nobody can rely on the machines of a service, because
// what happened to them was not seen for a while.
func (p *Pool) down(s *service, now time.Time) bool {
	return !s.failingSince.IsZero() && now.Sub(s.failingSince) >= p.cfg.RetireAfter
}

// held reports whether a runner set must wait after a restart, because one of its
// queues may already have a machine for its job, or because the set may already
// have as many machines as it can.
func (p *Pool) held(s *set) bool {
	for _, service := range s.services {
		switch {
		case !service.listed && service.failingSince.IsZero():
			return true // The first List has not ended.
		case !service.listed && s.max > 0:
			return true
		}
	}
	// The first check of a machine that List found settles whether it runs the job
	// that a queue seems to wait for, or sets retryAt if it could not tell.
	return slices.ContainsFunc(p.machines, func(m *machine) bool {
		return m.set == s && m.phase == unknown && m.canCheck() && m.retryAt.IsZero()
	})
}

// usable returns the targets on which a machine may be created if there is room,
// in the order in which to try them: those that have not failed, those that failed
// a while ago, and those that failed recently. The one that failed longest ago is
// the first of its kind, so that they take turns and each of them is tried.
//
// After a failure, only the best ones are returned for a while, even if they are
// full: the good ones, or else the one that failed longest ago. A machine that
// probably fails counts as one to come. If there always were such a machine, on one
// broken target after another, the job would never get a free place on the target
// that works.
func (p *Pool) usable(s *set, now time.Time) (good, old, recent []*target) {
	failing := false // whether any target failed recently
	for _, t := range s.targets {
		failing = failing || p.recent(t.failedAt, now)
		switch {
		case !t.service.listed, !t.service.failingSince.IsZero(), p.resting(t, now):
		case t.failedAt.IsZero():
			good = append(good, t)
		case p.recent(t.failedAt, now):
			recent = append(recent, t)
		default:
			old = append(old, t)
		}
	}
	byAge := func(a, b *target) int { return a.failedAt.Compare(b.failedAt) }
	slices.SortStableFunc(old, byAge)
	slices.SortStableFunc(recent, byAge)
	switch {
	case !failing:
	case len(good) > 0:
		old, recent = nil, nil
	case len(old) > 0:
		old, recent = old[:1], nil
	}
	return good, old, recent
}

// resting keeps a creation or a build that always fails from being repeated at
// once. A machine that cannot be deleted for long does not hold up a job.
func (p *Pool) resting(t *target, now time.Time) bool {
	return now.Before(t.restUntil) || slices.ContainsFunc(p.machines, func(m *machine) bool {
		return m.target == t && m.failed && m.phase == deleting &&
			now.Sub(m.since) < p.cfg.ReadyTimeout
	})
}

// succeeded forgets why the target of a machine was avoided, once a runner started
// on it. A machine that is only ready does not prove that. The set can also afford
// to try its other targets again. Without a success they keep their order, so that
// all of them get a turn.
//
// A target still rests after a creation that failed. A machine that was created
// before does not prove that another one can be.
func (m *machine) succeeded(now time.Time) {
	for _, t := range m.set.targets {
		if t == m.target || now.Sub(t.failedAt) > forgetAfter {
			t.failedAt = time.Time{}
		}
	}
}
