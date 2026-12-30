package pool

import (
	"context"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jimeh/onejob/internal/compute"
)

// limits returns two compute configs with these maximums.
func limits(one, two int) map[string]Compute {
	return map[string]Compute{"one": {Max: one}, "two": {Max: two}}
}

// fallback returns a configuration with one runner set that prefers the first of
// two compute configs.
func fallback(one, two, limit int) Config {
	return Config{
		Compute: limits(one, two),
		Jobs:    ci(map[string]RunnerSet{"set": {Max: limit, Targets: on("one", "two")}}),
	}
}

// shared returns a configuration with two runner sets on one compute config.
func shared(limit int, set, other RunnerSet) Config {
	set.Targets, other.Targets = on("one"), on("one")
	return Config{
		Compute: map[string]Compute{"one": {Max: limit}},
		Jobs:    ci(map[string]RunnerSet{"set": set, "other": other}),
	}
}

// One service that does not work must not hold up what can use another one.
func TestServiceFailsAtStart(t *testing.T) {
	t.Run("no limit of the set", func(t *testing.T) {
		for name, tt := range map[string]struct {
			list hook
			wait time.Duration // before the first List ends
		}{
			"fails": {fail, 0},
			"hangs": {hang, time.Minute},
		} {
			t.Run(name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					w := newWorld(t, fallback(1, 1, 0))
					w.cfg.Jobs["ci"].RunnerSets["other"] = RunnerSet{Targets: on("two")}
					w.cfg.Compute["two"] = Compute{Max: 2}
					w.setBefore("List", only(atService("one"), tt.list))
					p := w.start("a", 1, "other:b", 1)
					if tt.wait > 0 {
						pass(tt.wait - time.Second)
						w.wantAt("the other set does not wait", "two", "other:b")
						pass(time.Second)
					} else {
						pass(0)
					}
					w.wantCreated("after the first List", "two", "two")
					pass(5 * time.Minute)
					w.want("both have a machine", "a", "other:b")
					if got := p.Capacity("a"); got != 1 {
						t.Errorf("capacity = %d, want 1 because one service is unknown", got)
					}
				})
			})
		}
	})

	t.Run("limit of the set", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, fallback(1, 1, 1))
			w.add("busy", withRunner("a", true))
			w.setBefore("List", only(atService("one"), fail))
			w.start("a", 1, "b", 1)
			pass(5 * time.Minute)
			w.wantCreated("its machines may exceed the limit")
			w.setBefore("List", nil)
			pass(time.Minute)
			w.wantCreated("the set is full")
			w.finish(w.named("busy"))
			pass(time.Minute)
			w.wantCalls("after the job", "Start", 1)
		})
	})

	t.Run("a job of the set is found later", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, fallback(1, 1, 0))
			w.add("busy", withRunner("a", true))
			w.setBefore("List", only(atService("one"), fail))
			w.start("a", 1)
			pass(5 * time.Minute)
			w.want("one too many", "a", "a")
			w.setBefore("List", nil)
			pass(30 * time.Second)
			w.want("the demand may still change", "a", "a")
			pass(time.Minute)
			w.wantAt("the spare one is retired", "two")
			w.wantAt("the job goes on", "one", "a")
		})
	})

	t.Run("a machine of another set does not answer", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, shared(3, RunnerSet{}, RunnerSet{}))
			w.add("unreachable", withRunner("a", true))
			w.setBefore("Check", func(ctx context.Context, c call) error {
				if c.name == "unreachable" {
					return hang(ctx, c)
				}
				return nil
			})
			w.start("a", 1, "other:b", 1)
			pass(50 * time.Second)
			w.want("only its own set waits", "a", "other:b")
			pass(time.Minute)
			w.want("until the call times out", "a", "a", "other:b")
		})
	})
}

