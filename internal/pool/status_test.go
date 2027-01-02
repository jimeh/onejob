package pool

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jimeh/onejob/internal/compute"
)

// explain returns the reasons why jobs wait, in order. Times count from now.
func (p testPool) explain() []string {
	now := time.Now()
	all := []string{}
	for _, r := range p.Status().Reasons {
		text := r.Jobs + "/" + r.Set + ": " + string(r.Cause)
		for _, part := range []string{r.Compute, r.Variant, r.Queue, r.Failure} {
			if part != "" {
				text += ", " + part
			}
		}
		if !r.Since.IsZero() {
			text += ", since " + now.Sub(r.Since).String()
		}
		if !r.Until.IsZero() {
			text += ", for " + r.Until.Sub(now).String()
		}
		all = append(all, text)
	}
	slices.Sort(all)
	return all
}

func (p testPool) wantReasons(t *testing.T, when string, want ...string) {
	t.Helper()
	slices.Sort(want)
	if got := p.explain(); !slices.Equal(got, want) {
		t.Errorf("%s: reasons = %q, want %q", when, got, want)
	}
}

func TestReasons(t *testing.T) {
	for name, test := range map[string]func(t *testing.T, w *world){
		"first list": func(t *testing.T, w *world) {
			list, release := hold()
			w.setBefore("List", only(atService("two"), list))
			p := w.start("a", 1)
			pass(time.Second)
			p.wantReasons(t, "before it", "ci/set: the first list, two")
			release()
			pass(time.Second)
			p.wantReasons(t, "after it")
		},
		"first list fails, with a maximum": func(t *testing.T, w *world) {
			w.cfg = fallback(1, 1, 2)
			w.setBefore("List", only(atService("two"), fail))
			p := w.start("a", 1)
			pass(5 * time.Second)
			p.wantReasons(t, "after it", "ci/set: the first list, two, fake failure, since 5s")
		},
		"check of a machine that was found": func(t *testing.T, w *world) {
			w.add("old", nil)
			check, release := hold()
			w.setBefore("Check", check)
			p := w.start("a", 1)
			pass(time.Second)
			p.wantReasons(t, "before it", "ci/set: the first check")
			release()
			pass(time.Second)
			p.wantReasons(t, "after it")
		},
		"maximum of the runner set": func(t *testing.T, w *world) {
			w.cfg = fallback(1, 1, 1)
			p := w.start("a", 2)
			pass(time.Second)
			p.wantReasons(t, "with one machine", "ci/set: the maximum of the runner set")
		},
		"all paused": func(t *testing.T, w *world) {
			w.cfg = fallback(0, 0, 0)
			p := w.start("a", 1)
			pass(time.Second)
			p.wantReasons(t, "then", "ci/set: all compute configs are paused")
		},
		"each target has another reason": func(t *testing.T, w *world) {
			w.cfg.Compute = map[string]Compute{"one": {Max: 1}, "two": {}, "three": {Max: 1}}
			w.cfg.Jobs = ci(map[string]RunnerSet{"set": {Targets: on("one", "two", "three/large")}})
			w.setBefore("List", only(atService("three"), fail))
			p := w.start("a", 2)
			pass(5 * time.Second)
			p.wantReasons(
				t, "then", "ci/set: the compute config is full, one, small",
				"ci/set: the compute config is paused, two, small",
				"ci/set: the compute config cannot be listed, three, large, fake failure, since 5s",
			)
		},
		"target rests": func(t *testing.T, w *world) {
			w.cfg = single(0, 1)
			w.setBefore("Create", refuse)
			p := w.start("a", 1)
			pass(30 * time.Second)
			p.wantReasons(t, "after a creation failed", "ci/set: the target rests, one, small, "+
				"no machine was created: fake failure, since 30s, for 1m30s")
			w.setBefore("Create", nil)
			pass(90 * time.Second)
			p.wantReasons(t, "while it is tried again")
		},
		// A machine from before does not prove that another one can be created.
		"target rests although another machine works": func(t *testing.T, w *world) {
			w.cfg = single(0, 2)
			p := w.start("a", 1)
			pass(20 * time.Second)
			w.setBefore("Create", refuse)
			p.SetDemand("a", 2)
			pass(40 * time.Second)
			w.wantAt("after a minute", "one", "a")
			p.wantReasons(t, "after a runner started", "ci/set: the target rests, one, small, "+
				"no machine was created: fake failure, since 40s, for 1m20s")
		},
		"target rests because its machine is not deleted": func(t *testing.T, w *world) {
			w.cfg = single(0, 3)
			w.setBefore("Delete", fail)
			p := w.start("a", 2)
			pass(5 * time.Second)
			w.mu.Lock()
			w.vms[0].State = compute.StateStopped
			w.mu.Unlock()
			pass(3*time.Minute - 5*time.Second)
			p.wantReasons(t, "after a runner started on the other one", "ci/set: the target rests, one, small, "+
				"its machine was never ready: stopped, since 2m50s, for 7m0s")
		},
		"target is avoided": func(t *testing.T, w *world) {
			w.cfg = fallback(1, 1, 0)
			w.setBefore("Create", only(atService("one"), refuse))
			p := w.start("a", 2)
			pass(3 * time.Minute)
			p.wantReasons(
				t, "after it failed", "ci/set: the compute config is full, two, small",
				"ci/set: the target is avoided, one, small, no machine was created: fake failure, since 3m0s, for 7m0s",
			)
		},
		"no runner for a queue": func(t *testing.T, w *world) {
			w.setBefore("NewRunner", func(_ context.Context, c call) error {
				if c.queue == "bad" {
					return errFake
				}
				return nil
			})
			p := w.start("bad", 1)
			pass(bootTime + 15*time.Second)
			got := p.explain() // Each attempt starts the time again.
			if len(got) != 1 || !strings.HasPrefix(got[0], "ci/set: no runner for the queue, bad, fake failure, since ") {
				t.Errorf("reasons = %q", got)
			}
			p.SetDemand("bad", 0)
			pass(0)
			p.wantReasons(t, "without a job")
		},
		// Its machine is on the way.
		"no reason while it boots": func(t *testing.T, w *world) {
			p := w.start("a", 1)
			pass(time.Second)
			p.wantReasons(t, "then")
		},
	} {
		bubble(t, name, func(t *testing.T) { test(t, newWorld(t, fallback(2, 2, 0))) })
	}
}

