package pool

import (
	"context"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jimeh/onejob/internal/compute"
)

// bubble runs each part of a test in a bubble of its own.
func bubble(t *testing.T, name string, test func(t *testing.T)) {
	t.Helper()
	t.Run(name, func(t *testing.T) { synctest.Test(t, test) })
}

// pair returns a configuration with two compute configs and a runner set on each.
func pair() Config {
	return Config{
		Compute: limits(2, 2),
		Jobs: ci(map[string]RunnerSet{
			"set": {Targets: on("one")}, "other": {Targets: on("two")},
		}),
	}
}

// without removes the second compute config of pair and its runner set.
func without(cfg *Config) {
	delete(cfg.Compute, "two")
	delete(cfg.Jobs["ci"].RunnerSets, "other")
}

// setDescription changes what the config says about a variant of a compute config.
func setDescription(service, variant, text string) func(*Config) {
	return func(cfg *Config) {
		c := cfg.Compute[service]
		c.Variants = map[string]string{variant: text}
		cfg.Compute[service] = c
	}
}

// setMax changes the maximum of a compute config.
func setMax(service string, limit int) func(*Config) {
	return func(cfg *Config) {
		c := cfg.Compute[service]
		c.Max = limit
		cfg.Compute[service] = c
	}
}

// setRunnerSet replaces a runner set of the jobs provider "ci".
func setRunnerSet(name string, s RunnerSet) func(*Config) {
	return func(cfg *Config) { cfg.Jobs["ci"].RunnerSets[name] = s }
}

func TestRemoveComputeConfig(t *testing.T) {
	const gone = "was removed has no machine left"

	bubble(t, "emptied and then forgotten", func(t *testing.T) {
		w := newWorld(t, pair())
		p := w.start("a", 1, "other:b", 1)
		pass(time.Minute)
		w.takeJob("a")
		job := w.takeJob("other:b")
		p.SetDemand("other:c", 1)
		pass(10 * time.Second) // Its machine still boots.

		w.mustReconfigure(p, without)
		p.wantLogged(t, "at once", 1, "level=WARN", "compute=two", "machines=2", "if the config is back")
		p.SetDemand("other:b", 0)
		p.SetDemand("other:c", 0)
		pass(20 * time.Minute)
		w.want("only jobs go on", "a", "other:b")
		w.wantCalls("nothing new", "Create", 3)

		w.finish(job)
		pass(20 * time.Second)
		w.want("its machine is deleted", "a")
		p.wantLogged(t, "after that", 1, gone, "compute=two")
		lists := len(w.servicesOf("List"))
		pass(time.Minute)
		if got := w.servicesOf("List")[lists:]; slices.Contains(got, "two") {
			t.Errorf("lists = %q, want none of a config that was forgotten", got)
		}
		p.stop()
		p.wantLogged(t, "at the end", 0, "may still have machines")
	})

	// A machine can appear late, so an empty list is no proof before ready_timeout. A
	// list that began before that is none either.
	bubble(t, "not forgotten too early", func(t *testing.T) {
		w := newWorld(t, pair())
		p := w.start()
		pass(time.Hour + 5*time.Second)
		w.mustReconfigure(p, without)
		pass(9*time.Minute + 50*time.Second)
		h, release := hold()
		w.setAfter("List", only(atService("two"), h))
		pass(4 * time.Second)
		pass(30 * time.Second)
		release()
		pass(0)
		p.wantLogged(t, "after a list that began too early", 0, gone)
		w.add("late", onService("two", func(v *vm) { v.set = "ci/other" }))
		pass(10 * time.Second)
		w.want("it is deleted")
		w.wantCalls("it is deleted", "Delete", 1)
		pass(10 * time.Second)
		p.wantLogged(t, "after that", 1, gone)
	})

	bubble(t, "a machine that is created", func(t *testing.T) {
		w := newWorld(t, pair())
		h, release := hold()
		w.setBefore("Create", h)
		p := w.start("other:b", 1)
		pass(time.Second)
		w.mustReconfigure(p, without)
		pass(time.Second)
		release()
		pass(30 * time.Second)
		w.want("it is deleted")
		w.wantCalls("nobody uses it", "NewRunner", 0)
		w.wantCalls("it is deleted", "Delete", 1)
	})

	bubble(t, "a machine that appears after its creation failed", func(t *testing.T) {
		w := newWorld(t, pair())
		w.setAfter("Create", func(ctx context.Context, c call) error {
			w.setHidden(c.name, true)
			return errFake
		})
		p := w.start("other:b", 1)
		pass(time.Second)
		w.mustReconfigure(p, without)
		pass(time.Minute)
		w.want("it was not seen yet", "-")
		w.setHidden(w.namesOf("Create")[0], false)
		pass(20 * time.Second)
		w.want("it is deleted")
	})

	bubble(t, "its lists fail", func(t *testing.T) {
		w := newWorld(t, pair())
		w.add("busy", onService("two", withRunner("other:b", true)))
		w.setBefore("List", only(atService("two"), fail))
		p := w.start()
		pass(time.Minute)
		w.mustReconfigure(p, without)
		pass(time.Hour)
		p.wantLogged(t, "nobody knows what is there", 0, gone)
		if got := w.servicesOf("List"); !slices.Contains(got[len(got)-2:], "two") {
			t.Errorf("the last lists = %q, want the removed config too", got[len(got)-2:])
		}
		p.stop()
		p.wantLogged(t, "at the end", 1, "level=WARN", "may still have machines", "compute=two")
	})

	bubble(t, "and back", func(t *testing.T) {
		w := newWorld(t, pair())
		w.add("busy", onService("two", withRunner("other:b", true)))
		p := w.start("other:b", 1)
		pass(time.Minute)
		var before Config
		w.mustReconfigure(p, func(cfg *Config) { before = w.cfg; without(cfg) })
		pass(time.Hour)
		p.wantLogged(t, "the job goes on", 0, gone)
		w.mustReconfigure(p, func(cfg *Config) {
			cfg.Compute, cfg.Jobs = before.Compute, before.Jobs
			setMax("two", 1)(cfg)
		})
		pass(time.Minute)
		w.want("the job is known", "other:b")
		w.wantCreated("no second machine for it")
		p.stop()
		p.wantLogged(t, "at the end", 0, "may still have machines")
	})

	bubble(t, "stopped before it is empty", func(t *testing.T) {
		w := newWorld(t, pair())
		p := w.start()
		pass(time.Minute)
		w.mustReconfigure(p, without)
		pass(time.Minute)
		p.stop()
		p.wantLogged(t, "nobody knows yet", 1, "level=WARN", "may still have machines", "compute=two", "machines=0")
	})
}

