package pool

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jimeh/onejob/internal/compute"
)

func TestNew(t *testing.T) {
	for name, tt := range map[string]struct {
		change func(*Config)
		want   string // part of the error
	}{
		"valid":               {func(*Config) {}, ""},
		"unused config":       {func(c *Config) { c.Compute["unused"] = Compute{Max: 1} }, ""},
		"no runner sets":      {func(c *Config) { c.Jobs = nil }, ""},
		"min on two configs":  {setTo(RunnerSet{Min: 3, Targets: on("one", "two")}), ""},
		"two variants of one": {setTo(RunnerSet{Targets: on("one/a", "one/b")}), ""},

		"min on paused configs": {func(c *Config) {
			c.Compute["one"], c.Compute["two"] = Compute{}, Compute{}
			setTo(RunnerSet{Min: 3, Targets: on("one", "two")})(c)
		}, ""},
		"min on a paused config and another": {func(c *Config) {
			c.Compute["one"] = Compute{}
			setTo(RunnerSet{Min: 3, Targets: on("one", "two")})(c)
		}, ""},
		"min above max, on a paused config": {func(c *Config) {
			c.Compute["one"] = Compute{}
			setTo(RunnerSet{Min: 2, Max: 1, Targets: on("one", "two")})(c)
		}, "min is 2"},
		"min above configs, and another one is paused": {func(c *Config) {
			c.Compute["two"] = Compute{}
			setTo(RunnerSet{Min: 2, Targets: on("one")})(c)
		}, "min is 2"},

		"negative max of a config": {func(c *Config) { c.Compute["one"] = Compute{Max: -1} }, "max is -1"},
		"negative max":             {setTo(RunnerSet{Max: -1, Targets: on("one")}), "max is -1"},
		"negative min":             {setTo(RunnerSet{Min: -1, Targets: on("one")}), "min is -1"},
		"min above max":            {setTo(RunnerSet{Min: 2, Max: 1, Targets: on("one", "two")}), "min is 2"},
		"min above configs":        {setTo(RunnerSet{Min: 2, Targets: on("one/a", "one/b")}), "min is 2"},
		"no target":                {setTo(RunnerSet{}), "no target"},
		"unknown target":           {setTo(RunnerSet{Targets: on("three")}), `no compute config "three"`},
		"no variant":               {setTo(RunnerSet{Targets: []Target{{Compute: "one"}}}), "no variant"},
		"repeated target":          {setTo(RunnerSet{Targets: on("one", "two", "one")}), "one/small is repeated"},

		"config without a name": {func(c *Config) { c.Compute[""] = Compute{Max: 1} }, "name is empty"},
		"provider without a name": {
			func(c *Config) { c.Jobs[""] = Jobs{} }, "name is empty",
		},
		"NUL in the name of a set": {func(c *Config) {
			c.Jobs = ci(map[string]RunnerSet{"a\x00b": {Targets: on("one")}})
		}, "NUL"},
		"configs with the same tag": {func(c *Config) {
			c.Compute["x388339"], c.Compute["x1752642"] = Compute{Max: 1}, Compute{Max: 1}
		}, `from those of "x1752642"`},
		"sets with the same tag": {func(c *Config) {
			c.Jobs = ci(map[string]RunnerSet{
				"x1491153": {Targets: on("one")}, "x1646618": {Targets: on("one")},
			})
		}, `from those of "x1491153" of "ci"`},

		"negative duration": {func(c *Config) { c.CreateGrace = -1 }, "create grace is negative"},
		"idle for as long as the lifetime": {
			func(c *Config) { c.MaxIdle, c.MaxLifetime = time.Hour, time.Hour }, "max idle",
		},
		"default idle above lifetime": {func(c *Config) { c.MaxLifetime = time.Hour }, "max idle"},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := Config{
				Compute: map[string]Compute{"one": {Max: 1}, "two": {Max: 2}},
				Jobs:    ci(map[string]RunnerSet{"set": {Min: 1, Targets: on("one")}}),
			}
			tt.change(&cfg)
			_, err := New(newWorld(t, cfg).providers(cfg))
			switch {
			case tt.want == "" && err != nil:
				t.Errorf("error = %v, want none", err)
			case tt.want != "" && (err == nil || !strings.Contains(err.Error(), tt.want)):
				t.Errorf("error = %v, want %q", err, tt.want)
			}
		})
	}

	for name, remove := range map[string]func(*Config){
		"compute": func(c *Config) { c.Compute["one"] = Compute{Max: 1} },
		"jobs":    func(c *Config) { c.Jobs["ci"] = Jobs{} },
	} {
		cfg := single(0, 1)
		cfg = newWorld(t, cfg).providers(cfg)
		remove(&cfg)
		if _, err := New(cfg); err == nil || !strings.Contains(err.Error(), "provider is missing") {
			t.Errorf("error = %v without a %s provider", err, name)
		}
	}
}

// setTo replaces the only runner set.
func setTo(s RunnerSet) func(*Config) {
	return func(c *Config) { c.Jobs = ci(map[string]RunnerSet{"set": s}) }
}