func TestFallback(t *testing.T) {
	t.Run("full", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, fallback(2, 2, 0))
			w.start("a", 3)
			pass(time.Minute)
			w.wantAt("the preferred one first", "one", "a", "a")
			w.wantAt("the rest", "two", "a")
		})
	})

	t.Run("refused", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, fallback(1, 1, 1))
			w.setBefore("Create", only(atService("one"), refuse))
			w.start("a", 1)
			pass(0)
			w.wantCreated("at once", "one", "two")
			pass(time.Minute)
			w.want("the next one has it", "a")
		})
	})

	for name, tt := range map[string]struct {
		list hook
		wait time.Duration // before the List ends
	}{
		"fails": {fail, 10 * time.Second},
		"hangs": {hang, 70 * time.Second},
	} {
		t.Run("List "+name+" later", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := newWorld(t, fallback(2, 2, 0))
				p := w.start("a", 1)
				pass(time.Minute)
				w.setBefore("List", only(atService("one"), tt.list))
				pass(tt.wait)
				p.SetDemand("a", 2)
				pass(0)
				w.wantCreated("nothing new on it", "one", "two")
			})
		})
	}

	// It is not known whether the machine exists, and the service cannot tell.
	t.Run("unclear failure", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, fallback(2, 2, 0))
			w.setAfter("Create", only(atService("one"), fail)) // It makes the machine.
			w.start("a", 1)
			pass(5 * time.Second)
			w.setBefore("List", only(atService("one"), fail))
			pass(110 * time.Second)
			w.wantCreated("within the grace", "one")
			pass(10 * time.Second)
			w.wantCreated("after the grace", "one", "two")
			pass(time.Minute)
			w.wantAt("the job has a machine", "two", "a")
			late := w.namesOf("Create")[0]
			w.setBefore("List", nil)
			pass(time.Minute)
			w.want("the late machine is deleted", "a")
			for _, op := range []string{"Check", "NewRunner"} {
				if slices.Contains(w.namesOf(op), late) {
					t.Errorf("%s for the late machine", op)
				}
			}
		})
	})

	stop := func(w *world) hook {
		return func(_ context.Context, c call) error {
			w.mu.Lock()
			v := w.named(c.name)
			w.mu.Unlock()
			w.finish(v)
			return nil
		}
	}
	for name, tt := range map[string]struct {
		set   func(w *world, h func(hook) hook)
		after time.Duration
	}{
		"build fails": {after: 20 * time.Second, set: func(w *world, h func(hook) hook) {
			w.setAfter("Create", h(stop(w)))
		}},
		"never ready": {after: 11 * time.Minute, set: func(w *world, h func(hook) hook) {
			w.setBefore("Check", h(fail))
		}},
		"start fails": {after: time.Minute, set: func(w *world, h func(hook) hook) {
			w.setBefore("Start", h(fail))
		}},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := newWorld(t, fallback(5, 5, 0))
				tt.set(w, func(h hook) hook { return only(atService("one"), h) })
				w.start("a", 1)
				pass(tt.after)
				w.wantCreated("after the failure", "one", "two")
				pass(time.Minute)
				w.want("the next one has it", "a")
			})
		})
	}

	t.Run("every target gets a turn", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			cfg := single(0, 1)
			cfg.Jobs["ci"].RunnerSets["set"] = RunnerSet{Targets: on("one/a", "one/b", "one/c", "one/d", "one/e")}
			w := newWorld(t, cfg)
			w.setBefore("Check", fail)
			w.start("a", 1)
			pass(65 * time.Minute)
			var got []string
			for _, c := range w.calls {
				if c.op == "Create" {
					got = append(got, c.variant)
				}
			}
			if want := []string{"a", "b", "c", "d", "e", "a", "b"}; !slices.Equal(got, want) {
				t.Errorf("created %q, want %q", got, want)
			}
		})
	})

	t.Run("a failure is forgotten", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, fallback(1, 1, 0))
			w.setBefore("Create", only(atService("one"), refuse))
			p := w.start()
			run := func(after time.Duration) {
				t.Helper()
				pass(after)
				p.SetDemand("a", 1)
				pass(time.Minute)
				w.finish(w.takeJob("a"))
				p.SetDemand("a", 0)
				pass(time.Minute)
			}
			run(0)
			w.setBefore("Create", nil)
			run(10 * time.Minute)
			w.wantCreated("it failed not long ago", "one", "two", "two")
			run(30 * time.Minute)
			w.wantCreated("no machine was ready since", "one", "two", "two", "two")
			run(0)
			w.wantCreated("the preferred one again", "one", "two", "two", "two", "one")
		})
	})
}