func TestAddComputeConfig(t *testing.T) {
	bubble(t, "with a new runner set", func(t *testing.T) {
		w := newWorld(t, single(0, 1))
		p := w.start("a", 1)
		pass(time.Minute)
		w.takeJob("a")
		// The pool must not drop it, because GitHub may not repeat it for long.
		w.commit = func() { go p.SetDemand("other:b", 1) }
		w.mustReconfigure(p, func(cfg *Config) { cfg.Compute, cfg.Jobs = pair().Compute, pair().Jobs })
		pass(0)
		w.wantCreated("without a delay", "one", "two")
		p.wantLogged(t, "the demand counts", 0, "level=ERROR")
		pass(time.Minute)
		w.want("the other job goes on", "a", "other:b")
	})

	// Its machines could already be there.
	bubble(t, "as a target of a set with a maximum", func(t *testing.T) {
		w := newWorld(t, fallback(1, 1, 1))
		delete(w.cfg.Compute, "two")
		w.cfg.Jobs["ci"].RunnerSets["set"] = RunnerSet{Max: 1, Targets: on("one")}
		w.add("busy", onService("two", withRunner("a", true)))
		w.setBefore("Create", fail)
		p := w.start()
		pass(time.Minute)
		w.setBefore("List", only(atService("two"), fail))
		w.mustReconfigure(p, func(cfg *Config) {
			cfg.Compute["two"] = Compute{Max: 1}
			setRunnerSet("set", RunnerSet{Max: 1, Targets: on("one", "two")})(cfg)
		})
		p.SetDemand("a", 1)
		pass(5 * time.Minute)
		w.wantCreated("before the first list")
		w.setBefore("List", nil)
		pass(time.Minute)
		w.wantCreated("the job has a machine")
		w.wantCalls("its runner has a job", "RemoveRunner", 1)
	})
}

