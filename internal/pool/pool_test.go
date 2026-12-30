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

func TestNew(t *testing.T) {
	w := newWorld(t, Config{})
	for name, tt := range map[string]struct {
		cfg  Config
		want string // part of the error
	}{
		"valid":             {Config{Min: 1, Max: 1}, ""},
		"no max":            {Config{}, "max is 0"},
		"negative min":      {Config{Min: -1, Max: 1}, "min is -1"},
		"min above max":     {Config{Min: 2, Max: 1}, "min is 2"},
		"negative duration": {Config{Max: 1, CreateGrace: -1}, "create grace is negative"},
		"idle for as long as the lifetime": {
			Config{Max: 1, MaxIdle: time.Hour, MaxLifetime: time.Hour}, "max idle",
		},
		"default idle above lifetime": {Config{Max: 1, MaxLifetime: time.Hour}, "max idle"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := New(tt.cfg, w, w, w)
			switch {
			case tt.want == "" && err != nil:
				t.Errorf("error = %v, want none", err)
			case tt.want != "" && (err == nil || !strings.Contains(err.Error(), tt.want)):
				t.Errorf("error = %v, want %q", err, tt.want)
			}
		})
	}
	if _, err := New(Config{Max: 1}, w, nil, w); err == nil {
		t.Error("no error without a jobs provider")
	}
}

func TestSize(t *testing.T) {
	t.Run("idle machines and full load", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, Config{Min: 1, Max: 3, UserData: "#cloud-config"})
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
			w := newWorld(t, Config{Max: 3})
			create, release := hold()
			w.setBefore("Create", create)
			p := w.start("a", 3)
			pass(5 * time.Second)
			w.wantCalls("concurrent creation", "Create", 3)

			p.SetDemand("a", 1)
			release()
			pass(5 * time.Second)
			w.want("while they boot", "-")
			p.SetDemand("a", 0)
			pass(0)
			w.want("without demand")
		})
	})

	t.Run("creation fails", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, Config{Max: 5})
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

	t.Run("failed creation made a machine", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, Config{Max: 1})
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
			w.wantCalls("after it was deleted", "Create", 2)
			w.want("after it was deleted", "a")
		})
	})
}

func TestLine(t *testing.T) {
	t.Run("longest waiting first", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, Config{Max: 1})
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
			w := newWorld(t, Config{Max: 1})
			w.add("idle", nil)
			w.setBefore("NewRunner", func(_ context.Context, c call) error {
				if c.queue == "bad" {
					return errFake
				}
				return nil
			})
			p := w.start("bad", 1)
			for range 30 {
				pass(time.Second)
				p.SetDemand("other", 0) // An unrelated wake must not repeat the call.
			}
			w.wantCalls("in 30 seconds", "NewRunner", 4)
			p.SetDemand("good", 1)
			pass(10 * time.Second)
			w.want("the machine is still usable", "good")
			w.wantCalls("the machine is still usable", "Create", 0)
		})
	})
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
			w := newWorld(t, Config{Min: 1, Max: 6})
			w.setBefore("Check", unreachable)
			w.add("idle", nil)
			w.add("stopped", func(v *vm) { withRunner("a", false)(v); v.State = compute.StateStopped })
			w.add("busy", withRunner("a", true))
			w.add("waiting", withRunner("a", false))
			w.add("unreachable", withRunner("a", true))
			w.add("booting", func(v *vm) { v.readyAt = time.Now().Add(5 * time.Minute) })
			p := w.start()

			for range 100 {
				pass(time.Second)
				p.SetDemand("other", 0)
			}
			w.want("before a reports", "-", "-", "a", "a", "a")
			w.wantCalls("before a reports", "Create", 0)
			w.wantCalls("before a reports", "RemoveRunner", 0)
			// Three are answered at once, and two are asked again every 10 seconds.
			w.wantCalls("in 100 seconds", "Check", 3+2*11)

			p.SetDemand("a", 2)
			pass(2 * time.Minute)
			w.wantCalls("both jobs have a machine", "Start", 0)
			w.wantCalls("both jobs have a machine", "RemoveRunner", 0)
			pass(5 * time.Minute)
			w.want("the last one booted, and one idle is enough", "-", "a", "a", "a")
		})
	})

	t.Run("an unreachable machine does not block a job", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, Config{Max: 2})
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

	t.Run("a slot is needed, but only an unreachable machine exists", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, Config{Max: 2})
			w.setBefore("Check", unreachable)
			w.add("unreachable", withRunner("b", true))
			w.start("a", 1)
			pass(9 * time.Minute)
			w.wantCalls("it may turn out to be idle", "Create", 0)
			pass(2 * time.Minute)
			w.want("later", "a", "b")
		})
	})

	t.Run("lower maximum, two idle", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, Config{Max: 1})
			w.add("one", nil)
			w.add("two", nil)
			w.start("a", 2)
			pass(time.Minute)
			w.want("after a minute", "a")
			w.wantCalls("after a minute", "NewRunner", 1)
		})
	})

	t.Run("lower maximum, one busy", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, Config{Max: 1})
			w.add("busy", withRunner("a", true))
			w.add("idle", nil)
			w.start("a", 1, "b", 1)
			pass(time.Minute)
			w.want("after a minute", "a")
			w.wantCalls("after a minute", "NewRunner", 0)
		})
	})
}