func TestSize(t *testing.T) {
	t.Run("idle machines and full load", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, single(1, 3))
			p := w.start()
			pass(time.Minute)
			w.want("without jobs", "-")

			p.SetDemand("a", 1)
			pass(0)
			w.want("a job got the idle machine", "a", "-")
			pass(time.Minute)

			p.SetDemand("a", 5)
			pass(2 * time.Minute)
			w.want("at full load", "a", "a", "a")

			for left := 4; left >= 0; left-- {
				job := w.takeJob("a")
				w.finish(job)
				p.SetDemand("a", left)
				pass(2 * time.Minute)
			}
			w.want("after all jobs", "-")
			w.wantCalls("one for each job", "Start", 5)
		})
	})

	t.Run("falling demand", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, single(0, 3))
			create, release := hold()
			w.setBefore("Create", create)
			p := w.start("a", 3)
			pass(5 * time.Second)
			w.wantCalls("concurrent creation", "Create", 3)

			p.SetDemand("a", 1)
			release()
			pass(55 * time.Second)
			w.want("the demand may rise again", "a", "-", "-")
			pass(10 * time.Second)
			w.want("it did not", "a")
		})
	})

	t.Run("creation fails", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, single(0, 5))
			w.setBefore("Create", fail)
			p := w.start("a", 2)
			for range 10 {
				pass(10 * time.Second)
				p.SetDemand("a", 2)
			}
			w.wantCalls("within the grace", "Create", 2)
			w.setBefore("Create", nil)
			pass(time.Minute)
			w.wantCalls("after the grace", "Create", 4)
			pass(time.Minute)
			w.want("after it works again", "a", "a")
		})
	})

	t.Run("creation is refused", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, single(0, 5))
			w.setBefore("Create", refuse)
			w.start("a", 1)
			pass(2*time.Minute - time.Second)
			w.wantCalls("within the grace", "Create", 1)
			w.setBefore("Create", nil)
			pass(time.Minute)
			w.want("after the grace", "a")
		})
	})

	t.Run("failed creation made a machine", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, single(0, 1))
			w.setAfter("Create", fail)
			deletion, release := hold()
			w.setBefore("Delete", deletion)
			w.start("a", 1)
			pass(5 * time.Second)
			w.setAfter("Create", nil)
			w.want("before it is listed", "-")
			pass(30 * time.Second)
			w.wantCalls("while it still exists", "Create", 1)
			w.wantCalls("while it still exists", "Delete", 1)
			release()
			pass(time.Minute)
			w.wantCalls("within the grace after the failure", "Create", 1)
			pass(2 * time.Minute)
			w.wantCalls("after the grace", "Create", 2)
			w.want("after the grace", "a")
		})
	})
}

func TestBuildFails(t *testing.T) {
	stopNew := func(w *world) hook {
		return func(_ context.Context, c call) error {
			w.mu.Lock()
			v := w.named(c.name)
			w.mu.Unlock()
			w.finish(v)
			return nil
		}
	}

	t.Run("every time", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, single(0, 5))
			w.setAfter("Create", stopNew(w))
			p := w.start("a", 2)
			for range 11 {
				pass(10 * time.Second)
				p.SetDemand("a", 2)
			}
			w.want("within the grace")
			w.wantCalls("within the grace", "Create", 2)
			if got := strings.Count(p.logs.String(), "level=WARN"); got != 2 {
				t.Errorf("%d warnings, want one for each machine", got)
			}
			w.setAfter("Create", nil)
			pass(time.Minute)
			w.wantCalls("after the grace", "Create", 4)
			pass(time.Minute)
			w.want("after it works again", "a", "a")

			// A machine that ran a job is replaced at once.
			w.finish(w.takeJob("a"))
			pass(10 * time.Second)
			w.wantCalls("after a job", "Create", 5)
		})
	})

	t.Run("an older machine works", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, single(1, 2))
			p := w.start()
			pass(time.Minute)
			waiting, release := hold()
			w.setBefore("NewRunner", waiting)
			w.setBefore("Create", refuse)
			p.SetDemand("a", 1)
			pass(10 * time.Second)
			w.wantCalls("the next one is refused", "Create", 2)
			release()
			pass(time.Minute)
			w.want("the older one was started", "a")
			w.wantCalls("within the grace", "Create", 2)
			pass(time.Minute)
			w.wantCalls("after the grace", "Create", 3)
		})
	})

	t.Run("a List began before Delete returned", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, single(0, 1))
			w.setAfter("Create", stopNew(w))
			deletion, releaseDelete := hold()
			w.setBefore("Delete", deletion)
			w.start("a", 1)
			pass(15 * time.Second)
			w.wantCalls("in progress", "Delete", 1)
			list, releaseList := hold()
			w.setAfter("List", list)
			pass(10 * time.Second)
			releaseDelete()
			pass(time.Second)
			releaseList() // It still has the machine.
			pass(90 * time.Second)
			w.wantCalls("it was not found again", "Delete", 1)
			w.wantCalls("within the grace", "Create", 1)
		})
	})

	t.Run("Create fails too, but makes the machine", func(t *testing.T) {
		for name, stopped := range map[string]bool{"stopped": true, "running": false} {
			t.Run(name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					w := newWorld(t, single(0, 5))
					w.setAfter("Create", func(ctx context.Context, c call) error {
						if stopped {
							_ = stopNew(w)(ctx, c)
						}
						return errFake
					})
					w.setBefore("Delete", fail)
					w.start("a", 1)
					pass(time.Minute)
					w.wantCalls("while it cannot be deleted", "Create", 1)
					w.setBefore("Delete", nil)
					pass(50 * time.Second)
					w.want("after its deletion")
					w.wantCalls("within the grace after the failure", "Create", 1)
					pass(8 * time.Minute)
					w.wantCalls("in 10 minutes", "Create", 5)
				})
			})
		}
	})

	t.Run("cannot be deleted", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, single(0, 2))
			w.setAfter("Create", stopNew(w))
			w.setBefore("Delete", fail)
			w.start("a", 1)
			pass(10*time.Minute - time.Second)
			w.wantCalls("while it may still go", "Create", 1)
			w.setAfter("Create", nil)
			pass(time.Minute)
			w.want("it does not hold up the job for good", "-", "a")
		})
	})
}

func TestLine(t *testing.T) {
	t.Run("longest waiting first", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, single(0, 1))
			// All report before the first step, so only the order of the reports
			// can decide.
			p := w.start("c", 3, "a", 1, "b", 1)
			left := map[string]int{"c": 3, "a": 1, "b": 1}
			want := []string{"c", "a", "b", "c", "c"}
			for i, queue := range want {
				pass(time.Minute)
				if got := w.queuesOf("Start"); !slices.Equal(got, want[:i+1]) {
					t.Fatalf("machines went to %q, want %q", got, want[:i+1])
				}
				w.finish(w.takeJob(queue))
				left[queue]--
				p.SetDemand(queue, left[queue])
			}
		})
	})

	t.Run("one queue cannot get runners", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, single(0, 1))
			w.setBefore("NewRunner", func(_ context.Context, c call) error {
				if c.queue == "bad" {
					return errFake
				}
				return nil
			})
			p := w.start("bad", 1)
			pass(bootTime)
			for range 30 {
				pass(time.Second)
				p.SetDemand("other", 0) // An unrelated wake must not repeat the call.
			}
			w.wantCalls("in 30 seconds", "NewRunner", 4)
			p.SetDemand("good", 1)
			pass(10 * time.Second)
			w.want("the machine is still usable", "good")
			w.wantCalls("the machine is still usable", "Create", 1)
		})
	})
}