// The compute config that the runner set does not use anymore may have a machine for its
// job, or as many as the set can have.
func TestTargetGoneBeforeFirstList(t *testing.T) {
	only1 := func(limit int) func(*Config) {
		return setRunnerSet("set", RunnerSet{Max: limit, Targets: on("one")})
	}
	for name, changes := range map[string]func(limit int) []func(*Config){
		"target": func(limit int) []func(*Config) { return []func(*Config){only1(limit)} },
		"compute config": func(limit int) []func(*Config) {
			return []func(*Config){func(cfg *Config) {
				delete(cfg.Compute, "two")
				only1(limit)(cfg)
			}}
		},
		"runner set, and back": func(limit int) []func(*Config) {
			return []func(*Config){
				func(cfg *Config) { delete(cfg.Jobs["ci"].RunnerSets, "set") }, only1(limit),
			}
		},
	} {
		for what, limit := range map[string]int{"a maximum": 1, "no maximum": 0} {
			bubble(t, name+", "+what+", the list is slow", func(t *testing.T) {
				w := newWorld(t, fallback(1, 1, limit))
				w.add("busy", onService("two", withRunner("a", true)))
				h, release := hold()
				w.setAfter("List", only(atService("two"), h))
				p := w.start("a", 1)
				if limit > 0 {
					p.SetDemand("b", 1)
				}
				pass(time.Second)
				for _, change := range changes(limit) {
					w.mustReconfigure(p, change)
				}
				pass(45 * time.Second)
				w.wantCreated("before the list has ended")
				release()
				pass(5 * time.Minute)
				w.want("the job goes on", "a")
				w.wantCreated("the machine was found")
			})

			// The service may never work again, so the set must not wait for that.
			for when, list := range map[string]hook{"before": fail, "after": hang} {
				bubble(t, name+", "+what+", the list fails "+when+" the change", func(t *testing.T) {
					w := newWorld(t, fallback(1, 1, limit))
					w.setBefore("List", only(atService("two"), list))
					p := w.start("a", 1)
					pass(40 * time.Second)
					if limit > 0 {
						w.wantCreated("before the change")
					}
					for _, change := range changes(limit) {
						w.mustReconfigure(p, change)
					}
					pass(time.Minute)
					w.want("the job has a machine", "a")
					w.wantCreated("the job has a machine", "one")
				})
			}
		}
	}
}

func TestRemoveRunnerSet(t *testing.T) {
	remove := func(cfg *Config) { delete(cfg.Jobs["ci"].RunnerSets, "other") }
	config := func() Config { return shared(5, RunnerSet{}, RunnerSet{Min: 1, Max: 3}) }

	bubble(t, "its machines", func(t *testing.T) {
		w := newWorld(t, config())
		p := w.start("other:busy", 1, "other:waits", 1)
		pass(time.Minute)
		w.takeJob("other:busy")
		w.want("before", "-", "other:busy", "other:waits")

		w.mustReconfigure(p, remove)
		pass(0)
		w.want("the unused one goes at once", "other:busy", "other:waits")
		if got := p.Capacity("other:busy"); got != 0 {
			t.Errorf("capacity = %d, want 0", got)
		}
		pass(59 * time.Second)
		w.wantCalls("the demand may be too low for a moment", "RemoveRunner", 0)
		pass(time.Second)
		w.want("GitHub knows which one has a job", "other:busy")
		p.SetDemand("other:busy", 1)
		p.SetDemand("other:waits", 1)
		pass(10 * time.Minute)
		w.want("nothing new", "other:busy")
		p.wantLogged(t, "its worker may still report", 0, "unknown runner set")
	})

	bubble(t, "and back with a job", func(t *testing.T) {
		w := newWorld(t, config())
		p := w.start("other:busy", 1)
		pass(time.Minute)
		w.takeJob("other:busy")
		w.mustReconfigure(p, remove)
		p.SetDemand("other:busy", 0)
		pass(5 * time.Minute)
		w.mustReconfigure(p, setRunnerSet("other", RunnerSet{Max: 1, Targets: on("one")}))
		p.SetDemand("other:busy", 1)
		p.SetDemand("other:b", 1)
		pass(5 * time.Minute)
		w.want("the job counts towards the maximum", "other:busy")
	})

	// GitHub does not repeat the demand if the session stays open.
	bubble(t, "and back before its worker stopped", func(t *testing.T) {
		w := newWorld(t, config())
		p := w.start("other:a", 1)
		pass(10 * time.Second)
		w.mustReconfigure(p, remove)
		pass(10 * time.Second)
		w.want("nobody needs them")
		p.SetDemand("other:a", 2)
		w.mustReconfigure(p, setRunnerSet("other", RunnerSet{Targets: on("one")}))
		pass(time.Minute)
		w.want("the last demand counts", "other:a", "other:a")
	})

	bubble(t, "with its jobs provider", func(t *testing.T) {
		cfg := single(0, 2)
		cfg.Jobs["gitlab"] = Jobs{RunnerSets: map[string]RunnerSet{"set": {Targets: on("one")}}}
		w := newWorld(t, cfg)
		p := w.start("gitlab/a", 1)
		pass(time.Minute)
		w.mustReconfigure(p, func(cfg *Config) { delete(cfg.Jobs, "gitlab") })
		pass(2 * time.Minute)
		w.want("its runner was removed")
		w.wantCalls("it is still asked", "RemoveRunner", 1)
	})
}

