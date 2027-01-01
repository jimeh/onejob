package pool

import (
	"context"
	"fmt"
	"maps"
	"math"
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
	vanish := func(w *world) hook {
		return func(_ context.Context, c call) error {
			w.mu.Lock()
			defer w.mu.Unlock()
			w.vms = slices.DeleteFunc(w.vms, func(v *vm) bool { return v.Name == c.name })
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
		"disappears": {after: 3 * time.Minute, set: func(w *world, h func(hook) hook) {
			w.setAfter("Create", h(vanish(w)))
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

	// Each machine takes so long that the first failure is old when the last target
	// has its turn.
	t.Run("every target gets a turn, starts fail", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			names := []string{"one", "two", "three", "four", "five", "six"}
			cfg := Config{
				Compute: map[string]Compute{},
				Jobs:    ci(map[string]RunnerSet{"set": {Max: 1, Targets: on(names...)}}),
			}
			for _, name := range names {
				cfg.Compute[name] = Compute{Max: 1}
			}
			w := newWorld(t, cfg)
			w.realistic()
			w.boot = 8 * time.Minute
			w.setBefore("Start", only(atService(names[:5]...), fail))
			w.start("a", 1)
			pass(time.Hour)
			w.wantCreated("one after the other", names...)
			w.want("the last one works", "a")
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
			run(5 * time.Minute)
			w.wantCreated("it is avoided", "one", "two", "two")
			run(5 * time.Minute)
			w.wantCreated("no runner started since", "one", "two", "two", "two")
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

	// A provider lists a machine only while the pool prepares a new one.
	for name, cfg := range map[string]Config{
		"config": shared(1, RunnerSet{}, RunnerSet{}),
		"set":    fallback(1, 1, 1),
	} {
		for _, during := range []string{"Check", "NewRunner"} {
			t.Run("a machine is found late, limit of the "+name+", during "+during, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					w := newWorld(t, cfg)
					w.setBefore(during, func(_ context.Context, c call) error {
						if c.name != "busy" {
							time.Sleep(20 * time.Second)
						}
						return nil
					})
					p := w.start("a", 1)
					pass(bootTime + 5*time.Second)
					w.wantCalls("in progress", during, 1)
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
	}

	t.Run("huge demand", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, shared(4, RunnerSet{Min: 1}, RunnerSet{}))
			w.realistic()
			// This never ends if the work grows with it.
			w.start("a", math.MaxInt, "b", math.MaxInt, "other:a", math.MaxInt)
			pass(5 * time.Minute)
			w.want("as many as fit", "a", "a", "b", "other:a")
			w.wantCalls("all are needed", "Delete", 0)
		})
	})
}

// The demand falls when a job ends, some seconds before its machine powers off. It
// can also fall for a moment although all jobs still wait.
func TestDemandFalls(t *testing.T) {
	for name, tt := range map[string]struct {
		other int // jobs of the other runner set, which has no place
		want  []string
	}{
		"alone":                    {0, []string{"a"}},
		"the other set is waiting": {1, []string{"a", "other:b"}},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := newWorld(t, shared(2, RunnerSet{}, RunnerSet{}))
				p := w.start("a", 1)
				pass(time.Minute)
				ending := w.takeJob("a")
				p.SetDemand("a", 2)
				pass(15 * time.Second)
				w.wantCreated("one boots", "one", "one")
				p.SetDemand("other:b", tt.other)
				pass(time.Second)

				p.SetDemand("a", 1)
				pass(5 * time.Second)
				w.wantCalls("before the machine is off", "Delete", 0)
				w.finish(ending)
				pass(2 * time.Minute)
				w.want("after the job", tt.want...)
				w.wantCalls("after the job", "Delete", 1)
			})
		})
	}

	// running returns a world in which machines boot for as many jobs as run.
	running := func(t *testing.T, jobs int) (*world, testPool, []*vm) {
		w := newWorld(t, single(0, 2*jobs))
		p := w.start("a", jobs)
		pass(time.Minute)
		var machines []*vm
		for range jobs {
			machines = append(machines, w.takeJob("a"))
		}
		w.boot = 10 * time.Minute
		p.SetDemand("a", 2*jobs)
		pass(5 * time.Second)
		w.wantCalls("one for each job", "Create", 2*jobs)
		return w, p, machines
	}

	t.Run("one after the other", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			const jobs = 10
			w, p, machines := running(t, jobs)
			for i, m := range machines {
				p.SetDemand("a", 2*jobs-1-i)
				pass(10 * time.Second)
				w.finish(m)
				pass(10 * time.Second)
			}
			w.wantCalls("only those of jobs that ended", "Delete", jobs)
			w.wantCalls("none is replaced", "Create", 2*jobs)
		})
	})

	t.Run("one was canceled while others end", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			const jobs = 5
			w, p, machines := running(t, jobs)
			p.SetDemand("a", jobs) // All that wait are canceled.
			for i, m := range machines[:4] {
				p.SetDemand("a", jobs-1-i)
				pass(5 * time.Second)
				w.finish(m)
				pass(15 * time.Second)
			}
			w.want("only the last job is left", "a")
			w.wantCalls("none is replaced", "Create", 2*jobs)
		})
	})

	t.Run("a runner cannot be prepared at that moment", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, single(0, 2))
			w.setBefore("NewRunner", func(context.Context, call) error {
				time.Sleep(5 * time.Second)
				return errFake
			})
			p := w.start("a", 1)
			pass(bootTime - 5*time.Second)
			p.SetDemand("a", 2)
			pass(8 * time.Second)
			w.wantCalls("one starts, one boots", "NewRunner", 1)
			p.SetDemand("a", 1)
			pass(3 * time.Second)
			w.setBefore("NewRunner", nil)
			p.SetDemand("a", 2)
			pass(2 * time.Minute)
			w.want("each job has a machine", "a", "a")
			w.wantCalls("each job has a machine", "Create", 2)
		})
	})

	t.Run("a minute after another one was canceled", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w, p, machines := running(t, 2)
			p.SetDemand("a", 3)
			pass(55 * time.Second)
			w.wantCalls("it may be needed", "Delete", 0)
			p.SetDemand("a", 2)
			pass(12 * time.Second)
			w.wantCalls("only the one of the canceled job", "Delete", 1)
			w.finish(machines[0])
			pass(time.Minute)
			w.wantCalls("and the one of the job that ended", "Delete", 2)
			w.wantCalls("none is replaced", "Create", 4)
		})
	})

	t.Run("the demand falls for a moment", func(t *testing.T) {
		for _, demand := range []int{0, 1, 2} {
			synctest.Test(t, func(t *testing.T) {
				w := newWorld(t, single(0, 3))
				w.boot = 3 * time.Minute
				p := w.start("a", 3)
				for range 3 {
					pass(50 * time.Second)
					p.SetDemand("a", demand)
					pass(5 * time.Second)
					p.SetDemand("a", 3)
				}
				pass(time.Minute)
				w.want("each job has a machine", "a", "a", "a")
				w.wantCalls("each job has a machine", "Create", 3)
			})
		}
	})

	t.Run("all were canceled", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, single(0, 2))
			w.boot = 3 * time.Minute
			p := w.start("a", 2)
			pass(5 * time.Second)
			p.SetDemand("a", 0)
			pass(55 * time.Second)
			w.want("they may be needed", "-", "-")
			pass(10 * time.Second)
			w.want("they are not")
		})
	})

	t.Run("not for longer if it falls again", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, single(0, 2))
			w.boot = 3 * time.Minute
			p := w.start("a", 2)
			pass(5 * time.Second)
			p.SetDemand("a", 1) // canceled
			pass(50 * time.Second)
			p.SetDemand("a", 0)
			p.SetDemand("a", 1)
			pass(15 * time.Second)
			w.want("a minute after the first time", "-")
		})
	})

	t.Run("not once the demand is back", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, shared(2, RunnerSet{Min: 1}, RunnerSet{}))
			w.boot = 3 * time.Minute
			p := w.start("a", 1)
			pass(5 * time.Second)
			p.SetDemand("a", 0)
			p.SetDemand("a", 1)
			p.SetDemand("other:b", 1)
			pass(5 * time.Second)
			w.wantCalls("a job comes before min", "Delete", 1)
		})
	})

	t.Run("not a job that was found", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, shared(2, RunnerSet{Min: 1}, RunnerSet{}))
			w.add("found", withRunner("a", true))
			p := w.start("a", 1)
			pass(35 * time.Second)
			w.want("one is idle", "a", "-")
			p.SetDemand("other:b", 1)
			pass(5 * time.Second)
			w.wantCalls("a job comes before an idle machine", "Create", 2)
		})
	})

	t.Run("its machine is gone", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, shared(3, RunnerSet{Min: 1}, RunnerSet{}))
			p := w.start("a", 2)
			pass(time.Minute)
			w.takeJob("a")
			ending := w.takeJob("a")
			p.SetDemand("a", 1)
			pass(time.Second)
			w.finish(ending)
			pass(15 * time.Second)
			w.want("after the job", "a", "-")
			p.SetDemand("other:b", 2)
			pass(5 * time.Second)
			w.wantCalls("a job comes before an idle machine", "Delete", 2)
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

	// Its job would have to wait for the newer one, which may be on a target that
	// does not work.
	t.Run("not the older one of two", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			cfg := fallback(1, 1, 0)
			cfg.Jobs["ci"].RunnerSets["set"] = RunnerSet{Min: 1, Targets: on("one", "two")}
			cfg.Jobs["ci"].RunnerSets["other"] = RunnerSet{Targets: on("one")}
			w := newWorld(t, cfg)
			w.realistic()
			p := w.start()
			pass(time.Minute)
			p.SetDemand("a", 1)
			pass(time.Minute)
			w.wantCreated("one for min and one for the job", "one", "two")
			p.SetDemand("other:b", 1)
			pass(5 * time.Minute)
			w.wantAt("the job has the older one", "one", "a")
			w.wantCalls("the job has the older one", "Delete", 0)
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

// What keeps failing must not take places from the rest again and again, but gets
// its normal turn after a while.
func TestTurnAfterFailure(t *testing.T) {
	ofQueue := func(name string, h hook) hook {
		return only(func(c call) bool { return c.queue == name }, h)
	}
	once := func(h hook) hook {
		failed := false
		return func(ctx context.Context, c call) error {
			if failed {
				return nil
			}
			failed = true
			return h(ctx, c)
		}
	}
	// What can go wrong for queue "a", whose set is "ci/set".
	failures := map[string]struct {
		op string
		h  func(hook) hook // limits a hook to what fails
		do hook
	}{
		"Create":    {"Create", func(h hook) hook { return only(ofSet("ci/set"), h) }, refuse},
		"Check":     {"Check", func(h hook) hook { return only(ofSet("ci/set"), h) }, fail},
		"Start":     {"Start", func(h hook) hook { return only(ofSet("ci/set"), h) }, fail},
		"NewRunner": {"NewRunner", func(h hook) hook { return ofQueue("a", h) }, fail},
	}
	// What the other set wants the only place for.
	others := map[string]struct {
		min    int
		demand int
		stuck  bool // its queue cannot get runners
	}{
		"idle machine": {min: 1},
		"job":          {demand: 1},
		"failed queue": {demand: 1, stuck: true},
	}

	for what, f := range failures {
		for keeper, other := range others {
			start := func(t *testing.T, h hook) (*world, testPool) {
				w := newWorld(t, shared(1, RunnerSet{}, RunnerSet{Min: other.min}))
				w.realistic()
				both := func(ctx context.Context, c call) error {
					if other.stuck && c.op == "NewRunner" && c.queue == "other:b" {
						return errFake
					}
					if c.op == f.op {
						return f.h(h)(ctx, c)
					}
					return nil
				}
				w.setBefore("NewRunner", both)
				w.setBefore(f.op, both)
				p := w.start("other:b", other.demand)
				pass(5 * time.Minute)
				return w, p
			}

			t.Run(what+" always fails, "+keeper, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					w, p := start(t, f.do)
					if keeper == "job" {
						w.takeJob("other:b")
					}
					p.SetDemand("a", 1)
					pass(2 * time.Hour)
					limit := 12
					if keeper == "job" {
						limit = 0
					}
					w.wantAtMost("in 2 hours", "ci/other", "Delete", limit)

					before := len(w.queuesOf("Start"))
					w.setBefore(f.op, nil)
					w.setBefore("NewRunner", nil)
					if keeper == "job" {
						w.finish(w.named(w.lastCall("Start").name))
					}
					p.SetDemand("other:b", 0)
					pass(20 * time.Minute)
					if !slices.Contains(w.queuesOf("Start")[before:], "a") {
						t.Error("the job does not run although nothing fails anymore")
					}
				})
			})

			t.Run(what+" failed once, "+keeper, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					w, p := start(t, once(f.do))
					if keeper == "job" {
						p.SetDemand("other:b", 2) // There is always another one.
					}
					p.SetDemand("a", 1)
					w.work(30 * time.Minute)
					starts := w.queuesOf("Start")
					if f.op == "Start" { // The first one for the queue failed.
						starts = starts[slices.Index(starts, "a")+1:]
					}
					if !slices.Contains(starts, "a") {
						t.Errorf("no turn in 30 minutes, runners were started for %q", starts)
					}
				})
			})
		}
	}

	t.Run("the good target has a machine that nobody needs", func(t *testing.T) {
		for keeper, other := range others {
			t.Run(keeper, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					cfg := fallback(1, 1, 1)
					cfg.Jobs["ci"].RunnerSets["other"] = RunnerSet{Min: other.min, Targets: on("two")}
					w := newWorld(t, cfg)
					w.realistic()
					w.setBefore("Start", only(atService("one"), fail))
					if other.stuck {
						w.setBefore("NewRunner", ofQueue("other:b", fail))
					}
					p := w.start("other:b", other.demand)
					pass(5 * time.Minute)
					p.SetDemand("a", 1)
					pass(10 * time.Minute)
					if keeper == "job" {
						w.wantAt("the job goes on", "two", "other:b")
						w.finish(w.takeJob("other:b"))
						p.SetDemand("other:b", 0)
						pass(10 * time.Minute)
					} else {
						w.wantCreated("one failure is enough", "two", "one", "two")
					}
					w.wantAt("the job runs", "two", "a")
					w.wantAtMost("one deletion", "ci/other", "Delete", 1)
				})
			})
		}
	})

	t.Run("the good target is full", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			cfg := fallback(1, 1, 0)
			cfg.Jobs["ci"].RunnerSets["other"] = RunnerSet{Targets: on("one")}
			w := newWorld(t, cfg)
			w.realistic()
			w.setBefore("Start", only(atService("two"), fail))
			p := w.start("other:b", 1)
			pass(5 * time.Minute)
			job := w.takeJob("other:b")
			p.SetDemand("a", 1)
			pass(5 * time.Minute)
			w.wantCreated("the other target was tried once", "one", "two")
			w.finish(job) // Another job of the same queue waits already.
			pass(5 * time.Minute)
			w.wantAt("the job got the next free place", "one", "a")
		})
	})

	t.Run("the target that works again is full", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			cfg := fallback(1, 1, 1)
			cfg.Jobs["ci"].RunnerSets["other"] = RunnerSet{Targets: on("one")}
			w := newWorld(t, cfg)
			w.realistic()
			w.setBefore("Create", only(atService("one"), once(refuse)))
			w.setBefore("Start", only(atService("two"), fail))
			p := w.start("a", 1)
			pass(20 * time.Second)
			w.wantCreated("both were tried", "one", "two")
			p.SetDemand("other:b", 2) // There is always another one.
			w.work(30 * time.Minute)
			services := w.servicesOf("Start")
			for i, queue := range w.queuesOf("Start") {
				if queue == "a" && services[i] == "one" {
					return
				}
			}
			t.Error("no turn in 30 minutes on the target that works again")
		})
	})

	// There is always a target with a free place that failed a while ago.
	t.Run("the others fail slowly", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			broken := []string{"two", "three", "four"}
			cfg := single(0, 1)
			for _, name := range broken {
				cfg.Compute[name] = Compute{Max: 1}
			}
			cfg.Jobs["ci"].RunnerSets["set"] = RunnerSet{Max: 1, Targets: on("one", "two", "three", "four")}
			cfg.Jobs["ci"].RunnerSets["other"] = RunnerSet{Min: 1, Targets: on("one")}
			w := newWorld(t, cfg)
			w.realistic()
			w.boot = 8 * time.Minute
			p := w.start()
			pass(10 * time.Minute)
			w.setBefore("Create", only(ofSet("ci/set"), only(atService("one"), once(refuse))))
			w.setBefore("Start", only(atService(broken...), fail))
			p.SetDemand("a", 1)
			pass(time.Hour)
			w.wantAt("the job runs", "one", "a")
		})
	})

	// There is often a machine to come on a broken target when a place is free.
	for _, broken := range [][]string{{"two"}, {"two", "three", "four"}} {
		for _, job := range []time.Duration{time.Minute, 15 * time.Minute, time.Hour} {
			t.Run(fmt.Sprintf("the good target is full, %d others fail, jobs of %v", len(broken), job), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					cfg := single(0, 1)
					for _, name := range broken {
						cfg.Compute[name] = Compute{Max: 1}
					}
					cfg.Jobs["ci"].RunnerSets["set"] = RunnerSet{Max: 1, Targets: on(append(broken, "one")...)}
					cfg.Jobs["ci"].RunnerSets["other"] = RunnerSet{Targets: on("one")}
					w := newWorld(t, cfg)
					w.realistic()
					w.boot = 8 * time.Minute
					w.setBefore("Start", only(atService(broken...), fail))
					p := w.start("other:b", 2) // There is always another one.
					pass(time.Minute)
					p.SetDemand("a", 1)
					w.workWith(24*time.Hour, job)
					services := w.servicesOf("Start")
					for i, queue := range w.queuesOf("Start") {
						if queue == "a" && services[i] == "one" {
							return
						}
					}
					t.Error("no turn in 24 hours on the good target")
				})
			})
		}
	}

	// They need so long to fail that one of them always had its last failure a
	// while ago.
	for name, broken := range map[string]map[string]RunnerSet{
		"a set with two targets": {"set": {Targets: on("one/a", "one/b")}},
		"two sets":               {"set": {Targets: on("one")}, "third": {Targets: on("one")}},
	} {
		t.Run(name+" never works", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cfg := single(0, 1)
				cfg.Jobs["ci"].RunnerSets["other"] = RunnerSet{Targets: on("one")}
				demands := []any{}
				for set, rs := range broken {
					cfg.Jobs["ci"].RunnerSets[set] = rs
					demands = append(demands, set+":a", 1)
				}
				w := newWorld(t, cfg)
				w.realistic()
				w.setBefore("Check", only(ofSet("ci/set", "ci/third"), fail))
				p := w.start(demands...)
				pass(time.Minute)
				p.SetDemand("other:b", 2) // There is always another one.
				w.work(12 * time.Hour)
				if got := w.count("Start"); got < 12 {
					t.Errorf("%d runners in 12 hours for the set that works, want at least 12", got)
				}
			})
		})
	}

	t.Run("the only good target is on a service that is down", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			cfg := fallback(1, 1, 0)
			cfg.Jobs["ci"].RunnerSets["set"] = RunnerSet{Targets: on("one/a", "one/b", "two")}
			cfg.Jobs["ci"].RunnerSets["other"] = RunnerSet{Targets: on("one")}
			w := newWorld(t, cfg)
			w.realistic()
			w.setBefore("List", only(atService("two"), fail))
			w.setBefore("Check", only(ofSet("ci/set"), fail))
			p := w.start("a", 1)
			pass(2 * time.Minute)
			p.SetDemand("other:b", 2) // There is always another one.
			w.work(12 * time.Hour)
			if got := w.count("Start"); got < 12 {
				t.Errorf("%d runners in 12 hours for the set that works, want at least 12", got)
			}
		})
	})

	t.Run("runners of one queue never start", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, single(0, 1))
			w.realistic()
			w.setBefore("Start", ofQueue("a", fail))
			p := w.start("a", 1)
			p.SetDemand("b", 1)
			pass(time.Hour)
			if got := w.queuesOf("Start"); !slices.Contains(got, "b") {
				t.Errorf("runners were started for %q, want the other queue too", got)
			}
		})
	})

	for name, result := range map[string]error{"works": nil, "fails": errFake} {
		t.Run("a machine stops while its runner is prepared, which "+name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := newWorld(t, fallback(1, 1, 1))
				w.realistic()
				w.setBefore("NewRunner", once(func(_ context.Context, c call) error {
					w.mu.Lock()
					v := w.named(c.name)
					w.mu.Unlock()
					w.finish(v)
					time.Sleep(25 * time.Second)
					return result
				}))
				w.start("a", 1)
				pass(20 * time.Minute)
				w.wantCreated("the next target is used", "one", "two")
				w.wantAt("the next target is used", "two", "a")
			})
		})
	}

	t.Run("the good target is full for long", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			cfg := fallback(1, 1, 0)
			cfg.Jobs["ci"].RunnerSets["other"] = RunnerSet{Targets: on("one")}
			w := newWorld(t, cfg)
			w.realistic()
			w.setBefore("Start", only(atService("two"), fail))
			p := w.start("other:b", 1)
			pass(5 * time.Minute)
			w.takeJob("other:b")
			p.SetDemand("a", 1)
			pass(6 * time.Hour)
			// The time between two attempts is 10, 20, 40, 80 and 160 minutes.
			w.wantAtMost("the broken one is used less and less", "ci/set", "Create", 6)
			w.setBefore("Start", nil)
			pass(3 * time.Hour)
			w.wantAt("the job runs once it works", "two", "a")
		})
	})

	// The machines for min and for the job fail at different times, so there is
	// always one to come.
	t.Run("the others fail in turn and the set has a min", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			cfg := single(0, 1)
			cfg.Compute["two"] = Compute{Max: 2}
			cfg.Jobs["ci"].RunnerSets["set"] = RunnerSet{Min: 1, Max: 2, Targets: on("one", "two/a", "two/b", "two/c")}
			cfg.Jobs["ci"].RunnerSets["z"] = RunnerSet{Min: 1, Targets: on("one")}
			w := newWorld(t, cfg)
			w.realistic()
			w.boot = 8 * time.Minute
			w.setBefore("Create", only(ofSet("ci/set"), only(atService("one"), once(refuse))))
			w.setBefore("Start", only(atService("two"), fail))
			gate, release := hold()
			w.setBefore("List", only(atService("one"), gate))
			p := w.start()
			pass(0)
			release()
			pass(time.Minute)
			p.SetDemand("a", 1)
			pass(3 * time.Hour)
			w.wantAt("the job runs", "one", "a")
		})
	})

	t.Run("a good target comes before one that failed long ago", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			cfg := fallback(1, 1, 0)
			cfg.Jobs["ci"].RunnerSets["other"] = RunnerSet{Min: 1, Targets: on("two")}
			w := newWorld(t, cfg)
			w.realistic()
			w.setBefore("Start", only(atService("one"), fail))
			p := w.start("a", 1)
			pass(10 * time.Minute)
			w.finish(w.takeJob("a"))
			p.SetDemand("a", 0)
			pass(15 * time.Minute)
			w.wantAt("the other set has its machine", "two", "-")
			before := len(w.servicesOf("Create"))
			p.SetDemand("a", 1)
			pass(5 * time.Minute)
			if got := w.servicesOf("Create")[before:]; !slices.Equal(got, []string{"two"}) {
				t.Errorf("machines were created on %q, want only the good target", got)
			}
			w.wantAt("the job runs", "two", "a")
		})
	})

	// The machines of two sets are never ready. The target of the third one failed
	// long ago, and no job proved since that it works again.
	t.Run("idle machines", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			cfg := shared(1, RunnerSet{Min: 1}, RunnerSet{Min: 1})
			cfg.Jobs["ci"].RunnerSets["another"] = RunnerSet{Min: 1, Targets: on("one")}
			w := newWorld(t, cfg)
			w.realistic()
			w.setBefore("Create", only(ofSet("ci/set"), once(refuse)))
			w.setBefore("Check", only(ofSet("ci/other", "ci/another"), fail))
			w.start()
			pass(time.Hour)
			for _, name := range w.namesOf("Create") {
				if v := w.named(name); v != nil && v.set == "ci/set" {
					return
				}
			}
			t.Error("the set that works has no idle machine")
		})
	})

	t.Run("a place is made for the queue that asked", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, shared(10, RunnerSet{}, RunnerSet{}))
			w.realistic()
			w.setBefore("NewRunner", ofQueue("a", fail))
			p := w.start("a", 5)
			pass(5 * time.Minute)
			p.SetDemand("other:b", 6)
			pass(5 * time.Minute)
			w.want("all jobs have a machine", "-", "-", "-", "-",
				"other:b", "other:b", "other:b", "other:b", "other:b", "other:b")
			w.wantCalls("all jobs have a machine", "Create", 5+6)
			w.wantCalls("all jobs have a machine", "Delete", 1)
		})
	})

	// The target of one set fails, and the runners of the other set.
	t.Run("both fail", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, shared(2, RunnerSet{}, RunnerSet{}))
			w.realistic()
			w.setBefore("NewRunner", ofQueue("a", fail))
			w.setBefore("Start", only(ofSet("ci/other"), fail))
			w.start("a", 2, "other:b", 1)
			pass(2 * time.Hour)
			w.wantAtMost("in 2 hours", "ci/set", "Delete", 12)
			w.setBefore("Start", nil)
			pass(20 * time.Minute)
			w.want("its target works again", "-", "other:b")
		})
	})

	for _, limit := range []int{1, 10} {
		t.Run(fmt.Sprintf("no queue gets a runner, max %d", limit), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := newWorld(t, shared(limit, RunnerSet{}, RunnerSet{}))
				w.realistic()
				w.setBefore("NewRunner", fail)
				w.start("a", limit, "other:b", limit)
				pass(2 * time.Hour)
				for _, set := range []string{"ci/set", "ci/other"} {
					w.wantAtMost("in 2 hours", set, "Delete", 6*limit)
				}
				w.setBefore("NewRunner", nil)
				w.work(20 * time.Minute)
				for _, queue := range []string{"a", "other:b"} {
					if !slices.Contains(w.queuesOf("Start"), queue) {
						t.Errorf("the job of %q does not run after the failure", queue)
					}
				}
			})
		})
	}

	t.Run("the failed queue has no job for a while", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, shared(1, RunnerSet{}, RunnerSet{Min: 1}))
			w.setBefore("NewRunner", fail)
			p := w.start()
			for range 60 {
				pass(30 * time.Second)
				p.SetDemand("a", 1)
				pass(90 * time.Second)
				p.SetDemand("a", 0)
			}
			// Now and then, the job is gone before the call could fail again.
			w.wantAtMost("in 2 hours", "ci/other", "Delete", 24)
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
// down, and onejob restarts now and then. One service is paused all the time. In some runs
// the config changes too. The fake world checks the rules, and in the end every job must
// have run.
func TestChurn(t *testing.T) {
	for seed := range uint64(60) {
		synctest.Test(t, func(t *testing.T) { churn(t, seed, seed >= 30) })
	}
}

