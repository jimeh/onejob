package pool

import (
	"slices"
	"time"
)

// forgetAfter is how old the failure of a target must be before the success of
// another one makes the pool try it again.
const forgetAfter = 30 * time.Minute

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
// in the order in which to try them. Those that failed are only for when nothing
// else is possible. They take turns, so that each of them is tried.
func (p *Pool) usable(s *set, now time.Time) (good, failed []*target) {
	for _, t := range s.targets {
		switch {
		case !t.service.listed, !t.service.failingSince.IsZero(), p.resting(t, now):
		case t.failedAt.IsZero():
			good = append(good, t)
		default:
			failed = append(failed, t)
		}
	}
	slices.SortStableFunc(failed, func(a, b *target) int {
		return a.failedAt.Compare(b.failedAt)
	})
	return good, failed
}

// resting keeps a creation or a build that always fails from being repeated at
// once. A machine that cannot be deleted for long does not hold up a job.
func (p *Pool) resting(t *target, now time.Time) bool {
	return now.Before(t.restUntil) || slices.ContainsFunc(p.machines, func(m *machine) bool {
		return m.target == t && m.failed && m.phase == deleting &&
			now.Sub(m.since) < p.cfg.ReadyTimeout
	})
}

// succeeded forgets why the target of a machine that is ready was avoided. The
// set can also afford to try its other targets again. Without a success they keep
// their order, so that all of them get a turn.
func (m *machine) succeeded(now time.Time) {
	for _, t := range m.set.targets {
		if t == m.target || now.Sub(t.failedAt) > forgetAfter {
			t.failedAt, t.restUntil = time.Time{}, time.Time{}
		}
	}
}