// This process never knew the runner set, and nobody could be asked about its runners.
func TestUnknownRunnerSetIsBack(t *testing.T) {
	for _, slow := range []bool{false, true} {
		name := "known for a while"
		if slow {
			name = "during the first check"
		}
		bubble(t, name, func(t *testing.T) {
			w := newWorld(t, single(0, 5))
			w.add("busy", withRunner("other:a", true))
			w.add("waits", withRunner("other:b", false))
			h, release := hold()
			w.setBefore("RemoveRunner", h)
			if slow {
				w.setAfter("Check", h)
			}
			p := w.start()
			pass(10 * time.Second)
			w.mustReconfigure(p, setRunnerSet("other", RunnerSet{Max: 2, Targets: on("one")}))
			p.SetDemand("other:a", 2)
			pass(0)
			w.wantCreated("both count towards the maximum")
			release()
			pass(5 * time.Second)
			w.wantCalls("both are asked", "RemoveRunner", 2)
			pass(time.Minute)
			w.want("the one without a job is replaced", "other:a", "other:a")
			p.wantLogged(t, "the log names the set", 1, "runner was removed", "runner_set=other")
		})
	}
}

func TestChangedMachines(t *testing.T) {
	// The targets of these sets differ in the variant.
	config := Config{
		Compute: map[string]Compute{"one": {Max: 8, Variants: map[string]string{"small": "1", "large": "1"}}},
		Jobs: ci(map[string]RunnerSet{
			"set":   {Min: 1, Targets: on("one/small")},
			"large": {Min: 1, Targets: on("one/large")},
		}),
	}
	for name, change := range map[string]func(w *world, p testPool){
		"description": func(w *world, p testPool) {
			w.mustReconfigure(p, func(cfg *Config) {
				c := cfg.Compute["one"]
				c.Variants = map[string]string{"small": "2", "large": "1"}
				cfg.Compute["one"] = c
			})
		},
		"setup script": func(w *world, p testPool) {
			// The jobs provider changes its settings at that moment.
			w.commit = func() { w.setups["ci/set"] = "2" }
			w.mustReconfigure(p, func(*Config) {})
		},
		"variant": func(w *world, p testPool) {
			w.mustReconfigure(p, setRunnerSet("set", RunnerSet{Min: 1, Targets: on("one/large")}))
		},
	} {
		bubble(t, name, func(t *testing.T) {
			w := newWorld(t, config)
			p := w.start("busy", 1, "large:busy", 1)
			pass(time.Minute)
			w.takeJob("busy")
			w.takeJob("large:busy")
			p.SetDemand("b", 1)
			pass(10 * time.Second)
			w.want("one of each is ready or boots", "-", "-", "b", "busy", "large:busy")

			change(w, p)
			pass(time.Second)
			w.want("there is another one in its place", "-", "-", "b", "busy", "large:busy")
			if got := w.countIn("ci/set", "Delete"); got != 1 {
				t.Errorf("%d machines were deleted, want the one that boots", got)
			}
			pass(time.Minute)
			w.wantAtMost("its machines did not change", "ci/large", "Create", 2)
			w.wantAtMost("its machines did not change", "ci/large", "Delete", 0)
			w.wantCalls("the jobs go on", "RemoveRunner", 0)
			p.SetDemand("c", 1)
			pass(0)
			w.wantCalls("the new one is used at once", "Start", 4)
		})
	}

	bubble(t, "idle", func(t *testing.T) {
		w := newWorld(t, single(2, 2))
		p := w.start()
		pass(time.Minute)
		w.mustReconfigure(p, setDescription("one", "small", "2"))
		p.SetDemand("a", 1)
		pass(0)
		w.wantCalls("no queue gets one", "NewRunner", 0)
		w.wantCalls("both are deleted", "Delete", 2)
		w.wantCalls("and replaced", "Create", 4)
	})

	// Otherwise a provider with a new token would cost every idle machine.
	bubble(t, "only another provider", func(t *testing.T) {
		w := newWorld(t, single(1, 2))
		p := w.start()
		pass(time.Minute)
		w.versions["one"] = 2
		w.mustReconfigure(p, func(*Config) {})
		pass(0)
		if got := w.lastCall("List"); got.version != 2 {
			t.Errorf("the last list is from version %d, want 2", got.version)
		}
		p.SetDemand("a", 1)
		pass(0)
		w.want("the idle machine is used", "a", "-")
		w.wantCalls("nothing is replaced", "Delete", 0)
	})
}