func TestServiceGoesDown(t *testing.T) {
	down := func(w *world) { w.setBefore("List", only(atService("one"), fail)) }

	t.Run("a job ends there", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, fallback(1, 1, 0))
			w.start("a", 1)
			pass(time.Minute + 5*time.Second)
			down(w)
			w.finish(w.takeJob("a")) // Another job takes its place in the demand.
			pass(time.Minute)
			w.wantCreated("it may be back soon", "one")
			pass(10 * time.Second)
			w.wantCreated("the next job", "one", "two")
			pass(time.Minute)
			w.wantAt("the next job", "two", "a")
		})
	})

	t.Run("a machine boots there", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, fallback(1, 1, 0))
			w.start("a", 1)
			pass(5 * time.Second)
			down(w)
			pass(time.Minute)
			w.wantCreated("it may be back soon", "one")
			pass(10 * time.Second)
			w.wantCreated("somewhere else", "one", "two")
			pass(time.Minute)
			w.wantAt("nothing can be deleted there", "one", "-")
			w.wantCalls("nothing can be deleted there", "Delete", 0)
			w.setBefore("List", nil)
			pass(30 * time.Second)
			w.want("the other one is not needed", "a")
		})
	})

	t.Run("a job goes on there", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, fallback(1, 1, 0))
			w.start("a", 1)
			pass(time.Minute + 5*time.Second)
			w.takeJob("a")
			down(w)
			pass(time.Minute)
			w.wantCalls("it may be back soon", "RemoveRunner", 0)
			pass(5 * time.Minute)
			w.wantCalls("asked every minute", "RemoveRunner", 5)
			w.wantCreated("the job goes on", "one")
			w.want("the job goes on", "a")
		})
	})
}

