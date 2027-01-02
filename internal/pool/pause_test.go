package pool

import (
	"context"
	"testing"
	"testing/synctest"
	"time"
)

const (
	jobsWait = "all compute configs of their runner set have a max of 0"
	isEmpty  = "has a max of 0 and no machine left, so it can be removed"
	isGone   = "was removed has no machine left"
)

func TestPause(t *testing.T) {
	bubble(t, "a job and an idle machine", func(t *testing.T) {
		w := newWorld(t, fallback(2, 2, 0))
		setRunnerSet("set", RunnerSet{Min: 1, Targets: on("one", "two")})(&w.cfg)
		p := w.start("a", 1)
		pass(time.Minute)
		job := w.takeJob("a")
		w.wantAt("before", "one", "-", "a")
		w.mustReconfigure(p, setMax("one", 0))
		pass(0)
		w.wantAt("only the job goes on", "one", "a")
		w.wantAt("the idle one is replaced", "two", "-")
		p.wantLogged(t, "the idle one", 1, "deleting machine", "reason=\"the config has changed\"")

		pass(time.Minute)
		w.finish(job)
		p.SetDemand("a", 0)
		p.SetDemand("b", 1)
		pass(time.Minute)
		w.wantAt("after the job", "one")
		w.wantCreated("nothing new", "one", "one", "two", "two")
	})

	// What is paused would otherwise count as a target that works, for which a job
	// rather waits.
	bubble(t, "the other target failed", func(t *testing.T) {
		w := newWorld(t, fallback(1, 1, 0))
		w.setBefore("Create", only(atService("two"), refuse))
		p := w.start("a", 1)
		pass(time.Minute)
		w.takeJob("a")
		p.SetDemand("b", 1)
		pass(time.Second)
		w.setBefore("Create", nil)
		pass(3 * time.Minute)
		w.wantCreated("it waits for the one that works", "one", "two")
		w.mustReconfigure(p, setMax("one", 0))
		pass(0)
		w.wantCreated("it uses the only one that is left", "one", "two", "two")
	})

	bubble(t, "a min that does not fit anymore", func(t *testing.T) {
		w := newWorld(t, fallback(3, 1, 0))
		setRunnerSet("set", RunnerSet{Min: 4, Targets: on("one", "two")})(&w.cfg)
		p := w.start()
		pass(time.Minute)
		w.want("before", "-", "-", "-", "-")
		w.mustReconfigure(p, setMax("one", 0))
		pass(time.Hour)
		w.want("what the other target allows", "-")
		w.wantAt("what the other target allows", "two", "-")
	})

	bubble(t, "capacity", func(t *testing.T) {
		w := newWorld(t, fallback(2, 3, 0))
		p := w.start("a", 1)
		pass(time.Minute)
		w.takeJob("a")
		w.mustReconfigure(p, setMax("one", 0))
		for queue, want := range map[string]int{"a": 4, "new": 3} {
			if got := p.Capacity(queue); got != want {
				t.Errorf("capacity of %s = %d, want %d", queue, got, want)
			}
		}
	})
}

func TestPauseDuringCreate(t *testing.T) {
	bubble(t, "another target", func(t *testing.T) {
		w := newWorld(t, fallback(1, 1, 0))
		h, release := hold()
		w.setBefore("Create", only(atService("one"), h))
		p := w.start("a", 1)
		pass(time.Second)
		w.mustReconfigure(p, setMax("one", 0))
		pass(0)
		w.wantCreated("the job does not wait", "one", "two")
		release()
		pass(time.Minute)
		w.wantAt("the late one is deleted", "one")
		w.wantAt("the job", "two", "a")
		w.wantCalls("the late one is not used", "NewRunner", 1)
	})

	// The place is shared, so a queue that loses its turn would be the last one.
	for name, tt := range map[string]struct{ before, after hook }{
		"succeeds":   {},
		"fails":      {after: fail},
		"is refused": {before: refuse},
	} {
		for when, raiseFirst := range map[string]bool{"before": false, "after": true} {
			bubble(t, name+" "+when+" the maximum is raised", func(t *testing.T) {
				w := newWorld(t, shared(1, RunnerSet{}, RunnerSet{}))
				h, release := hold()
				w.setBefore("Create", func(ctx context.Context, c call) error {
					_ = h(ctx, c)
					if tt.before != nil {
						return tt.before(ctx, c)
					}
					return nil
				})
				p := w.start("a", 1, "other:b", 1)
				pass(time.Second)
				w.setBefore("Create", nil)
				if tt.after != nil {
					old := w.namesOf("Create")[0]
					w.setAfter("Create", only(func(c call) bool { return c.name == old }, tt.after))
				}
				w.mustReconfigure(p, setMax("one", 0))
				if raiseFirst {
					w.mustReconfigure(p, setMax("one", 1))
				}
				release()
				if !raiseFirst {
					pass(20 * time.Second)
					w.want("while it is paused")
					w.mustReconfigure(p, setMax("one", 1))
				}
				pass(time.Minute)
				w.want("the first queue, without a delay", "a")
				w.wantCalls("the old machine is replaced", "Create", 2)
				w.wantCalls("the old machine is not used", "NewRunner", 1)
			})
		}
	}
}

