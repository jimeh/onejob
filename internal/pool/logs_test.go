package pool

import (
	"context"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jimeh/onejob/internal/compute"
)

func TestNotReadyReason(t *testing.T) {
	const reason = "no-connection"
	hint := []string{"level=WARN", "still not ready", "reason=" + reason}
	replaced := []string{"level=WARN", "never ready", "last_check=" + reason}

	t.Run("a new machine", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, single(0, 1))
			w.setReason(reason)
			p := w.start("a", 1)
			pass(bootTime + 5*time.Minute - time.Second)
			p.wantLogged(t, "before half of the time", 0, hint...)
			pass(time.Second)
			p.wantLogged(t, "after half of the time", 1, hint...)
			pass(4 * time.Minute)
			p.wantLogged(t, "later", 1, hint...)
			p.wantLogged(t, "before it is replaced", 0, replaced...)
			pass(time.Minute)
			p.wantLogged(t, "when it is replaced", 1, replaced...)
		})
	})

	t.Run("a machine that was found", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, single(0, 1))
			w.setReason(reason)
			w.add("old", func(v *vm) { v.readyAt = time.Now().Add(time.Hour) })
			p := w.start()
			pass(5*time.Minute - time.Second)
			p.wantLogged(t, "before half of the time", 0, hint...)
			pass(30 * time.Minute)
			p.wantLogged(t, "after half of the time", 1, hint...)
			w.want("it may have a runner", "-")
		})
	})

	for name, answer := range map[string]func(w *world){
		"a check without a reason": func(w *world) { w.setReason("") },
		"a check that fails":       func(w *world) { w.setAfter("Check", fail) },
	} {
		t.Run(name+" starts again", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := newWorld(t, single(0, 1))
				w.setReason(reason)
				w.add("old", func(v *vm) { v.readyAt = time.Now().Add(time.Hour) })
				p := w.start()
				pass(4 * time.Minute)
				answer(w)
				pass(10 * time.Second)
				w.setReason(reason)
				w.setAfter("Check", nil)
				pass(4 * time.Minute)
				p.wantLogged(t, "after 8 minutes", 0, hint...)
				pass(2 * time.Minute)
				p.wantLogged(t, "after 6 minutes in a row", 1, hint...)
			})
		})
	}

	// Its setup failed, so the reason of the last check is not the cause.
	t.Run("a machine that stopped", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, single(0, 1))
			w.setReason(reason)
			p := w.start("a", 1)
			pass(bootTime + 2*time.Minute)
			w.mu.Lock()
			w.vms[0].State = compute.StateStopped
			w.mu.Unlock()
			pass(20 * time.Second)
			p.wantLogged(t, "after it stopped", 1, "level=WARN", "never ready", "reason=stopped")
			p.wantLogged(t, "after it stopped", 0, "last_check")
		})
	})

	t.Run("not anymore when it is replaced", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, single(0, 1))
			w.setReason(reason)
			p := w.start("a", 1)
			pass(9 * time.Minute)
			w.setBefore("Check", fail)
			pass(time.Minute)
			p.wantLogged(t, "when it is replaced", 1, "never ready")
			p.wantLogged(t, "when it is replaced", 0, "last_check")
		})
	})
}

func TestSlowDeletion(t *testing.T) {
	deleting := func(context.Context, call) error { return fmt.Errorf("%w: %w", compute.ErrDeleting, errFake) }
	info := []string{"level=INFO", "not deleted yet"}
	failed := []string{"level=ERROR", "cannot delete machine"}

	t.Run("needs more time", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, single(0, 1))
			w.setBefore("Delete", deleting)
			w.add("old", nil)
			p := w.start()
			pass(10*time.Minute - time.Second)
			p.wantLogged(t, "in 10 minutes", 60, info...)
			p.wantLogged(t, "in 10 minutes", 0, failed...)
			pass(time.Minute)
			p.wantLogged(t, "after 10 minutes", 60, info...)
			p.wantLogged(t, "after 10 minutes", 6, failed...)
		})
	})

	t.Run("fails", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, single(0, 1))
			w.setBefore("Delete", fail)
			w.add("old", nil)
			p := w.start()
			pass(time.Second)
			p.wantLogged(t, "at once", 1, failed...)
			p.wantLogged(t, "at once", 0, info...)
		})
	})
}