// machine returns what the status says about the only machine.
func (p testPool) machine(t *testing.T) MachineStatus {
	t.Helper()
	all := p.Status().Machines
	if len(all) != 1 {
		t.Fatalf("machines = %+v, want one", all)
	}
	return all[0]
}

func TestMachineStates(t *testing.T) {
	bubble(t, "of a new machine", func(t *testing.T) {
		w := newWorld(t, single(0, 1))
		release := map[string]func(){}
		for _, op := range []string{"Create", "NewRunner", "Start", "Delete"} {
			var h hook
			h, release[op] = hold()
			w.setBefore(op, h)
		}
		began := time.Now()
		p := w.start("a", 1)
		want := func(state MachineState, queue string, waiting, running, idle int) {
			t.Helper()
			synctest.Wait()
			m := p.machine(t)
			if m.State != state || m.Queue != queue || m.Claimed || m.Trouble != NoTrouble || m.Jobs != "ci" ||
				m.Set != "set" || m.Compute != "one" || !m.CreatedAt.Equal(began) {
				t.Errorf("machine = %+v, want it to be %s with queue %q", m, state, queue)
			}
			s := p.Status()
			got := 0
			for _, q := range s.Queues {
				got += q.Waiting
			}
			if set := s.Sets[0]; got != waiting || set.Running != running || set.Idle != idle {
				t.Errorf("while it is %s: %d jobs wait, runner set = %+v", state, got, set)
			}
		}
		want(Creating, "", 1, 0, 0)
		pass(5 * time.Second)
		want(Creating, "", 1, 0, 0)
		began = time.Now() // The service says so now.
		release["Create"]()
		want(Booting, "", 1, 0, 0)
		pass(bootTime + 10*time.Second)
		want(Starting, "a", 0, 0, 0)
		release["NewRunner"]()
		want(Starting, "a", 0, 0, 0)
		release["Start"]()
		want(Running, "a", 0, 1, 0)
		if got := p.Status().Queues; len(got) != 1 || got[0] != (QueueStatus{"ci", "set", "a", 0}) {
			t.Errorf("queues = %+v", got)
		}
		p.SetDemand("a", 0)
		w.finish(w.takeJob("a"))
		pass(10 * time.Second)
		want(Deleting, "a", 0, 0, 0)
		release["Delete"]()
		synctest.Wait()
		if got := p.Status(); len(got.Machines)+len(got.Queues) != 0 {
			t.Errorf("after it all: %+v", got)
		}
	})

	bubble(t, "idle", func(t *testing.T) {
		p := newWorld(t, single(1, 1)).start()
		pass(time.Minute)
		if m, set := p.machine(t), p.Status().Sets[0]; m.State != Idle || set.Idle != 1 || set.Min != 1 {
			t.Errorf("machine = %+v, runner set = %+v", m, set)
		}
	})

	bubble(t, "creation is unclear", func(t *testing.T) {
		w := newWorld(t, single(0, 1))
		w.setBefore("Create", fail)
		p := w.start("a", 1)
		pass(5 * time.Second)
		if m := p.machine(t); m.State != Unclear || m.Trouble != NotCreated || m.Failure != "fake failure" ||
			time.Since(m.Since) != 5*time.Second || time.Since(m.CreatedAt) != 5*time.Second {
			t.Errorf("machine = %+v", m)
		}
	})

	bubble(t, "start fails", func(t *testing.T) {
		w := newWorld(t, single(0, 1))
		w.setAfter("Start", fail)
		w.setBefore("RemoveRunner", fail)
		p := w.start("a", 1)
		pass(bootTime + 15*time.Second)
		if m := p.machine(t); m.State != Uncertain || m.Trouble != NoTrouble || m.Failure != "fake failure" || m.Claimed {
			t.Errorf("at first: machine = %+v", m)
		}
		if set := p.Status().Sets[0]; set.Running != 0 {
			t.Errorf("runner set = %+v, want that it does not count", set)
		}
		pass(5 * time.Minute)
		if m := p.machine(t); m.Trouble != NotRemoved {
			t.Errorf("after 5 minutes: machine = %+v", m)
		}
	})

	bubble(t, "found, with a runner", func(t *testing.T) {
		w := newWorld(t, single(0, 1))
		w.add("old", withRunner("a", true))
		p := w.start()
		pass(time.Second)
		if m := p.machine(t); m.Queue != "a" || !m.Claimed || m.State != Running || time.Since(m.CreatedAt) < time.Hour {
			t.Errorf("machine = %+v", m)
		}
	})

	bubble(t, "found, without a runner set", func(t *testing.T) {
		w := newWorld(t, single(0, 1))
		w.add("old", withRunner("other:a", true))
		p := w.start()
		pass(time.Second)
		if m := p.machine(t); m.Trouble != NoSet || m.Set != "" || !m.Claimed {
			t.Errorf("machine = %+v", m)
		}
	})
}