func TestPauseDuringNewRunner(t *testing.T) {
	for name, limits := range map[string][]int{"paused": {0}, "paused and raised": {0, 1}} {
		bubble(t, name, func(t *testing.T) {
			w := newWorld(t, fallback(1, 1, 0))
			h, release := hold()
			w.setBefore("NewRunner", h)
			p := w.start("a", 1)
			pass(time.Minute)
			w.wantCalls("before", "NewRunner", 1)
			for _, limit := range limits {
				w.mustReconfigure(p, setMax("one", limit))
			}
			release()
			pass(0)
			w.wantCalls("no runner starts", "Start", 0)
			w.wantCalls("the machine is deleted", "Delete", 1)
			p.wantLogged(t, "the machine is deleted", 1, "deleting machine", "reason=\"the config has changed\"")
			pass(time.Minute)
			w.want("the job gets another one", "a")
			w.wantCalls("the job gets another one", "Create", 2)
		})
	}
}

// A provider that does not work is a reason to pause it. Once it works again, the target
// must not be avoided for what happened before.
func TestPauseForgetsFailures(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, fallback(2, 2, 0))
		w.setBefore("Delete", hang)
		w.setAfter("Create", only(atService("one"), fail))
		p := w.start("a", 1)
		pass(15 * time.Second)
		w.wantCreated("before", "one", "two")
		w.wantCalls("its machine is still being deleted", "Delete", 1)
		w.setAfter("Create", nil)
		w.mustReconfigure(p, setMax("one", 0))
		w.mustReconfigure(p, setMax("one", 2))
		p.SetDemand("b", 1)
		pass(0)
		w.wantCreated("after", "one", "two", "one")
	})
}

// The failure also decides which runner set gets the last place for its min.
func TestPauseForgetsFailureOfSet(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, shared(1, RunnerSet{Min: 1}, RunnerSet{Min: 1}))
		w.setBefore("Create", only(ofSet("ci/other"), refuse))
		p := w.start()
		pass(time.Minute)
		w.wantAtMost("before", "ci/other", "Create", 1)
		w.setBefore("Create", nil)
		w.mustReconfigure(p, setMax("one", 0))
		pass(time.Minute)
		w.want("while it is paused")
		w.mustReconfigure(p, setMax("one", 1))
		pass(time.Minute)
		if got := w.lastCall("Create").set; got != "ci/other" {
			t.Errorf("the last place went to %s, want ci/other, which comes first without a failure", got)
		}
	})
}