// The note is from a setup script that the runner set may not have anymore.
func TestChangeDuringCheck(t *testing.T) {
	version := func(version string) func(*world, testPool) {
		return func(w *world, p testPool) {
			w.setup("ci/other", version)
			w.mustReconfigure(p, func(*Config) {})
		}
	}
	for name, tt := range map[string]struct {
		changes []func(*world, testPool)
		want    []string
	}{
		"setup script": {changes: []func(*world, testPool){version("2")}},
		"and back":     {changes: []func(*world, testPool){version("2"), version("")}},
		"runner set removed": {changes: []func(*world, testPool){func(w *world, p testPool) {
			w.mustReconfigure(p, func(cfg *Config) { delete(cfg.Jobs["ci"].RunnerSets, "other") })
		}}},
		"something else": {changes: []func(*world, testPool){func(w *world, p testPool) {
			w.mustReconfigure(p, setMax("one", 1))
		}}, want: []string{"ci/other first"}},
	} {
		bubble(t, name, func(t *testing.T) {
			w := newWorld(t, pair())
			w.setNote("first")
			h, release := hold()
			w.setAfter("Check", h)
			p := w.start("other:b", 1)
			pass(45 * time.Second)
			w.wantCalls("before the change", "Check", 1)
			w.wantNotes("before the change")
			for _, change := range tt.changes {
				change(w, p)
			}
			release()
			pass(0)
			w.wantNotes("after the check", tt.want...)
		})
	}
}

// The runner was prepared for a machine that the config does not want anymore.
func TestChangeDuringNewRunner(t *testing.T) {
	for name, tt := range map[string]struct {
		changes []string // versions of the setup script
		result  hook
	}{
		"changed":              {changes: []string{"2"}},
		"changed, and fails":   {changes: []string{"2"}, result: fail},
		"changed and reverted": {changes: []string{"2", ""}},
	} {
		bubble(t, name, func(t *testing.T) {
			w := newWorld(t, single(0, 1))
			h, release := hold()
			w.setBefore("NewRunner", h)
			p := w.start("a", 1)
			pass(time.Minute)
			w.wantCalls("before the change", "NewRunner", 1)
			for _, version := range tt.changes {
				w.setup("ci/set", version)
				w.mustReconfigure(p, func(*Config) {})
			}
			pass(time.Second)
			w.wantCalls("the call goes on", "Delete", 0)
			w.setAfter("NewRunner", tt.result)
			release()
			pass(0)
			w.wantCalls("no runner starts", "Start", 0)
			w.wantCalls("the machine is deleted", "Delete", 1)
			w.setAfter("NewRunner", nil)
			pass(time.Minute)
			w.want("the job gets another one", "a")
			w.wantCalls("the job gets another one", "Create", 2)
		})
	}
}