// A queue keeps its place while a job of it waited at any time in the last minute, because
// the demand can be too low for a moment.
func TestPlaceInLine(t *testing.T) {
	const off = "" // the machine of the queue "busy" powers off
	type change struct {
		at     time.Duration
		queue  string
		demand int
	}
	// "busy" has the only machine when the changes begin. The pool looks at everything at
	// each change, and every 10 seconds.
	for name, tt := range map[string]struct {
		changes []change
		want    []string // who gets the next machines
	}{
		"the first one dips": {[]change{
			{0, "a", 1},
			{time.Second, "b", 1},
			{2 * time.Second, "a", 0},
			{2200 * time.Millisecond, "a", 1},
			{5 * time.Second, "busy", 0},
			{6 * time.Second, off, 0},
		}, []string{"a", "b"}},
		"another job right before the minute is over": {[]change{
			{0, "a", 1},
			{2 * time.Second, "a", 0},
			{40 * time.Second, "b", 1},
			{61 * time.Second, "a", 1},
			{65 * time.Second, "busy", 0},
			{66 * time.Second, off, 0},
		}, []string{"a", "b"}},
		// The pool looks at 60 and at 70 seconds, so nothing has noticed the end of the
		// minute when the job comes.
		"another job right after the minute": {[]change{
			{0, "a", 1},
			{2 * time.Second, "a", 0},
			{40 * time.Second, "b", 1},
			{65 * time.Second, "a", 1},
			{66 * time.Second, "busy", 0},
			{67 * time.Second, off, 0},
		}, []string{"b", "a"}},
		"another job long after the minute": {[]change{
			{0, "a", 1},
			{2 * time.Second, "a", 0},
			{40 * time.Second, "b", 1},
			{95 * time.Second, "a", 1},
			{96 * time.Second, "busy", 0},
			{97 * time.Second, off, 0},
		}, []string{"b", "a"}},
		"another job of a queue that got its machine": {[]change{
			{0, "b", 1},
			{time.Second, "busy", 2},
			{5 * time.Second, "busy", 1},
			{6 * time.Second, off, 0},
		}, []string{"b", "busy"}},
		"its job ends while another one waits": {[]change{
			{0, "busy", 2},
			{time.Second, "b", 1},
			{5 * time.Second, "busy", 1},
			{15 * time.Second, off, 0},
		}, []string{"busy", "b"}},
	} {
		bubble(t, name, func(t *testing.T) {
			w := newWorld(t, single(0, 1))
			p := w.start("busy", 1)
			pass(time.Minute)
			job, began, demand := w.takeJob("busy"), time.Now(), map[string]int{}
			for _, c := range tt.changes {
				pass(c.at - time.Since(began))
				if c.queue == off {
					w.finish(job)
					continue
				}
				p.SetDemand(c.queue, c.demand)
				demand[c.queue] = c.demand
			}
			w.wantTurns(p, demand, "busy", tt.want...)
		})
	}

	// The queue neither holds up the one behind it nor loses its place to one that comes
	// later.
	bubble(t, "a machine is ready during the dip", func(t *testing.T) {
		w := newWorld(t, single(0, 1))
		p := w.start("a", 1, "b", 1)
		pass(25 * time.Second)
		p.SetDemand("a", 0)
		pass(bootTime - 25*time.Second)
		if got := w.queuesOf("Start"); !slices.Equal(got, []string{"b"}) {
			t.Fatalf("machines went to %q, want b at once", got)
		}
		p.SetDemand("c", 1)
		pass(time.Second)
		p.SetDemand("a", 1)
		w.finish(w.takeJob("b"))
		p.SetDemand("b", 0)
		w.wantTurns(p, map[string]int{"a": 1, "c": 1}, "b", "a", "c")
	})

	bubble(t, "a queue that dips all the time", func(t *testing.T) {
		w := newWorld(t, single(0, 1))
		p := w.start("a", 5, "b", 5)
		want := []string{"a", "b", "a", "b", "a", "b"}
		for i := range want {
			for range 20 { // in which the machine boots and its job runs
				pass(2900 * time.Millisecond)
				p.SetDemand("a", 1)
				pass(100 * time.Millisecond)
				p.SetDemand("a", 5)
			}
			if got := w.queuesOf("Start"); !slices.Equal(got, want[:i+1]) {
				t.Fatalf("machines went to %q, want %q", got, want[:i+1])
			}
			w.finish(w.takeJob(want[i]))
		}
	})

	// Both targets fail and then rest until the same look at everything, so only the line
	// decides who tries again first.
	bubble(t, "an attempt fails during the dip", func(t *testing.T) {
		w := newWorld(t, shared(0, RunnerSet{}, RunnerSet{}))
		w.takes = map[string]time.Duration{"Create": time.Second}
		w.setBefore("Create", refuse)
		p := w.start()
		pass(11 * time.Second)
		p.SetDemand("a", 1) // It gets a place, but no attempt while all is paused.
		p.SetDemand("a", 0)
		p.SetDemand("other:b", 1) // Its attempt puts it behind "a".
		w.mustReconfigure(p, setMax("one", 1))
		pass(2 * time.Second)
		p.SetDemand("a", 1)
		pass(500 * time.Millisecond)
		p.SetDemand("a", 0)
		pass(time.Second)
		p.SetDemand("a", 1)
		pass(time.Second)
		if b, a := w.countIn("ci/other", "Create"), w.countIn("ci/set", "Create"); b != 1 || a != 1 {
			t.Fatalf("%d attempts for other:b and %d for a, want one each", b, a)
		}
		w.setBefore("Create", nil)
		w.wantTurns(p, map[string]int{"a": 1, "other:b": 1}, "", "other:b", "a")
	})
}