func TestAllPaused(t *testing.T) {
	bubble(t, "waits without holding up others", func(t *testing.T) {
		w := newWorld(t, fallback(0, 1, 0))
		setRunnerSet("set", RunnerSet{Targets: on("one")})(&w.cfg)
		setRunnerSet("other", RunnerSet{Targets: on("one", "two")})(&w.cfg)
		p := w.start()
		pass(time.Minute)
		p.wantLogged(t, "without a job", 0, jobsWait)
		p.SetDemand("a", 1)
		p.SetDemand("other:b", 1)
		pass(time.Minute)
		w.want("the other set", "other:b")
		w.takeJob("other:b")

		p.SetDemand("other:c", 1)
		pass(time.Hour)
		p.SetDemand("a", 0)
		pass(time.Hour)
		p.SetDemand("a", 1)
		w.mustReconfigure(p, func(*Config) {})
		pass(time.Hour)
		p.wantLogged(t, "after hours", 1, jobsWait)
		p.wantLogged(t, "after hours", 1, "level=WARN", jobsWait, "jobs=ci", "runner_set=set")
	})

	bubble(t, "keeps its place until the maximum is raised", func(t *testing.T) {
		w := newWorld(t, shared(0, RunnerSet{}, RunnerSet{}))
		p := w.start("a", 1)
		pass(time.Hour)
		p.SetDemand("other:b", 1)
		pass(time.Hour)
		w.mustReconfigure(p, setMax("one", 1))
		pass(time.Minute)
		w.want("the first queue", "a")
		p.wantLogged(t, "before", 1, jobsWait, "runner_set=set")
		p.SetDemand("c", 1)
		w.mustReconfigure(p, setMax("one", 0))
		pass(time.Minute)
		p.wantLogged(t, "paused again", 2, jobsWait, "runner_set=set")
	})

	bubble(t, "keeps its place after a moment without a job", func(t *testing.T) {
		w := newWorld(t, shared(0, RunnerSet{}, RunnerSet{}))
		p := w.start("a", 1, "other:b", 1)
		pass(5 * time.Second)
		p.SetDemand("a", 0)
		pass(200 * time.Millisecond)
		p.SetDemand("a", 1)
		pass(5 * time.Second)
		w.mustReconfigure(p, setMax("one", 1))
		w.wantTurns(p, map[string]int{"a": 1, "other:b": 1}, "", "a", "other:b")
	})

	bubble(t, "no warning for a job that is gone", func(t *testing.T) {
		w := newWorld(t, single(0, 0))
		p := w.start("a", 1, "a", 0)
		pass(5 * time.Minute)
		p.wantLogged(t, "no job waits", 0, jobsWait)
		p.SetDemand("a", 1)
		pass(0)
		p.wantLogged(t, "a job waits", 1, jobsWait)
	})

	bubble(t, "the job has a machine already", func(t *testing.T) {
		w := newWorld(t, single(0, 0))
		w.add("busy", withRunner("a", true))
		list, listed := hold()
		check, checked := hold()
		w.setAfter("List", list)
		w.setAfter("Check", check)
		p := w.start("a", 1)
		pass(5 * time.Second)
		listed()
		pass(5 * time.Second)
		checked()
		pass(time.Hour)
		w.want("the job goes on", "a")
		p.wantLogged(t, "no job waits", 0, jobsWait)
	})

	bubble(t, "a maximum, and no list", func(t *testing.T) {
		w := newWorld(t, single(0, 0))
		setRunnerSet("set", RunnerSet{Max: 1, Targets: on("one")})(&w.cfg)
		w.setBefore("List", fail)
		p := w.start("a", 1)
		pass(time.Hour)
		p.wantLogged(t, "the lists fail", 1, jobsWait)
	})
}

// What is paused may have machines of the set.
func TestPauseWithMaximumOfSet(t *testing.T) {
	bubble(t, "never listed", func(t *testing.T) {
		w := newWorld(t, fallback(0, 1, 1))
		w.setBefore("List", only(atService("one"), fail))
		p := w.start("a", 1)
		pass(time.Hour)
		w.wantCreated("the set may be full")
		w.mustReconfigure(p, setRunnerSet("set", RunnerSet{Max: 1, Targets: on("two")}))
		pass(0)
		w.wantCreated("without the target", "two")
	})

	bubble(t, "listed before", func(t *testing.T) {
		w := newWorld(t, fallback(1, 1, 1))
		p := w.start()
		pass(time.Minute)
		w.setBefore("List", only(atService("one"), fail))
		w.mustReconfigure(p, setMax("one", 0))
		pass(time.Hour)
		p.SetDemand("a", 1)
		pass(0)
		w.wantCreated("it is known to be empty", "two")
	})
}