// Machines of a compute config are shared by runner sets that cannot use each
// other's machines.
func TestSharedConfig(t *testing.T) {
	badQueue := only(func(c call) bool { return c.queue == "bad" }, fail)

	t.Run("a queue cannot get runners", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, shared(1, RunnerSet{}, RunnerSet{}))
			w.setBefore("NewRunner", badQueue)
			p := w.start("bad", 1)
			pass(time.Minute)
			w.want("it holds the only place", "-")
			p.SetDemand("other:a", 1)
			pass(time.Minute)
			w.want("a job of the other set gets it", "other:a")
			w.wantCalls("a job of the other set gets it", "Create", 2)
		})
	})

	t.Run("another queue of the set can", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, shared(1, RunnerSet{}, RunnerSet{}))
			w.setBefore("NewRunner", badQueue)
			p := w.start("bad", 1)
			pass(time.Minute + time.Second)
			// Both report before the next step.
			p.SetDemand("good", 1)
			p.SetDemand("other:a", 1)
			pass(30 * time.Second)
			w.want("the machine is used", "good")
			w.wantCalls("the machine is used", "Create", 1)
		})
	})

	t.Run("a broken set", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, shared(1, RunnerSet{}, RunnerSet{}))
			w.setBefore("Check", only(ofSet("ci/other"), fail))
			p := w.start("other:broken", 1)
			pass(0)
			p.SetDemand("a", 1)
			pass(11 * time.Minute)
			for range 5 {
				w.finish(w.takeJob("a"))
				pass(time.Minute)
			}
			w.want("each time the place is free", "a")
			w.wantCalls("the broken one had one turn", "Create", 7)
		})
	})

	t.Run("a queue cannot get a place", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, Config{Compute: limits(1, 1), Jobs: ci(map[string]RunnerSet{
				"set": {Targets: on("one")}, "other": {Targets: on("two")},
			})})
			w.add("busy", withRunner("x", true))
			p := w.start("x", 1, "first", 1, "second", 1, "other:a", 1)
			pass(time.Minute)
			w.want("it does not block another set", "x", "other:a")
			w.finish(w.named("busy"))
			p.SetDemand("x", 0)
			pass(time.Minute)
			w.want("it kept its place", "first", "other:a")
		})
	})

	t.Run("sets take turns", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, shared(5, RunnerSet{}, RunnerSet{}))
			w.start("a", 9, "other:a", 9)
			pass(time.Minute)
			w.want("one each per round", "a", "a", "a", "other:a", "other:a")
		})
	})

	t.Run("limit of a set", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, shared(5, RunnerSet{Max: 2}, RunnerSet{}))
			p := w.start("a", 5, "b", 5)
			pass(time.Minute)
			w.want("two for the set", "a", "b")
			p.SetDemand("other:c", 9)
			pass(time.Minute)
			w.want("the rest for others", "a", "b", "other:c", "other:c", "other:c")
		})
	})

	// A provider lists a machine only while the pool checks a new one.
	for name, cfg := range map[string]Config{
		"config": shared(1, RunnerSet{}, RunnerSet{}),
		"set":    fallback(1, 1, 1),
	} {
		t.Run("a machine is found late, limit of the "+name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := newWorld(t, cfg)
				w.setBefore("Check", func(_ context.Context, c call) error {
					if c.name != "busy" {
						time.Sleep(20 * time.Second)
					}
					return nil
				})
				p := w.start("a", 1)
				pass(bootTime + 5*time.Second)
				w.wantCalls("in progress", "Check", 1)
				busy := withRunner("other:b", true)
				if name == "set" {
					busy = onService("two", withRunner("b", true))
				}
				w.add("busy", busy)
				p.SetDemand("a", 1)
				pass(time.Minute)
				w.wantCalls("while the job runs", "Start", 0)
				w.finish(w.named("busy"))
				pass(2 * time.Minute)
				w.want("after the job", "a")
			})
		})
	}

	t.Run("huge demand", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, shared(4, RunnerSet{Min: 1}, RunnerSet{}))
			w.start("a", 1<<50, "other:a", 1<<50) // This never ends if the work grows with it.
			pass(time.Minute)
			w.want("as many as fit", "a", "a", "other:a", "other:a")
		})
	})
}