// Machines that List found turn out to have runners of a queue, maybe several at once and more
// than the compute config may have now. They say nothing about its other jobs.
func TestPlaceWhenMachinesAreFound(t *testing.T) {
	for name, tt := range map[string]struct {
		limit  int // of the compute config at first
		found  int // the machines of "a"
		demand int // of "a" when they are found
		dips   bool
		next   int // the demand of "a" a few seconds later
		want   []string
	}{
		"another job waits":                        {limit: 1, found: 1, demand: 2, next: 2, want: []string{"a", "other:b"}},
		"another job waits, several machines":      {limit: 1, found: 5, demand: 6, next: 6, want: []string{"a", "other:b"}},
		"another job waits while all is paused":    {limit: 0, found: 1, demand: 2, next: 2, want: []string{"a", "other:b"}},
		"several machines while all is paused":     {limit: 0, found: 3, demand: 4, next: 4, want: []string{"a", "other:b"}},
		"during a dip":                             {limit: 1, found: 3, demand: 4, dips: true, next: 4, want: []string{"a", "other:b"}},
		"during a dip while all is paused":         {limit: 0, found: 1, demand: 2, dips: true, next: 2, want: []string{"a", "other:b"}},
		"every job has one, and another one comes": {limit: 1, found: 2, demand: 2, next: 3, want: []string{"other:b", "a"}},
	} {
		bubble(t, name, func(t *testing.T) {
			w := newWorld(t, shared(tt.limit, RunnerSet{}, RunnerSet{}))
			for i := range tt.found {
				w.add(fmt.Sprintf("old-%d", i), withRunner("a", true))
			}
			h, release := hold()
			w.setBefore("Check", h)
			p := w.start("a", tt.demand, "other:b", 1)
			pass(5 * time.Second)
			if tt.dips {
				p.SetDemand("a", 0)
			}
			release()
			pass(time.Second)
			p.SetDemand("a", tt.demand)
			pass(time.Second)
			p.SetDemand("a", tt.next)
			w.mustReconfigure(p, setMax("one", 1))
			pass(20 * time.Second)
			for i := range tt.found {
				w.finish(w.named(fmt.Sprintf("old-%d", i)))
			}
			p.SetDemand("a", tt.next-tt.found)
			w.wantTurns(p, map[string]int{"a": tt.next - tt.found, "other:b": 1}, "", tt.want...)
		})
	}
}

// The pool does not run here, so that it looks at all changes at once.
func TestPlaceWhenCountedAtOnce(t *testing.T) {
	for name, tt := range map[string]struct {
		before, found, after int // the demands of "a", and its machines that are found in between
		want                 []string
	}{
		"others still wait":                {before: 4, found: 3, after: 4, want: []string{"a", "b"}},
		"one job has a machine, one comes": {before: 1, found: 1, after: 2, want: []string{"a", "b"}},
		"all have a machine":               {before: 3, found: 3, after: 3, want: []string{"b"}},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t, single(0, 1))
			pool, err := New(w.providers(w.cfg))
			if err != nil {
				t.Fatal(err)
			}
			p := testPool{Pool: pool}
			p.SetDemand("a", tt.before)
			p.SetDemand("b", 1)
			for range tt.found {
				p.newMachine(compute.Machine{}, assigned, p.services[0], p.sets[0]).queue = "a"
			}
			p.SetDemand("a", tt.after)
			var got []string
			for _, q := range p.inOrder(func(*queue) bool { return true }) {
				got = append(got, q.name)
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("line = %q, want %q", got, tt.want)
			}
		})
	}
}

// wantTurns checks which queues get the next machines, one after another. Each has its job
// until the next one gets a machine. The queue before them is the one that had the last
// machine, or empty.
func (w *world) wantTurns(p testPool, demand map[string]int, before string, queues ...string) {
	w.t.Helper()
	var want []string
	if before != "" {
		want = []string{before}
	}
	for _, queue := range queues {
		want = append(want, queue)
		for end := time.Now().Add(5 * time.Minute); w.count("Start") < len(want) && time.Now().Before(end); {
			pass(time.Second)
		}
		if got := w.queuesOf("Start"); !slices.Equal(got, want) {
			w.t.Fatalf("machines went to %q, want %q", got, want)
		}
		w.finish(w.takeJob(queue))
		demand[queue]--
		p.SetDemand(queue, demand[queue])
	}
}