func TestRetire(t *testing.T) {
	t.Run("canceled job", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, Config{Max: 1})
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
			w := newWorld(t, Config{Max: 1})
			w.add("busy", withRunner("a", true))
			p := w.start("a", 0)
			for range 120 {
				pass(time.Second)
				p.SetDemand("other", 0)
			}
			w.want("it keeps its job", "a")
			w.wantCalls("once per interval in the second minute", "RemoveRunner", 7)
		})
	})

	t.Run("busy runner does not shield an idle one", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, Config{Max: 2})
			busy := w.add("busy", withRunner("a", true))
			w.add("waiting", withRunner("a", false))
			w.start("a", 1)
			pass(2 * time.Minute)
			w.want("after 2 minutes", "a")
			if w.named(busy.Name) == nil {
				t.Error("the busy machine is gone")
			}
		})
	})

	t.Run("one at a time for a surplus of one", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, Config{Max: 2})
			w.add("one", withRunner("a", false))
			w.add("two", withRunner("a", false))
			removal, release := hold()
			w.setBefore("RemoveRunner", removal)
			p := w.start("a", 1)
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
			w := newWorld(t, Config{Max: 1})
			w.add("waiting", withRunner("a", false))
			w.setAfter("RemoveRunner", fail) // The runner is removed all the same.
			p := w.start("a", 0)
			pass(65 * time.Second)
			w.wantCalls("after the surplus lasted", "RemoveRunner", 1)

			p.SetDemand("a", 1)
			pass(30 * time.Second)
			w.wantCalls("despite the new job", "RemoveRunner", 4)
			w.wantCalls("without an answer", "Delete", 0)
			w.setAfter("RemoveRunner", nil)
			pass(time.Minute)
			w.want("the job got a new machine", "a")
			w.wantCalls("the job got a new machine", "Start", 1)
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
				w := newWorld(t, Config{Max: 1})
				first := w.add("first", nil)
				set(w, fail)
				w.setBefore("RemoveRunner", fail)
				w.start("a", 1)
				pass(35 * time.Second)
				set(w, nil)
				w.wantCalls("asked every interval", "RemoveRunner", 3)
				w.wantCalls("without an answer", "Delete", 0)
				w.setBefore("RemoveRunner", nil)
				pass(time.Minute)
				w.want("on another machine", "a")
				w.wantCalls("on another machine", "Start", 2)
				if w.named(first.Name) != nil {
					t.Error("the first machine still exists")
				}
			})
		})
	}

	t.Run("runner has a job", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, Config{Max: 1})
			w.add("first", nil)
			w.setAfter("Start", fail)
			w.start("a", 1)
			pass(5 * time.Second)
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
			w := newWorld(t, Config{Max: 1, CreateGrace: 5 * time.Second})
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
			w := newWorld(t, Config{Max: 1})
			w.add("idle", nil)
			p := w.start("a", 1)
			pass(5 * time.Second)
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
			w := newWorld(t, Config{Max: 1})
			w.add("idle", nil)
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
			w.setBefore("List", fail)
			pass(5 * time.Minute)
			if got := p.Capacity("b"); got != 0 {
				t.Errorf("capacity = %d, want 0 because the machine still counts", got)
			}
		})
	})

	t.Run("machine disappears", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, Config{Max: 2})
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
			w := newWorld(t, Config{Max: 1})
			w.add("idle", nil)
			h, release := hold()
			w.setBefore("Start", h)
			w.start("a", 1)
			pass(5 * time.Second)
			w.setHidden("idle", true)
			pass(10 * time.Second)
			w.setHidden("idle", false)
			pass(10 * time.Second)
			release()
			pass(time.Minute)
			w.want("it was not forgotten", "a")
			w.wantCalls("it was not forgotten", "Start", 1)
			w.wantCalls("it was not forgotten", "Create", 0)
		})
	})
}

