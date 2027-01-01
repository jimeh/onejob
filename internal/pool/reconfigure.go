package pool

import (
	"fmt"
	"slices"
	"time"
)

// Reconfigure replaces the config while the pool runs or before that. If it returns an
// error, nothing has changed. Otherwise it has called commit, and everything that the
// pool starts from then on follows the new config. Calls in progress go on.
//
// commit is where the providers in cfg change their own settings. It runs while the pool
// does nothing else, so what a jobs provider reports afterwards meets the new config. It
// must return at once and must not call the pool. SetupScript is called after it.
//
// What the config does not have anymore is not forgotten: a compute config until it has
// no machine left, and a runner set for as long as the process runs. The interval
// between two looks at the machines stays that of the first config.
func (p *Pool) Reconfigure(cfg Config, commit func()) error {
	services, sets, err := read(&cfg)
	if err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := p.conflict(services, sets); err != nil {
		return err
	}
	commit()
	p.apply(cfg, services, sets)
	p.look = true
	p.wakeUp()
	return nil
}

// conflict returns an error if machines could be forgotten or mistaken for others with
// these compute configs and runner sets.
func (p *Pool) conflict(services []*service, sets []*set) error {
	for _, n := range services {
		s := p.service(n.tag)
		switch {
		case s == nil:
		case s.name != n.name:
			return fmt.Errorf("pool: compute config %q: use another name, because its machines "+
				"could not be told from those of %q, which was in the config before", n.name, s.name)
		case s.place != n.place:
			return fmt.Errorf("pool: compute config %q: it cannot move from %s to %s, because "+
				"the machines that it may still have would be forgotten; give the new one another name",
				n.name, s.place, n.place)
		}
	}
	for _, n := range sets {
		s := p.findSet(func(s *set) bool { return s.tag == n.tag })
		if s != nil && (s.provider != n.provider || s.name != n.name) {
			return fmt.Errorf("pool: runner set %q of %q: use another name, because its machines "+
				"could not be told from those of %q of %q, which was in the config before",
				n.name, n.provider, s.name, s.provider)
		}
	}
	return nil
}

// service returns the compute config with a tag, or nil.
func (p *Pool) service(tag string) *service {
	if i := slices.IndexFunc(p.services, func(s *service) bool { return s.tag == tag }); i >= 0 {
		return p.services[i]
	}
	return nil
}

// apply replaces the config by what read returned for it. What the pool has already
// stays the same object, and keeps what the pool knows about it.
func (p *Pool) apply(cfg Config, services []*service, sets []*set) {
	now := time.Now()
	p.cfg = cfg

	known := map[*service]*service{} // what the pool has or gets, by what read returned
	for i, n := range services {
		n.since = now
		if n.needed() {
			n.neededSince = now
		}
		if s := p.service(n.tag); s != nil {
			p.updateService(s, n)
			services[i] = s
		}
		known[n] = services[i]
	}
	for _, s := range p.services {
		if slices.Contains(services, s) {
			continue
		}
		services = append(services, s)
		if !s.removed {
			s.removed, s.used, s.since, s.neededSince = true, false, now, time.Time{}
			s.drained = s.drained && p.count(at(s)) == 0
			if s.drained {
				continue // The log said that it can be removed.
			}
			p.log.Warn("a compute config was removed: its machines are deleted once they are done, "+
				"but after a restart onejob only finds them if the config is back",
				"compute", s.name, "machines", p.count(at(s)))
		}
	}
	p.services = services

	for _, s := range p.sets {
		for _, service := range s.services {
			if !service.answered() && !slices.Contains(s.former, service) {
				s.former = append(s.former, service)
			}
		}
	}
	for i, n := range sets {
		n.setupScript = n.jobs.SetupScript(n.name)
		for _, t := range n.targets {
			t.service = known[t.service]
		}
		for i, s := range n.services {
			n.services[i] = known[s]
		}
		if s := p.findSet(func(s *set) bool { return s.tag == n.tag }); s != nil {
			s.update(n)
			sets[i] = s
		}
	}
	gone := slices.DeleteFunc(slices.Concat(p.removed, p.sets), func(s *set) bool {
		return slices.Contains(sets, s)
	})
	for _, s := range gone {
		s.removed = true
		s.targets, s.services, s.min, s.max = nil, nil, 0, 0
	}
	p.sets, p.removed = sets, gone

	for _, m := range p.machines {
		if m.set == nil {
			m.assignTo(p.setOf(m.Name))
		}
	}
}

// updateService takes over the settings of another service with the same name.
func (p *Pool) updateService(s, n *service) {
	if s.provider != n.provider {
		// The change may be the fix for what failed.
		for _, set := range p.sets {
			for _, t := range set.targets {
				if t.service == s {
					t.failedAt, t.failures, t.restUntil = time.Time{}, 0, time.Time{}
					t.failure, t.failureAt = "", time.Time{}
					set.failedAt = time.Time{}
				}
			}
		}
	}
	if s.needed() || n.needed() || s.removed {
		s.since, s.drained = n.since, false
	}
	if !s.needed() || !n.needed() {
		s.neededSince = n.neededSince
	}
	s.provider, s.max, s.createTimeout = n.provider, n.max, n.createTimeout
	s.used, s.removed = n.used, false
}

// update takes over the settings of another set with the same name. Targets that did not
// change stay the same objects, so that their machines can be used. Those on a service
// that is paused do not, so that no machine from before is used if that ends soon.
func (s *set) update(n *set) {
	if s.setupScript == n.setupScript {
		for i, t := range n.targets {
			same := slices.IndexFunc(s.targets, func(old *target) bool {
				return old.service == t.service && old.variant == t.variant &&
					old.description == t.description && !t.service.paused()
			})
			if same >= 0 {
				n.targets[i] = s.targets[same]
			}
		}
	} else {
		s.failedAt = time.Time{} // The new targets did not fail either.
	}
	s.jobs, s.min, s.max = n.jobs, n.min, n.max
	s.targets, s.services, s.setupScript = n.targets, n.services, n.setupScript
	s.removed = false
	s.warned = s.warned && s.paused()
	if slices.ContainsFunc(s.services, (*service).paused) {
		s.failedAt = time.Time{} // It may be from a target that was replaced.
	}
}

// warnRemoved names the compute configs that the next process does not know although
// they may still have machines.
func (p *Pool) warnRemoved() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, s := range p.services {
		if s.removed {
			p.log.Warn("a compute config that was removed may still have machines, and the next "+
				"start only finds them if the config is back: put it back until the log says that it "+
				"can be removed, or delete the machines at the compute service",
				"compute", s.name, "machines", p.count(at(s)))
		}
	}
}