func TestRestart(t *testing.T) {
	unreachable := func(_ context.Context, c call) error {
		if c.name == "unreachable" {
			return errFake
		}
		return nil
	}

	t.Run("finds machines in every state", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, single(1, 6))
			w.setBefore("Check", unreachable)
			w.add("unused", nil)
			w.add("stopped", func(v *vm) { withRunner("a", false)(v); v.State = compute.StateStopped })
			w.add("busy", withRunner("a", true))
			w.add("waiting", withRunner("a", false))
			w.add("unreachable", withRunner("a", true))
			w.add("booting", func(v *vm) { v.readyAt = time.Now().Add(5 * time.Minute) })
			p := w.start()
			wantDeleted := func(when string, want ...string) {
				t.Helper()
				got := w.namesOf("Delete")
				slices.Sort(got)
				slices.Sort(want)
				if !slices.Equal(got, want) {
					t.Errorf("%s: deleted %q, want %q", when, got, want)
				}
			}

			for range 100 {
				pass(time.Second)
				p.SetDemand("other", 0)
			}
			w.want("a new one is idle, and one still boots", "-", "-", "a", "a")
			wantDeleted("before the last one booted", "stopped", "unused", "waiting")
			w.wantCalls("before a reports", "Create", 1)
			w.wantCalls("each runner that was found is asked once", "RemoveRunner", 2)
			// Three are answered at once, as is the new one. Two are asked again every
			// 10 seconds.
			w.wantCalls("in 100 seconds", "Check", 4+2*11)

			p.SetDemand("a", 1)
			pass(2 * time.Minute)
			w.wantCalls("the job has a machine", "Start", 0)
			w.wantCalls("the job has a machine", "RemoveRunner", 2)
			pass(5 * time.Minute)
			w.want("the last one booted", "-", "a", "a")
			wantDeleted("the last one booted", "stopped", "unused", "waiting", "booting")
			w.wantCalls("the last one booted", "Create", 1)
		})
	})

	t.Run("an unreachable machine does not block a job", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, single(0, 2))
			w.setBefore("Check", unreachable)
			w.add("unreachable", withRunner("b", true))
			p := w.start("a", 2)
			pass(time.Minute)
			w.want("one slot is left", "a", "b")
			if got := p.Capacity("a"); got != 1 {
				t.Errorf("capacity = %d, want 1", got)
			}
		})
	})

	t.Run("an unreachable machine does not count as one to come", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, single(0, 2))
			w.setBefore("Check", unreachable)
			w.add("unreachable", withRunner("b", true))
			w.start("a", 1)
			pass(0)
			w.wantCalls("after the first check", "Create", 1)
			pass(time.Minute)
			w.want("after a minute", "a", "b")
		})
	})

	t.Run("lower maximum, two unused", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, single(0, 1))
			w.add("one", nil)
			w.add("two", nil)
			w.start("a", 2)
			pass(time.Minute)
			w.want("after a minute", "a")
			w.wantCalls("after a minute", "Create", 1)
			w.wantCalls("after a minute", "NewRunner", 1)
		})
	})

	t.Run("lower maximum, three busy", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, single(0, 2))
			for _, queue := range []string{"a", "b", "c"} {
				w.add("busy-"+queue, withRunner(queue, true))
			}
			w.add("unused", nil)
			p := w.start("a", 1, "b", 1, "c", 1, "d", 1)
			full := func(when string, queues ...string) {
				t.Helper()
				pass(time.Minute)
				w.want(when, queues...)
				w.wantCalls(when, "Create", 0)
				w.wantCalls(when, "NewRunner", 0)
			}
			finish := func(queue string) {
				w.finish(w.named("busy-" + queue))
				p.SetDemand(queue, 0)
			}
			full("above the maximum", "a", "b", "c")
			finish("a")
			full("at the maximum", "b", "c")
			finish("b")
			pass(time.Minute)
			w.want("below the maximum", "c", "d")
		})
	})
}

// A machine that an earlier process created may have run a job, whatever it says
// about itself. It must never get a runner.
func TestFoundMachineIsNotReused(t *testing.T) {
	for name, tt := range map[string]struct {
		change func(*vm)
		later  bool     // it is ready after 5 minutes
		asked  []string // the queues that are asked for its runner
	}{
		"never given to a queue": {},
		"ready later": {later: true, change: func(v *vm) {
			v.readyAt = time.Now().Add(5 * time.Minute)
		}},
		"job removed the record": {change: func(v *vm) {
			withRunner("a", true)(v)
			v.record = ""
		}},
		"job removed the record, ready later": {later: true, change: func(v *vm) {
			withRunner("a", true)(v)
			v.record = ""
			v.readyAt = time.Now().Add(5 * time.Minute)
		}},
		"job forged the queue that waits": {asked: []string{"b"}, change: func(v *vm) {
			withRunner("a", true)(v)
			v.record = "b"
		}},
	} {
		for _, limit := range []int{1, 2} {
			t.Run(fmt.Sprintf("%s, max %d", name, limit), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					w := newWorld(t, single(0, limit))
					w.add("found", tt.change)
					w.start("b", 1)
					pass(4 * time.Minute)
					if tt.later {
						w.wantCalls("while it is not ready", "Delete", 0)
						w.wantCalls("while it is not ready", "Start", limit-1)
						pass(2 * time.Minute)
					}
					w.want("the job has a new machine", "b")
					if got := w.namesOf("Delete"); !slices.Equal(got, []string{"found"}) {
						t.Errorf("deleted %q, want only the machine that was found", got)
					}
					if got := w.queuesOf("RemoveRunner"); !slices.Equal(got, tt.asked) {
						t.Errorf("asked %q for its runner, want %q", got, tt.asked)
					}
					created := w.namesOf("Create")
					if len(created) != 1 {
						t.Errorf("created %q, want one machine", created)
					}
					for _, op := range []string{"NewRunner", "Start"} {
						if got := w.namesOf(op); !slices.Equal(got, created) {
							t.Errorf("%s for %q, want only the new machine %q", op, got, created)
						}
					}
				})
			})
		}
	}
}