// The error of a check can have output of the machine.
func TestCheckFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, single(0, 1))
		w.add("old", nil)
		w.setBefore("Check", func(context.Context, call) error { return errors.New("canary") })
		p := w.start()
		pass(5*time.Minute - time.Second)
		if m := p.machine(t); m.State != Checking || m.Trouble != NoTrouble {
			t.Errorf("before 5 minutes: machine = %+v", m)
		}
		pass(time.Second)
		if m := p.machine(t); m.Trouble != NotChecked || time.Since(m.Since) != 5*time.Minute {
			t.Errorf("after 5 minutes: machine = %+v", m)
		}
		if state, err := json.Marshal(p.Status()); err != nil || strings.Contains(string(state), "canary") {
			t.Errorf("error = %v, the status has the error of the check: %s", err, state)
		}
		// The next time counts from zero.
		w.setBefore("Check", nil)
		w.setReason("no-connection")
		w.mu.Lock()
		w.vms[0].readyAt = time.Now().Add(time.Hour)
		w.mu.Unlock()
		pass(10 * time.Second)
		if m := p.machine(t); m.Trouble != NoTrouble || m.Failure != "" {
			t.Errorf("after a check worked: machine = %+v", m)
		}
		pass(5 * time.Minute)
		if m := p.machine(t); m.Trouble != NotReady || m.Failure != "no-connection" {
			t.Errorf("not ready for 5 minutes: machine = %+v", m)
		}
	})
}

func TestDeletionTrouble(t *testing.T) {
	slow := func(context.Context, call) error { return fmt.Errorf("%w: %w", compute.ErrDeleting, errFake) }
	for name, tt := range map[string]struct {
		hook  hook
		after time.Duration
	}{
		"fails": {fail, 0}, "needs more time": {slow, 10 * time.Minute},
	} {
		bubble(t, name, func(t *testing.T) {
			w := newWorld(t, single(0, 1))
			w.setBefore("Delete", tt.hook)
			w.add("old", func(v *vm) { v.State = compute.StateStopped })
			p := w.start()
			synctest.Wait()
			began := time.Now()
			if tt.after > 0 {
				pass(tt.after - time.Second)
				if m := p.machine(t); m.State != Deleting || m.Trouble != NoTrouble || m.Failure != "" {
					t.Errorf("before: machine = %+v", m)
				}
				pass(time.Second)
			}
			if m := p.machine(t); m.Trouble != NotDeleted || !strings.Contains(m.Failure, "fake failure") || !m.Since.Equal(began) {
				t.Errorf("after %v: machine = %+v", tt.after, m)
			}
			w.setBefore("Delete", nil)
			pass(10 * time.Second)
			if got := p.Status().Machines; len(got) != 0 {
				t.Errorf("in the end: machines = %+v", got)
			}
		})
	}
}