// Machines that wait for a job give way to a job of another runner set.
func TestDisplaces(t *testing.T) {
	t.Run("one for each job", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, shared(3, RunnerSet{Min: 3}, RunnerSet{}))
			p := w.start()
			pass(time.Minute)
			deletion, release := hold()
			w.setBefore("Delete", deletion)
			p.SetDemand("other:a", 2)
			for range 30 {
				pass(time.Second)
				p.SetDemand("other:b", 0) // Every step finds the same places.
			}
			w.wantCalls("while no place is free", "Delete", 2)
			release()
			pass(time.Minute)
			w.want("both jobs have a machine", "-", "other:a", "other:a")
			w.wantCalls("both jobs have a machine", "Delete", 2)
			w.finish(w.takeJob("other:a"))
			w.finish(w.takeJob("other:a"))
			p.SetDemand("other:a", 0)
			pass(time.Minute)
			w.want("after the job", "-", "-", "-")
		})
	})

	t.Run("not above the limit of the other set", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, shared(4, RunnerSet{Min: 3}, RunnerSet{Max: 2}))
			p := w.start()
			pass(time.Minute)
			p.SetDemand("other:a", 5)
			pass(5 * time.Minute)
			w.want("two for the other set", "-", "-", "other:a", "other:a")
			w.wantCalls("two for the other set", "Delete", 1)
		})
	})

	t.Run("not if a job needs it", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, shared(2, RunnerSet{Min: 1}, RunnerSet{}))
			p := w.start("a", 1)
			pass(5 * time.Second)
			p.SetDemand("a", 2)
			p.SetDemand("other:b", 1)
			pass(5 * time.Minute)
			w.want("both machines were needed", "a", "a")
			w.wantCalls("both machines were needed", "Delete", 0)
		})
	})

	t.Run("another one if it cannot be deleted", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, shared(2, RunnerSet{Min: 2}, RunnerSet{}))
			p := w.start()
			pass(time.Minute)
			var stuck string
			w.setBefore("Delete", func(_ context.Context, c call) error {
				if stuck == "" {
					stuck = c.name
				}
				if c.name == stuck {
					return errFake
				}
				return nil
			})
			p.SetDemand("other:a", 1)
			pass(time.Minute)
			w.want("the job has a machine", "-", "other:a")
		})
	})
}

func TestCapacity(t *testing.T) {
	for name, tt := range map[string]struct {
		cfg  Config
		want map[string]int // in this order, one machine each: a, other:b
	}{
		"shared config": {
			shared(5, RunnerSet{}, RunnerSet{}),
			map[string]int{"a": 4, "other:b": 4, "new": 3},
		},
		"limit of the set": {
			shared(5, RunnerSet{Max: 2}, RunnerSet{}),
			map[string]int{"a": 2, "other:b": 4, "new": 1},
		},
		"two configs": {
			Config{Compute: limits(1, 3), Jobs: ci(map[string]RunnerSet{
				"set": {Targets: on("one", "two")}, "other": {Targets: on("two")},
			})},
			map[string]int{"a": 3, "other:b": 3, "new": 2},
		},
		"two variants of a config": {
			Config{Compute: limits(3, 1), Jobs: ci(map[string]RunnerSet{
				"set": {Targets: on("one/a", "one/b")}, "other": {Targets: on("one")},
			})},
			map[string]int{"a": 2, "other:b": 2, "new": 1},
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := newWorld(t, tt.cfg)
				p := w.start("a", 1, "other:b", 1)
				pass(time.Minute)
				w.want("one each", "a", "other:b")
				for queue, want := range tt.want {
					if got := p.Capacity(queue); got != want {
						t.Errorf("capacity of %s = %d, want %d", queue, got, want)
					}
				}
				if got := p.Capacity("missing:a"); got != 0 {
					t.Errorf("capacity of an unknown runner set = %d, want 0", got)
				}
			})
		})
	}
}

func TestUnknownRunnerSet(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, single(0, 1))
		p := w.start("missing:a", 1, "missing/set:a", 1)
		pass(time.Minute)
		w.want("it has no machines")
		if got := strings.Count(p.logs.String(), "unknown runner set"); got != 2 {
			t.Errorf("%d errors, want one for each", got)
		}
	})
}