// A runner set gets a maximum while one of its services was never listed, so that it may
// have reached it already.
func TestMaximumDuringNewRunner(t *testing.T) {
	for name, tt := range map[string]struct {
		limit, starts int
		want          []string // once the service can be listed
	}{
		"a maximum":  {1, 0, []string{"a"}},
		"no maximum": {0, 1, []string{"a", "b"}},
	} {
		bubble(t, name, func(t *testing.T) {
			w := newWorld(t, fallback(1, 1, 0))
			w.add("busy", onService("two", withRunner("a", true)))
			w.setBefore("List", only(atService("two"), fail))
			h, release := hold()
			w.setBefore("NewRunner", h)
			p := w.start("b", 1)
			pass(45 * time.Second)
			w.wantCalls("before the change", "NewRunner", 1)
			w.mustReconfigure(p, setRunnerSet("set", RunnerSet{Max: tt.limit, Targets: on("one", "two")}))
			release()
			pass(0)
			w.wantCalls("after the change", "Start", tt.starts)
			w.wantCalls("a machine without a runner is deleted", "Delete", 1-tt.starts)
			w.setBefore("List", nil)
			pass(time.Minute)
			w.want("after the first list", tt.want...)
		})
	}
}

func TestChangeDuringStart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, pair())
		h, release := hold()
		w.setBefore("Start", h)
		p := w.start("other:b", 1)
		pass(time.Minute)
		w.mustReconfigure(p, without)
		release()
		pass(0)
		w.takeJob("other:b")
		pass(10 * time.Minute)
		w.want("the job goes on", "other:b")
	})
}

func TestChangeDuringCreate(t *testing.T) {
	for name, tt := range map[string]struct{ before, after hook }{
		"succeeds":   {},
		"fails":      {after: fail},
		"is refused": {before: refuse},
	} {
		bubble(t, name, func(t *testing.T) {
			w := newWorld(t, fallback(2, 2, 2))
			h, release := hold()
			w.setBefore("Create", func(ctx context.Context, c call) error {
				_ = h(ctx, c)
				if tt.before != nil {
					return tt.before(ctx, c)
				}
				return nil
			})
			p := w.start("a", 1)
			pass(time.Second)
			w.setBefore("Create", nil)
			w.setup("ci/set", "2")
			w.mustReconfigure(p, func(*Config) {})
			pass(0)
			w.wantCreated("the old one does not count as one to come", "one", "one")
			w.setAfter("Create", tt.after)
			p.SetDemand("b", 1)
			pass(time.Second)
			w.wantCreated("but it holds a place", "one", "one")
			release()
			pass(0)
			w.setAfter("Create", nil)
			pass(time.Minute)
			w.want("both jobs have a machine", "a", "b")
			// A failure of the old machine says nothing about the new target.
			w.wantCreated("the first target is still preferred", "one", "one", "one")
		})
	}
}

// The first queue would lose its place in the line for a target that it does not need.
func TestOldTargetFailsAfterChange(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, pair())
		w.cfg.Compute["two"] = Compute{Max: 1}
		h, release := hold()
		w.setBefore("Create", func(ctx context.Context, c call) error {
			_ = h(ctx, c)
			return refuse(ctx, c)
		})
		w.setBefore("List", only(atService("two"), fail))
		p := w.start("a", 1, "other:b", 1)
		pass(time.Second)
		w.mustReconfigure(p, setRunnerSet("set", RunnerSet{Targets: on("two")}))
		release()
		pass(0)
		w.setBefore("Create", nil)
		w.setBefore("List", nil)
		pass(time.Minute)
		w.want("it was the first one", "a")
	})
}