func TestDeleteFails(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, Config{Max: 1})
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
			w := newWorld(t, Config{Max: 2})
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
			w := newWorld(t, Config{Min: 1, Max: 1})
			w.add("idle", nil) // An hour old.
			w.start()
			pass(3*time.Hour - time.Second)
			w.wantCalls("just before", "Delete", 0)
			pass(time.Minute)
			w.wantCalls("after it", "Delete", 1)
			w.want("a new one replaces it", "-")
		})
	})

	t.Run("not ready in time", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, Config{Max: 1})
			w.setBefore("Check", fail)
			w.start("a", 1)
			pass(10*time.Minute - time.Second)
			w.wantCalls("just before", "Delete", 0)
			pass(time.Second)
			w.wantCalls("at the limit", "Delete", 1)
			w.setBefore("Check", nil)
			pass(time.Minute)
			w.want("a new one replaces it", "a")
		})
	})

	t.Run("unknown age", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, Config{Max: 1})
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
		w := newWorld(t, Config{Max: 3})
		w.add("idle", nil)
		h, release := hold()
		w.setBefore("Create", h)
		w.setBefore("Start", h)
		p := w.start("a", 1, "b", 1)
		pass(5 * time.Second)
		w.wantCalls("in progress", "Create", 1)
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

// TestChurn runs many jobs while calls are slow and fail at random. The fake
// world checks the rules, and in the end every job must have run.
func TestChurn(t *testing.T) {
	for seed := range uint64(20) {
		synctest.Test(t, func(t *testing.T) { churn(t, seed) })
	}
}

func churn(t *testing.T, seed uint64) {
	t.Logf("seed %d", seed)
	w := newWorld(t, Config{Min: 1, Max: 4})
	rng := rand.New(rand.NewPCG(seed, 0))
	chance := func(percent int) bool { return rng.IntN(100) < percent }
	unreliable := func(ctx context.Context, _ call) error {
		w.mu.Lock()
		delay := time.Duration(rng.IntN(20_000)) * time.Millisecond
		broken := chance(5)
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

	queues := []string{"a", "b", "c"}
	waiting := map[string]int{}
	p := w.start()
	added, left := 0, 1
	for turn := 0; left > 0; turn++ {
		if turn == 10_000 {
			t.Fatalf("%d jobs did not run in time", left)
		}
		pass(5 * time.Second)

		w.mu.Lock()
		if added < 40 && chance(20) {
			waiting[queues[rng.IntN(3)]]++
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

		left = 40 - added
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
	pass(10 * time.Minute)
	w.want("after all jobs", "-")
}