// The fake world checks that each runner is asked for at its own jobs provider and
// runner set.
func TestRestartFindsRunnerSet(t *testing.T) {
	sets := map[string]RunnerSet{"set": {Targets: on("one", "two")}, "other": {Targets: on("two", "one")}}
	both := Config{Compute: limits(4, 4), Jobs: map[string]Jobs{
		"ci": {RunnerSets: sets}, "gitlab": {RunnerSets: sets},
	}}

	t.Run("same names everywhere", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, both)
			demands := []any{"a", 1, "other:a", 1, "gitlab/a", 1, "gitlab/other:a", 1}
			p := w.start(demands...)
			pass(time.Minute)
			for _, queue := range []string{"a", "other:a", "gitlab/a", "gitlab/other:a"} {
				w.takeJob(queue)
			}
			p.stop()
			w.start(demands...)
			pass(5 * time.Minute)
			w.wantCalls("the jobs go on", "Create", 4)
			w.wantCalls("each is asked once", "RemoveRunner", 4)
		})
	})

	t.Run("a repository is not served anymore", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, single(0, 2))
			w.add("busy", withRunner("gone", true))
			w.setBefore("RemoveRunner", fail)
			w.start("a", 1)
			pass(10 * time.Minute)
			w.want("its job goes on", "a", "gone")
			w.finish(w.named("busy"))
			pass(time.Minute)
			w.want("until it stops", "a")
		})
	})

	// One of a jobs provider, and one that another version of onejob named.
	for name, change := range map[string]func(*vm){
		"runner set":           func(*vm) {},
		"jobs provider":        func(v *vm) { v.set = "gitlab/set" },
		"name in other format": func(v *vm) { v.Name = "onejob-" + v.label + "-abcdefgh" },
	} {
		t.Run("removed: "+name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := newWorld(t, single(0, 3))
				removed := func(v *vm) {
					v.set = "ci/removed"
					change(v)
				}
				w.add("unused", removed)
				w.add("busy", func(v *vm) {
					withRunner("a", true)(v)
					removed(v)
				})
				w.setBefore("Check", only(func(c call) bool { return c.name == "busy" }, hang))
				w.start("a", 3)
				pass(50 * time.Second)
				w.wantCalls("it does not hold up others", "Start", 2)
				w.setBefore("Check", nil)
				pass(10 * time.Hour)
				w.want("the job goes on and holds a place", "a", "a", "a")
				w.wantCalls("nobody can be asked", "RemoveRunner", 0)
				w.wantCalls("the unused one", "Delete", 1)
				pass(time.Hour)
				if w.named("busy") != nil {
					t.Error("the machine exists after the maximum lifetime")
				}
			})
		})
	}
}

func TestDrain(t *testing.T) {
	const message = "it can be removed"
	synctest.Test(t, func(t *testing.T) {
		cfg := single(1, 1)
		cfg.Compute["old"] = Compute{Max: 5}
		w := newWorld(t, cfg)
		w.add("unused", onService("old", func(*vm) {}))
		w.add("busy", onService("old", withRunner("a", true)))
		p := w.start("b", 3)
		pass(time.Minute)
		w.wantAt("the job goes on", "old", "a")
		w.finish(w.named("busy"))
		pass(9*time.Minute - time.Second)
		w.wantAt("empty", "old")
		if strings.Contains(p.logs.String(), message) {
			t.Error("a creation of an earlier process may still appear")
		}
		pass(time.Hour)
		if got := strings.Count(p.logs.String(), message); got != 1 {
			t.Errorf("logged %d times that the config can be removed, want 1", got)
		}
		w.wantCreated("nothing new on it", "one")
	})
}

func TestTimeouts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, single(0, 1))
		w.createTimeout = 90 * time.Second
		w.setBefore("Create", func(ctx context.Context, _ call) error {
			time.Sleep(89 * time.Second)
			return ctx.Err()
		})
		w.setBefore("Delete", hang)
		p := w.start("a", 1)
		pass(3 * time.Minute)
		w.want("the creation had enough time", "a")
		w.wantCalls("the creation had enough time", "Create", 1)
		w.finish(w.takeJob("a"))
		p.SetDemand("a", 0)
		pass(75 * time.Second)
		w.wantCalls("a deletion ends after a minute", "Delete", 1)
		pass(5 * time.Second)
		w.wantCalls("and is repeated", "Delete", 2)
	})

	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, single(0, 1))
		w.setBefore("Create", hang)
		p := w.start("a", 1)
		pass(time.Minute)
		if !strings.Contains(p.logs.String(), "cannot create machine") {
			t.Error("Create goes on for longer than other calls")
		}
	})
}