// TestRestartAsksRunners stops a pool while a runner is, or may be, removed. The
// next one must not rely on that runner, whenever the queue reports its demand.
func TestRestartAsksRunners(t *testing.T) {
	surplus := func(w *world, p testPool) {
		p.SetDemand("a", 0)
		pass(65 * time.Second)
		w.wantCalls("before the restart", "RemoveRunner", 1)
	}
	for name, tt := range map[string]struct {
		stop func(w *world, p testPool)
		kept bool // the machine has a job
	}{
		"removed, but the call failed": {stop: func(w *world, p testPool) {
			w.setAfter("RemoveRunner", fail)
			surplus(w, p)
			p.stop()
			w.setAfter("RemoveRunner", nil)
		}},
		"removed, but not deleted": {stop: func(w *world, p testPool) {
			w.setBefore("Delete", fail)
			surplus(w, p)
			w.wantCalls("before the restart", "Delete", 1)
			p.stop()
			w.setBefore("Delete", nil)
		}},
		"stopped during the removal": {stop: func(w *world, p testPool) {
			removal, release := hold()
			w.setBefore("RemoveRunner", removal)
			surplus(w, p)
			time.AfterFunc(5*time.Second, release)
			p.stop()
			w.wantCalls("before the restart", "Delete", 0)
			w.setBefore("RemoveRunner", nil)
		}},
		"still waiting": {stop: func(_ *world, p testPool) { p.stop() }},
		"has a job": {kept: true, stop: func(w *world, p testPool) {
			w.takeJob("a")
			p.stop()
		}},
	} {
		for when, early := range map[string]bool{"demand known": true, "demand unknown": false} {
			t.Run(name+", "+when, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					w := newWorld(t, single(0, 1))
					p := w.start("a", 1)
					pass(time.Minute)
					first := w.named(w.lastCall("Start").name)
					tt.stop(w, p)

					asked := w.count("RemoveRunner")
					p = w.start()
					if early {
						p.SetDemand("a", 1)
					}
					pass(20 * time.Second)
					w.wantCalls("asked once", "RemoveRunner", asked+1)
					if kept := w.named(first.Name) != nil; kept != tt.kept {
						t.Errorf("machine is kept = %t, want %t", kept, tt.kept)
					}

					p.SetDemand("a", 1)
					pass(time.Hour)
					w.wantCalls("asked once", "RemoveRunner", asked+1)
					w.want("the job has a machine", "a")
					if !tt.kept {
						w.takeJob("a")
					}
				})
			})
		}
	}

	t.Run("runner may not have started", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, single(0, 1))
			w.setAfter("Start", func(_ context.Context, c call) error {
				w.mu.Lock()
				defer w.mu.Unlock()
				w.named(c.name).runner = false
				return errFake
			})
			w.setBefore("RemoveRunner", fail)
			p := w.start("a", 1)
			pass(time.Minute)
			w.wantCalls("before the restart", "Start", 1)
			p.stop()
			w.setAfter("Start", nil)
			w.setBefore("RemoveRunner", nil)
			w.start("a", 1)
			pass(time.Minute)
			w.wantCalls("on another machine", "Start", 2)
			w.takeJob("a")
		})
	})
}

// No queue may get a machine, and none may be created for it, while its job may
// already run on a machine that was not checked yet.
func TestWaitsForChecks(t *testing.T) {
	for _, slow := range []string{"busy", "unused"} {
		t.Run(slow+" machine answers last", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := newWorld(t, single(0, 3))
				w.add("unused", nil)
				w.add("busy", withRunner("a", true))
				w.setBefore("Check", func(_ context.Context, c call) error {
					if c.name == slow {
						time.Sleep(30 * time.Second)
					}
					return nil
				})
				w.start("a", 1)
				pass(5 * time.Minute)
				w.wantCalls("the job runs already", "Create", 0)
				w.wantCalls("the job runs already", "Start", 0)
				w.want("the job runs already", "a")
			})
		})
	}

	unreachable := func(ctx context.Context, c call) error {
		if c.name == "unreachable" {
			return hang(ctx, c)
		}
		return nil
	}

	t.Run("no answer", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, single(0, 2))
			w.add("unreachable", withRunner("b", true))
			w.setBefore("Check", unreachable)
			w.start("a", 1)
			pass(time.Minute - time.Second)
			w.wantCalls("before the call times out", "Create", 0)
			pass(time.Second)
			w.wantCalls("after it", "Create", 1)
			pass(time.Minute)
			w.want("later checks hold nothing up", "a", "b")
		})
	})

	// The provider lists a machine only once the pool has an idle one.
	t.Run("idle machine, busy one answers late", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, single(1, 2))
			p := w.start()
			pass(time.Minute)
			w.setBefore("Check", func(context.Context, call) error {
				time.Sleep(30 * time.Second)
				return nil
			})
			w.add("busy", withRunner("a", true))
			pass(15 * time.Second)
			w.wantCalls("the new machine and the busy one", "Check", 2)
			p.SetDemand("a", 1)
			pass(5 * time.Minute)
			w.wantCalls("the job runs already", "Start", 0)
			w.want("the job runs already", "a", "-")
		})
	})

	t.Run("idle machine, no answer", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, single(1, 2))
			w.setBefore("Check", unreachable)
			p := w.start()
			pass(time.Minute)
			w.add("unreachable", withRunner("b", true))
			pass(15 * time.Second) // The check began after 10.
			p.SetDemand("a", 1)
			pass(54 * time.Second)
			w.wantCalls("before the call times out", "Start", 0)
			pass(time.Second)
			w.wantCalls("after it", "Start", 1)
			pass(5 * time.Minute)
			w.want("later checks hold nothing up", "a", "b")
		})
	})

	t.Run("new machine", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, single(2, 2))
			hanging := ""
			w.setBefore("Check", func(ctx context.Context, c call) error {
				w.mu.Lock()
				hanging = cmp.Or(hanging, c.name)
				hangs := c.name == hanging
				w.mu.Unlock()
				if hangs {
					return hang(ctx, c)
				}
				return nil
			})
			p := w.start()
			pass(35 * time.Second)
			w.wantCalls("both are checked", "Check", 2)
			p.SetDemand("a", 1)
			pass(0)
			w.wantCalls("it has no job", "Start", 1)
		})
	})
}