// The deletion is on its way again after an error, so that one is over.
func TestDeletionTroubleEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, single(0, 1))
		w.setBefore("Delete", fail)
		w.add("old", func(v *vm) { v.State = compute.StateStopped })
		p := w.start()
		began := time.Now()
		pass(5 * time.Second)
		if m := p.machine(t); m.Trouble != NotDeleted || m.Failure != "fake failure" {
			t.Errorf("after an error: machine = %+v", m)
		}
		w.setBefore("Delete", func(context.Context, call) error { return compute.ErrDeleting })
		pass(10 * time.Second)
		if m := p.machine(t); m.State != Deleting || m.Trouble != NoTrouble || m.Failure != "" || !m.Since.IsZero() {
			t.Errorf("once it only needs more time: machine = %+v", m)
		}
		pass(10 * time.Minute)
		if m := p.machine(t); m.Trouble != NotDeleted || m.Failure != compute.ErrDeleting.Error() || !m.Since.Equal(began) {
			t.Errorf("after 10 minutes: machine = %+v, want that it is not deleted since %v", m, began)
		}
	})
}

func TestServiceStatus(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, fallback(2, 2, 0))
		p := w.start("a", 1)
		began := time.Now()
		get := func(name string) ServiceStatus {
			t.Helper()
			for _, s := range p.Status().Services {
				if s.Name == name {
					return s
				}
			}
			t.Fatalf("no compute config %q", name)
			return ServiceStatus{}
		}
		pass(15 * time.Second)
		listed := began.Add(10 * time.Second)
		want := ServiceStatus{
			Name: "one", Machines: 1, Max: 2, Used: true, Since: began, ListedAt: listed, NeededSince: began,
		}
		if got := get("one"); got != want {
			t.Errorf("status = %+v, want %+v", got, want)
		}

		w.setBefore("List", only(atService("two"), fail))
		pass(25 * time.Second)
		if got := get("two"); !got.ListedAt.Equal(listed) || got.Failure != "fake failure" ||
			!got.FailingSince.Equal(began.Add(20*time.Second)) || !got.NeededSince.Equal(began) {
			t.Errorf("while it fails: %+v", got)
		}
		w.setBefore("List", nil)
		pass(10 * time.Second)
		if got := get("two"); got.Failure != "" || !got.FailingSince.IsZero() {
			t.Errorf("after it works again: %+v", got)
		}

		// It takes as long as a machine could still appear.
		paused := time.Now()
		w.mustReconfigure(p, setMax("two", 0))
		if got := get("two"); !got.Paused() || got.Removable || !got.RemovableAt.Equal(paused.Add(10*time.Minute)) ||
			!got.NeededSince.IsZero() {
			t.Errorf("paused: %+v", got)
		}
		pass(10*time.Minute + 10*time.Second)
		if got := get("two"); !got.Removable || !got.RemovableAt.IsZero() {
			t.Errorf("paused for long: %+v", got)
		}
		// A machine can appear later, such as one that someone took from the trash.
		w.add("late", onService("two", withRunner("a", true)))
		pass(10 * time.Second)
		if got := get("two"); got.Removable || got.Machines != 1 || !got.RemovableAt.IsZero() {
			t.Errorf("paused with a machine: %+v", got)
		}

		resumed := time.Now()
		w.mustReconfigure(p, setMax("two", 1))
		if got := get("two"); !got.NeededSince.Equal(resumed) {
			t.Errorf("not paused anymore: %+v", got)
		}
		pass(time.Minute)
		w.mustReconfigure(p, setDescription("two", "small", "changed"))
		if got := get("two"); !got.NeededSince.Equal(resumed) {
			t.Errorf("after another change: %+v, want needed since %v", got, resumed)
		}

		w.mustReconfigure(p, func(cfg *Config) {
			setRunnerSet("set", RunnerSet{Targets: on("one")})(cfg)
			delete(cfg.Compute, "two")
		})
		if got := get("two"); !got.Removed || got.Paused() || got.Used || got.Max != 0 || got.Machines != 1 || got.Removable {
			t.Errorf("removed: %+v", got)
		}
	})
}