func TestPausedIsEmpty(t *testing.T) {
	bubble(t, "once for each pause", func(t *testing.T) {
		w := newWorld(t, fallback(1, 1, 0))
		p := w.start()
		pass(time.Hour)
		w.mustReconfigure(p, setMax("one", 0))
		pass(5 * time.Minute)
		w.mustReconfigure(p, func(*Config) {})
		pass(5*time.Minute - time.Second)
		p.wantLogged(t, "a machine may still appear", 0, isEmpty)
		pass(10 * time.Second)
		p.wantLogged(t, "after ready_timeout", 1, isEmpty, "compute=one")
		w.mustReconfigure(p, func(*Config) {})
		pass(time.Hour)
		p.wantLogged(t, "still paused", 1, isEmpty)

		w.mustReconfigure(p, setMax("one", 1))
		w.mustReconfigure(p, setMax("one", 0))
		pass(10*time.Minute - time.Second)
		p.wantLogged(t, "the time starts again", 1, isEmpty)
		pass(10 * time.Second)
		p.wantLogged(t, "paused again", 2, isEmpty)
	})

	bubble(t, "with machines of an earlier process", func(t *testing.T) {
		w := newWorld(t, fallback(0, 1, 0))
		w.add("unused", nil)
		w.add("busy", withRunner("a", true))
		p := w.start("a", 1)
		pass(time.Hour)
		w.want("only the job goes on", "a")
		p.wantLogged(t, "with a job", 0, isEmpty)
		p.SetDemand("a", 0)
		w.finish(w.named("busy"))
		pass(20 * time.Second)
		w.want("after the job")
		p.wantLogged(t, "after the job", 1, isEmpty)
		w.wantCreated("nothing new")
	})
}

func TestRemovePaused(t *testing.T) {
	remove := func(cfg *Config) {
		delete(cfg.Compute, "one")
		setRunnerSet("set", RunnerSet{Targets: on("two")})(cfg)
	}
	for name, tt := range map[string]struct {
		wait time.Duration // after the pause
		late func(w *world)
		// warnings is how many there are at once, and forgotten is when the config is.
		warnings  int
		forgotten time.Duration
	}{
		"empty": {wait: time.Hour},
		"empty, and a machine is late": {
			wait: time.Hour, late: func(w *world) { w.add("late", nil) }, forgotten: 5 * time.Second,
		},
		"too early": {wait: 5 * time.Minute, warnings: 1, forgotten: 10*time.Minute + 5*time.Second},
	} {
		bubble(t, name, func(t *testing.T) {
			w := newWorld(t, fallback(1, 1, 0))
			p := w.start()
			w.mustReconfigure(p, setMax("one", 0))
			pass(tt.wait + 5*time.Second) // The next list is in 5 seconds.
			if tt.late != nil {
				tt.late(w)
			}
			w.mustReconfigure(p, remove)
			p.wantLogged(t, "at once", tt.warnings, "level=WARN", "if the config is back")
			if tt.forgotten > 0 {
				pass(tt.forgotten - time.Second)
				p.wantLogged(t, "before", 0, isGone)
				pass(time.Second)
			}
			pass(0)
			w.want("nothing is left")
			p.wantLogged(t, "after that", 1, isGone, "compute=one")
			p.stop()
			p.wantLogged(t, "at the end", tt.warnings, "level=WARN")
		})
	}

	// The list in progress does not show it, and would be the last one.
	bubble(t, "a machine appears during a list", func(t *testing.T) {
		w := newWorld(t, fallback(1, 1, 0))
		p := w.start()
		w.mustReconfigure(p, setMax("one", 0))
		pass(time.Hour)
		h, release := hold()
		w.setAfter("List", only(atService("one"), h))
		pass(15 * time.Second) // It began 5 seconds ago.
		w.add("late", nil)
		w.mustReconfigure(p, remove)
		pass(time.Second)
		release()
		pass(0)
		p.wantLogged(t, "after the list from before", 0, isGone)
		pass(30 * time.Second)
		w.want("the machine is deleted")
		p.wantLogged(t, "after that", 1, isGone)
	})

	bubble(t, "raised after it was empty", func(t *testing.T) {
		w := newWorld(t, fallback(1, 1, 0))
		p := w.start()
		w.mustReconfigure(p, setMax("one", 0))
		pass(time.Hour)
		w.mustReconfigure(p, setMax("one", 1))
		w.mustReconfigure(p, remove)
		p.wantLogged(t, "at once", 1, "level=WARN", "if the config is back")
	})

	// It is not empty anymore, whatever the log said.
	bubble(t, "a late machine has a job", func(t *testing.T) {
		w := newWorld(t, fallback(1, 1, 0))
		p := w.start()
		w.mustReconfigure(p, setMax("one", 0))
		pass(time.Hour)
		p.wantLogged(t, "before", 1, isEmpty)
		w.add("late", withRunner("a", true))
		pass(time.Minute)
		w.mustReconfigure(p, remove)
		p.wantLogged(t, "at once", 1, "level=WARN", "if the config is back", "machines=1")
	})
}