func TestRetire(t *testing.T) {
	t.Run("canceled job", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, single(0, 1))
			p := w.start("a", 1)
			pass(time.Minute)
			p.SetDemand("b", 1)

			p.SetDemand("a", 0)
			pass(50 * time.Second)
			p.SetDemand("a", 1)
			pass(20 * time.Second)
			w.wantCalls("after a short dip", "RemoveRunner", 0)

			p.SetDemand("a", 0)
			pass(3 * time.Minute)
			w.want("after a longer one", "b")
		})
	})

	t.Run("runner took a job", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, single(0, 1))
			p := w.start("a", 1)
			pass(time.Minute)
			w.takeJob("a")
			p.SetDemand("a", 0)
			for range 120 {
				pass(time.Second)
				p.SetDemand("other", 0)
			}
			w.want("it keeps its job", "a")
			w.wantCalls("once per interval in the second minute", "RemoveRunner", 7)
		})
	})

	t.Run("busy runners do not shield an idle one", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, single(0, 3))
			// The first runner may be asked again before the last one had its turn.
			w.setBefore("RemoveRunner", func(context.Context, call) error {
				time.Sleep(12 * time.Second)
				return nil
			})
			p := w.start()
			var busy []string
			for range 2 {
				p.SetDemand("a", len(busy)+1)
				pass(time.Minute)
				busy = append(busy, w.takeJob("a").Name)
			}
			p.SetDemand("a", 3)
			pass(time.Minute)
			idle := w.lastCall("Start").name

			p.SetDemand("a", 2)
			pass(3 * time.Minute)
			w.want("after 3 minutes", "a", "a")
			if got, want := w.namesOf("RemoveRunner"), append(busy, idle); !slices.Equal(got, want) {
				t.Errorf("asked about %q, want %q", got, want)
			}
		})
	})

	t.Run("unknown outcome for a surplus of one", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, single(0, 2))
			w.setAfter("RemoveRunner", fail) // The runner is removed all the same.
			p := w.start("a", 2)
			pass(time.Minute)
			p.SetDemand("a", 1)
			for range 90 {
				pass(time.Second)
				p.SetDemand("other", 0)
			}
			asked := w.namesOf("RemoveRunner")
			if len(asked) < 2 || len(slices.Compact(asked)) != 1 {
				t.Errorf("asked about %q, want the same one several times", asked)
			}
			w.takeJob("a") // The other runner is still there.
		})
	})

	t.Run("one at a time for a surplus of one", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, single(0, 2))
			removal, release := hold()
			w.setBefore("RemoveRunner", removal)
			p := w.start("a", 2)
			pass(time.Minute)
			p.SetDemand("a", 1)
			for range 90 {
				pass(time.Second)
				p.SetDemand("other", 0)
			}
			w.wantCalls("while the call hangs", "RemoveRunner", 1)
			release()
			pass(2 * time.Minute)
			w.wantCalls("after it", "RemoveRunner", 1)
			w.want("after it", "a")
		})
	})

	t.Run("unknown outcome", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, single(0, 1))
			w.setAfter("RemoveRunner", fail) // The runner is removed all the same.
			p := w.start("a", 1)
			pass(time.Minute)
			p.SetDemand("a", 0)
			pass(65 * time.Second)
			w.wantCalls("after the surplus lasted", "RemoveRunner", 1)

			p.SetDemand("a", 1)
			pass(30 * time.Second)
			w.wantCalls("despite the new job", "RemoveRunner", 4)
			w.wantCalls("without an answer", "Delete", 0)
			w.setAfter("RemoveRunner", nil)
			pass(time.Minute)
			w.want("the job got a new machine", "a")
			w.wantCalls("the job got a new machine", "Start", 2)
		})
	})
}

func TestStartFails(t *testing.T) {
	for name, set := range map[string]func(*world, hook){
		"before the runner started": func(w *world, h hook) { w.setBefore("Start", h) },
		"after the runner started":  func(w *world, h hook) { w.setAfter("Start", h) },
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := newWorld(t, single(0, 1))
				set(w, fail)
				w.setBefore("RemoveRunner", fail)
				w.start("a", 1)
				pass(bootTime)
				first := w.lastCall("Start").name
				pass(35 * time.Second)
				set(w, nil)
				w.wantCalls("asked every interval", "RemoveRunner", 3)
				w.wantCalls("without an answer", "Delete", 0)
				w.setBefore("RemoveRunner", nil)
				pass(time.Minute)
				w.want("on another machine", "a")
				w.wantCalls("on another machine", "Start", 2)
				if w.named(first) != nil {
					t.Error("the first machine still exists")
				}
			})
		})
	}

	for name, tt := range map[string]struct {
		age   time.Duration
		stops bool
	}{
		"machine stops while the runner is prepared":        {age: time.Hour, stops: true},
		"machine gets too old while the runner is prepared": {age: 4*time.Hour - 20*time.Second},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := newWorld(t, single(1, 1))
				h, release := hold()
				w.setBefore("NewRunner", h)
				p := w.start()
				pass(tt.age)
				p.SetDemand("a", 1)
				pass(5 * time.Second)
				w.wantCalls("in progress", "NewRunner", 1)
				if tt.stops {
					w.finish(w.named(w.lastCall("NewRunner").name))
				}
				pass(20 * time.Second)
				release()
				pass(5 * time.Second)
				w.wantCalls("the machine is not used", "Start", 0)
				w.wantCalls("the machine is not used", "Delete", 1)
				pass(time.Minute)
				w.want("a new one replaces it", "a")
				w.wantCalls("a new one replaces it", "Start", 1)
			})
		})
	}

	t.Run("runner has a job", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, single(0, 1))
			w.setAfter("Start", fail)
			w.start("a", 1)
			pass(bootTime + 5*time.Second)
			w.takeJob("a")
			pass(time.Hour)
			w.want("it is kept", "a")
			w.wantCalls("the answer settles it", "RemoveRunner", 1)
		})
	})
}