func TestChangeMayFixFailures(t *testing.T) {
	change := map[string]func(w *world, p testPool){
		"provider":     func(w *world, _ testPool) { w.versions["one"]++ },
		"setup script": func(w *world, _ testPool) { w.setup("ci/set", "2") },
	}
	for name, change := range change {
		bubble(t, "after the failure: "+name, func(t *testing.T) {
			w := newWorld(t, fallback(1, 1, 0))
			w.setBefore("Create", only(atService("one"), refuse))
			p := w.start("a", 1)
			pass(time.Minute)
			w.wantCreated("before", "one", "two")
			w.setBefore("Create", nil)
			p.SetDemand("b", 1)
			pass(time.Second)
			w.wantCreated("the target rests", "one", "two")
			change(w, p)
			w.mustReconfigure(p, func(*Config) {})
			pass(0)
			w.wantCreated("after", "one", "two", "one")
		})
	}

	bubble(t, "during the creation", func(t *testing.T) {
		w := newWorld(t, fallback(1, 1, 0))
		h, release := hold()
		w.setBefore("Create", func(ctx context.Context, c call) error {
			if c.version == 0 {
				_ = h(ctx, c)
				return refuse(ctx, c)
			}
			return nil
		})
		p := w.start("a", 1)
		pass(time.Second)
		w.versions["one"]++
		w.mustReconfigure(p, func(*Config) {})
		release()
		pass(0)
		w.wantCreated("the same target is used again at once", "one", "one")
	})

	// Its deletion must not hold up the target either.
	bubble(t, "a machine that failed is still being deleted", func(t *testing.T) {
		w := newWorld(t, single(0, 2))
		w.setBefore("Delete", hang)
		w.setAfter("Create", fail)
		p := w.start("a", 1)
		pass(15 * time.Second)
		w.wantCalls("it was found", "Delete", 1)
		w.setAfter("Create", nil)
		w.versions["one"]++
		w.mustReconfigure(p, func(*Config) {})
		pass(0)
		w.wantCreated("the new provider", "one", "one")
	})
}

func TestChangeLimits(t *testing.T) {
	bubble(t, "maximum of a compute config", func(t *testing.T) {
		w := newWorld(t, single(2, 4))
		p := w.start("a", 1, "b", 1)
		pass(time.Minute)
		w.want("before", "-", "-", "a", "b")
		w.takeJob("a")
		w.takeJob("b")
		p.SetDemand("c", 1)
		w.mustReconfigure(p, func(cfg *Config) {
			setMax("one", 1)(cfg)
			setRunnerSet("set", RunnerSet{Min: 1, Targets: on("one")})(cfg)
		})
		pass(10 * time.Minute)
		w.want("jobs go on, and nothing else does", "a", "b", "c")
		w.wantCalls("c had its machine before", "Create", 4)
	})

	bubble(t, "maximum of a runner set", func(t *testing.T) {
		w := newWorld(t, single(0, 4))
		p := w.start("a", 1, "b", 1)
		pass(time.Minute)
		job := w.takeJob("a")
		w.takeJob("b")
		w.mustReconfigure(p, setRunnerSet("set", RunnerSet{Max: 1, Targets: on("one")}))
		p.SetDemand("c", 1)
		pass(time.Minute)
		w.want("there is no room", "a", "b")
		p.SetDemand("a", 0)
		w.finish(job)
		pass(time.Minute)
		w.want("one is still too many", "b")
		w.mustReconfigure(p, setRunnerSet("set", RunnerSet{Targets: on("one")}))
		pass(0)
		w.wantCalls("at once", "Create", 3)
	})

	bubble(t, "minimum", func(t *testing.T) {
		w := newWorld(t, single(1, 4))
		p := w.start()
		pass(time.Minute)
		w.mustReconfigure(p, setRunnerSet("set", RunnerSet{Min: 3, Targets: on("one")}))
		pass(0)
		w.want("a higher one", "-", "-", "-")
		w.mustReconfigure(p, setRunnerSet("set", RunnerSet{Targets: on("one")}))
		pass(0)
		w.want("a lower one")
	})

	bubble(t, "maximum lifetime", func(t *testing.T) {
		w := newWorld(t, single(0, 1))
		w.add("busy", withRunner("a", true))
		p := w.start("a", 1)
		pass(time.Minute)
		w.mustReconfigure(p, func(cfg *Config) { cfg.MaxIdle, cfg.MaxLifetime = time.Minute, time.Hour })
		pass(0)
		w.wantCalls("it is a hard limit", "Delete", 1)
	})
}