// TestChurn runs many jobs while calls are slow and fail at random, services go
// down, and onejob restarts now and then. The fake world checks the rules, and in
// the end every job must have run.
func TestChurn(t *testing.T) {
	for seed := range uint64(30) {
		synctest.Test(t, func(t *testing.T) { churn(t, seed) })
	}
}

func churn(t *testing.T, seed uint64) {
	t.Logf("seed %d", seed)
	w := newWorld(t, Config{
		Compute: map[string]Compute{"one": {Max: 3}, "two": {Max: 2}, "three": {Max: 1}},
		Jobs: map[string]Jobs{
			"ci": {RunnerSets: map[string]RunnerSet{
				"set":    {Min: 1, Targets: on("one", "two/small", "two/large")},
				"capped": {Max: 2, Targets: on("two", "one")},
			}},
			"gitlab": {RunnerSets: map[string]RunnerSet{"set": {Targets: on("one", "three")}}},
		},
	})
	rng := rand.New(rand.NewPCG(seed, 0))
	chance := func(percent int) bool { return rng.IntN(100) < percent }
	down := map[string]bool{}
	unreliable := func(ctx context.Context, c call) error {
		w.mu.Lock()
		delay := time.Duration(rng.IntN(20_000)) * time.Millisecond
		broken := chance(5)
		if down[c.service] && slices.Contains([]string{"Create", "List", "Delete"}, c.op) {
			broken = true
		}
		w.mu.Unlock()
		time.Sleep(delay)
		if broken {
			return errFake
		}
		return ctx.Err()
	}
	ops := []string{"Create", "List", "Delete", "NewRunner", "RemoveRunner", "Check", "Start"}
	for _, op := range ops {
		w.setBefore(op, unreliable)
		w.setAfter(op, unreliable)
	}
	w.setBefore("Create", func(ctx context.Context, c call) error {
		err := unreliable(ctx, c)
		w.mu.Lock()
		defer w.mu.Unlock()
		if err != nil && chance(50) {
			return refuse(ctx, c)
		}
		return err
	})

	queues := []string{"a", "b", "capped:a", "capped:b", "gitlab/a"}
	const jobs = 60
	waiting := map[string]int{}
	p := w.start()
	added, left := 0, 1
	for turn := 0; left > 0; turn++ {
		if turn == 10_000 {
			t.Fatalf("%d jobs did not run in time", left)
		}
		w.mu.Lock()
		restart := chance(3)
		for _, service := range []string{"one", "two", "three"} {
			// A service that is down is back after 100 seconds on average.
			if down[service] && chance(5) || !down[service] && chance(1) {
				down[service] = !down[service]
			}
		}
		w.mu.Unlock()
		if restart {
			p.stop()
			p = w.start() // It knows no demand for a few seconds.
		}
		pass(5 * time.Second)

		w.mu.Lock()
		if added < jobs && chance(30) {
			waiting[queues[rng.IntN(len(queues))]]++
			added++
		}
		demand := map[string]int{}
		for _, v := range w.vms {
			switch {
			case v.job && chance(5):
				v.job, v.runner = false, false
				v.State = compute.StateStopped
			case v.runner && !v.job && waiting[v.queue] > 0 && chance(50):
				v.job = true
				waiting[v.queue]--
			case waiting[v.queue] > 0 && chance(1):
				waiting[v.queue]-- // canceled
			}
			if v.job {
				demand[v.queue]++
			}
		}
		w.mu.Unlock()

		left = jobs - added
		for _, queue := range queues {
			demand[queue] += waiting[queue]
			left += demand[queue]
			p.SetDemand(queue, demand[queue])
		}
	}

	for _, op := range ops {
		w.setBefore(op, nil)
		w.setAfter(op, nil)
	}
	pass(15 * time.Minute)
	w.want("after all jobs", "-")
}