func TestList(t *testing.T) {
	t.Run("began before Create returned", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			cfg := single(0, 1)
			cfg.CreateGrace = 5 * time.Second
			w := newWorld(t, cfg)
			creation, releaseCreate := hold()
			w.setBefore("Create", creation)
			w.start("a", 1)
			pass(9 * time.Second)
			list, releaseList := hold()
			w.setAfter("List", list)
			pass(2 * time.Second)
			releaseCreate() // The List in progress does not have the machine.
			pass(20 * time.Second)
			releaseList() // More than the grace passed, but only after the List began.
			pass(time.Minute)
			w.want("the machine was not forgotten", "a")
			w.wantCalls("the machine was not forgotten", "Create", 1)
		})
	})

	t.Run("began before Delete returned", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, single(0, 1))
			p := w.start("a", 1)
			pass(bootTime + 5*time.Second)
			w.finish(w.takeJob("a"))
			p.SetDemand("a", 0)
			deletion, releaseDelete := hold()
			w.setBefore("Delete", deletion)
			pass(10 * time.Second)
			list, releaseList := hold()
			w.setAfter("List", list)
			pass(10 * time.Second)
			releaseDelete()
			pass(time.Second)
			releaseList()
			pass(time.Minute)
			w.wantCalls("it was not found again", "Delete", 1)
		})
	})

	t.Run("fails", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, single(0, 1))
			w.add("busy", withRunner("a", true))
			w.setBefore("List", fail)
			p := w.start("a", 1)
			pass(time.Minute)
			w.wantCalls("before the first List", "Create", 0)
			w.wantCalls("before the first List", "Start", 0)
			if got := p.Capacity("a"); got != 0 {
				t.Errorf("capacity = %d before the first List, want 0", got)
			}
			w.setBefore("List", nil)
			pass(10 * time.Second)
			w.want("after it", "a")
			w.wantCalls("after it", "Create", 0)
			w.setBefore("List", fail)
			pass(5 * time.Minute)
			if got := p.Capacity("b"); got != 0 {
				t.Errorf("capacity = %d, want 0 because the machine still counts", got)
			}
		})
	})

	t.Run("machine disappears", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, single(0, 2))
			w.add("busy", withRunner("a", true))
			w.start("a", 1)
			pass(5 * time.Second)
			w.setHidden("busy", true)
			pass(10 * time.Second)
			w.wantCalls("another one replaces it", "Create", 1)
		})
	})

	t.Run("machine disappears while its runner is started", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			cfg := single(0, 1)
			cfg.CreateGrace = 5 * time.Second
			w := newWorld(t, cfg)
			h, release := hold()
			w.setBefore("Start", h)
			w.start("a", 1)
			pass(bootTime + 5*time.Second)
			name := w.lastCall("Start").name
			w.setHidden(name, true)
			pass(10 * time.Second)
			w.setHidden(name, false)
			pass(10 * time.Second)
			release()
			pass(time.Minute)
			w.want("it was not forgotten", "a")
			w.wantCalls("it was not forgotten", "Start", 1)
			w.wantCalls("it was not forgotten", "Create", 1)
		})
	})

	t.Run("does not have a busy machine for a while", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, single(1, 1))
			p := w.start()
			pass(time.Minute)
			w.setBefore("Check", func(context.Context, call) error {
				time.Sleep(10 * time.Second)
				return nil
			})
			w.add("busy", withRunner("b", true))
			pass(15 * time.Second)
			p.SetDemand("a", 1)
			p.SetDemand("b", 1)
			pass(time.Minute)
			w.wantCalls("while the job runs", "NewRunner", 0)
			w.want("while the job runs", "b")
			w.finish(w.named("busy"))
			p.SetDemand("b", 0)
			pass(time.Minute)
			w.want("after the job", "a")
		})
	})
}

func TestDeleteFails(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, single(0, 1))
		w.add("stopped", func(v *vm) { v.State = compute.StateStopped })
		w.setBefore("Delete", fail)
		p := w.start("a", 1)
		for range 60 {
			pass(time.Second)
			p.SetDemand("other", 0)
		}
		w.wantCalls("in a minute", "Delete", 7)
		w.wantCalls("while the machine exists", "Create", 0)
		w.setBefore("Delete", nil)
		pass(time.Minute)
		w.want("after it works again", "a")
	})
}

func TestAge(t *testing.T) {
	t.Run("maximum lifetime", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, single(0, 2))
			w.setBefore("Check", func(_ context.Context, c call) error {
				if c.name == "unreachable" {
					return errFake
				}
				return nil
			})
			w.add("busy", withRunner("a", true)) // An hour old.
			w.add("unreachable", withRunner("a", true))
			w.start("a", 2)
			pass(11*time.Hour - time.Second)
			w.want("just before", "a", "a")
			w.wantCalls("just before", "Delete", 0)
			pass(time.Second)
			w.wantCalls("at the limit", "Delete", 2)
		})
	})

	t.Run("maximum idle time", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, single(1, 1))
			w.start()
			pass(4*time.Hour - time.Second)
			w.wantCalls("just before", "Delete", 0)
			pass(time.Minute)
			w.wantCalls("after it", "Delete", 1)
			w.want("a new one replaces it", "-")
		})
	})

	t.Run("not ready in time", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, single(0, 1))
			w.setBefore("Check", fail)
			p := w.start("a", 1)
			pass(10*time.Minute - time.Second)
			w.wantCalls("just before", "Delete", 0)
			pass(time.Second)
			w.wantCalls("at the limit", "Delete", 1)
			if !strings.Contains(p.logs.String(), `level=WARN msg="machine was never ready"`) {
				t.Error("the timeout was not logged as a warning")
			}
			w.setBefore("Check", nil)
			pass(time.Minute)
			w.want("a new one replaces it", "a")
		})
	})

	t.Run("unknown age", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, single(0, 1))
			w.add("busy", func(v *vm) { withRunner("a", true)(v); v.CreatedAt = time.Time{} })
			w.start("a", 1)
			pass(12*time.Hour - time.Second)
			w.wantCalls("counted from when it was found", "Delete", 0)
			pass(time.Second)
			w.wantCalls("12 hours later", "Delete", 1)
		})
	})
}

// Neither the CI system nor a shutdown may wait for a call that hangs, or cut it
// in half.
func TestCallsInProgress(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, single(0, 3))
		h, release := hold()
		w.setBefore("Start", h)
		p := w.start("a", 1)
		pass(bootTime - 5*time.Second)
		w.setBefore("Create", h)
		p.SetDemand("b", 1)
		pass(10 * time.Second)
		w.wantCalls("one returned, one in progress", "Create", 2)
		w.wantCalls("in progress", "Start", 1)

		p.SetDemand("a", 1) // Would hang if a call held the lock.
		if got := p.Capacity("b"); got != 2 {
			t.Errorf("capacity = %d, want 2", got)
		}

		stopped := make(chan struct{})
		go func() {
			defer close(stopped)
			p.stop()
		}()
		pass(5 * time.Second)
		select {
		case <-stopped:
			t.Error("Run returned before the calls ended")
		default:
		}
		before := len(w.calls)
		release()
		<-stopped
		w.want("both calls took effect", "a", "-")
		if got := len(w.calls); got != before {
			t.Errorf("%d calls began after the shutdown", got-before)
		}
	})
}