func churn(t *testing.T, seed uint64, changes bool) {
	t.Logf("seed %d", seed)
	w := newWorld(t, Config{
		Compute: map[string]Compute{"one": {Max: 3}, "two": {Max: 2}, "three": {Max: 1}, "paused": {}},
		Jobs: map[string]Jobs{
			"ci": {RunnerSets: map[string]RunnerSet{
				"set":    {Min: 1, Targets: on("paused", "one", "two/small", "two/large")},
				"capped": {Max: 2, Targets: on("two", "paused", "one")},
			}},
			"gitlab": {RunnerSets: map[string]RunnerSet{"set": {Targets: on("one", "three")}}},
		},
	})
	w.add("unused", onService("paused", func(*vm) {}))
	w.add("waits", onService("paused", withRunner("capped:a", false)))
	w.add("busy", onService("paused", withRunner("a", true)))
	services := slices.Sorted(maps.Keys(w.cfg.Compute))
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

	// The calls use the other source at the same time.
	full, changed, changing := w.cfg, 0, rand.New(rand.NewPCG(seed, 1))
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
		for _, service := range services {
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
		if changes && added < jobs && turn%20 == 0 {
			for _, set := range []string{"ci/set", "ci/capped", "gitlab/set"} {
				if changing.IntN(5) == 0 {
					w.setup(set, fmt.Sprint(turn))
				}
			}
			for _, service := range services {
				w.versions[service] = changing.IntN(2)
			}
			w.mustReconfigure(p, func(cfg *Config) { partOf(full, cfg, changing) })
			changed++
		}
		if changes && added == jobs && turn%20 == 0 {
			w.mustReconfigure(p, func(cfg *Config) { cfg.Compute, cfg.Jobs = full.Compute, full.Jobs })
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
	w.wantAt("after all jobs", "paused")
	if changes && changed < 5 {
		t.Errorf("the config changed %d times, want it more often", changed)
	}
}

// partOf makes cfg a config that lacks some parts of another one, with other limits.
func partOf(full Config, cfg *Config, rng *rand.Rand) {
	chance := func(percent int) bool { return rng.IntN(100) < percent }
	cfg.Compute, cfg.Jobs = maps.Clone(full.Compute), map[string]Jobs{}
	for _, service := range slices.Sorted(maps.Keys(cfg.Compute)) {
		c := cfg.Compute[service]
		c.Max = rng.IntN(c.Max + 1)
		c.Variants = map[string]string{"small": fmt.Sprint(rng.IntN(2))}
		cfg.Compute[service] = c
	}
	if chance(30) {
		delete(cfg.Compute, "three")
	}
	for _, provider := range slices.Sorted(maps.Keys(full.Jobs)) {
		sets := map[string]RunnerSet{}
		for _, name := range slices.Sorted(maps.Keys(full.Jobs[provider].RunnerSets)) {
			s := full.Jobs[provider].RunnerSets[name]
			s.Targets = slices.DeleteFunc(slices.Clone(s.Targets), func(t Target) bool {
				_, exists := cfg.Compute[t.Compute]
				// A set that loses a target on a service that was never listed can exceed
				// its maximum, by a restart or by a change, see the design.
				return !exists || s.Max == 0 && chance(20)
			})
			// With a service that is paused, a min is valid whatever the limits are.
			if !slices.ContainsFunc(s.Targets, func(t Target) bool { return cfg.Compute[t.Compute].Max == 0 }) {
				s.Min = 0
			}
			if len(s.Targets) > 0 && chance(80) {
				sets[name] = s
			}
		}
		if len(sets) > 0 {
			cfg.Jobs[provider] = Jobs{RunnerSets: sets}
		}
	}
}