func TestReconfigureBeforeRun(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, single(0, 1))
		p, err := New(w.providers(w.cfg))
		if err != nil {
			t.Fatal(err)
		}
		w.cfg = p.cfg
		w.mustReconfigure(testPool{Pool: p}, func(cfg *Config) {
			cfg.Compute["two"] = Compute{Max: 1}
			setRunnerSet("set", RunnerSet{Min: 1, Targets: on("two")})(cfg)
		})
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			defer close(done)
			p.Run(ctx)
		}()
		pass(time.Minute)
		w.wantCreated("the new config counts", "two")
		cancel()
		<-done
	})
}

func TestReconfigureRefuses(t *testing.T) {
	// These pairs have the same tags.
	const (
		name, sameTag       = "london-1010691", "london-2135802"
		set, sameSetTag     = "set-820795", "set-1707578"
		fromTo              = `from organization "a" to organization "b"`
		machinesCouldNotBeX = "could not be told from those of"
	)
	if compute.ConfigTag(name) != compute.ConfigTag(sameTag) || setTag("ci/"+set) != setTag("ci/"+sameSetTag) {
		t.Fatal("the tags differ")
	}
	place := func(cfg *Config, text string) { cfg.Compute[name] = Compute{Max: 1, Place: text} }
	for what, tt := range map[string]struct {
		change func(cfg *Config)
		want   string
	}{
		"another place": {func(cfg *Config) { place(cfg, `organization "b"`) }, fromTo},
		"another place of a config that is emptied": {func(cfg *Config) {
			place(cfg, `organization "b"`)
			delete(cfg.Compute, "two")
			setRunnerSet(set, RunnerSet{Targets: on(name)})(cfg)
		}, fromTo},
		"the tag of a compute config": {func(cfg *Config) {
			delete(cfg.Compute, name)
			cfg.Compute[sameTag] = Compute{Max: 1}
		}, machinesCouldNotBeX},
		"the tag of a runner set": {func(cfg *Config) {
			delete(cfg.Jobs["ci"].RunnerSets, set)
			setRunnerSet(sameSetTag, RunnerSet{Targets: on("two")})(cfg)
		}, machinesCouldNotBeX},
		"a config that is not valid": {func(cfg *Config) {
			setRunnerSet("new", RunnerSet{Targets: on("nowhere")})(cfg)
		}, "no compute config"},
	} {
		bubble(t, what, func(t *testing.T) {
			w := newWorld(t, Config{
				Compute: map[string]Compute{"two": {Max: 2}},
				Jobs:    ci(map[string]RunnerSet{set: {Min: 1, Targets: on("two")}}),
			})
			place(&w.cfg, `organization "a"`)
			p := w.start()
			pass(time.Minute)
			if strings.Contains(what, "emptied") {
				w.mustReconfigure(p, func(cfg *Config) { delete(cfg.Compute, name) })
			}
			pass(time.Second)
			calls := len(w.calls)
			w.commit = func() { t.Error("the change was made anyway") }
			if err := w.reconfigure(p, tt.change); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("error = %v, want one with %q", err, tt.want)
			}
			synctest.Wait()
			if got := w.calls[calls:]; len(got) > 0 {
				t.Errorf("calls = %v, want none", got)
			}
			p.SetDemand(set+":a", 1)
			pass(time.Minute)
			w.want("everything goes on", "-", set+":a")
		})
	}

	// It may have another place once nothing can be left in the old one.
	bubble(t, "another place after the config was forgotten", func(t *testing.T) {
		w := newWorld(t, pair())
		p := w.start()
		w.mustReconfigure(p, without)
		pass(11 * time.Minute)
		w.mustReconfigure(p, func(cfg *Config) {
			cfg.Compute["two"] = Compute{Max: 1, Place: `organization "b"`}
			setRunnerSet("other", RunnerSet{Min: 1, Targets: on("two")})(cfg)
		})
		pass(time.Minute)
		w.wantAt("it is used", "two", "-")
	})
}
