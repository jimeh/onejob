package krystal

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jimeh/onejob/internal/compute"
	"github.com/jimeh/onejob/internal/compute/vm"
)

// deleteAll repeats Delete like the pool until it succeeds.
func deleteAll(t *testing.T, d *Driver, id string) {
	t.Helper()
	for range 10 {
		err := d.Delete(limit(t, time.Minute), id)
		if err == nil {
			return
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Delete: %v", err)
		}
		pass(10 * time.Second)
	}
	t.Fatal("the machine was never deleted")
}

func create(t *testing.T, d *Driver) vm.Machine {
	t.Helper()
	m, err := d.Create(limit(t, createTimeout), createRequest())
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestDelete(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, d := newCloud(t)
		m := c.add(newName(), "stopped", time.Hour)
		other := c.add(newName(), "stopped", time.Hour)
		other.deleted, other.foreign = time.Now(), true
		if err := d.Delete(limit(t, time.Minute), m.id); err != nil {
			t.Fatal(err)
		}
		if m.exists() || !other.exists() {
			t.Errorf("exists = %v, want false; the other one = %v, want true", m.exists(), other.exists())
		}
		if got := c.count(""); got != 6 {
			t.Errorf("%d requests, want 6", got)
		}
		if err := d.Delete(limit(t, time.Minute), m.id); err != nil {
			t.Errorf("deleting it again: %v", err)
		}
	})
}

// The task of the purge fails until the machine has stopped.
func TestDeleteRunningMachine(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, d := newCloud(t)
		m := c.add(newName(), "started", time.Hour)
		if err := d.Delete(limit(t, time.Minute), m.id); err != nil {
			t.Fatal(err)
		}
		c.wantEmpty()
		if got := c.count("purge"); got != 3 {
			t.Errorf("%d purges, want 2 that fail and 1 that succeeds", got)
		}
	})
}

// A deletion during the build would leave a disk and an address behind.
func TestDeleteDuringBuild(t *testing.T) {
	t.Run("waits for the boot", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			c, d := newCloud(t)
			m := create(t, d)
			before := c.count("")
			err := d.Delete(limit(t, 10*time.Second), m.ID)
			if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "not booted") {
				t.Errorf("error = %v, want what it waits for", err)
			}
			deleteAll(t, d, m.ID)
			c.wantEmpty()
			if got := c.count("") - before; got > 20 {
				t.Errorf("%d requests, want at most 20", got)
			}
		})
	})

	t.Run("waits for the build of a machine that has booted", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			c, d := newCloud(t)
			m := create(t, d)
			c.vms[0].state = "started"
			deleteAll(t, d, m.ID)
			c.wantEmpty()
			if c.count("build") < 3 {
				t.Error("the driver did not wait for the build")
			}
		})
	})

	t.Run("cannot read the build", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			c, d := newCloud(t)
			m := create(t, d)
			c.vms[0].state = "started"
			c.intercept["build"] = always(500, "")
			if err := d.Delete(limit(t, time.Minute), m.ID); err == nil {
				t.Error("no error")
			}
			if got := c.count("delete"); got != 0 {
				t.Errorf("%d deletions, want none", got)
			}
		})
	})

	t.Run("does not wait forever", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			c, d := newCloud(t)
			c.hangs = true
			start := time.Now()
			m := create(t, d)
			c.vms[0].state = "stopped"
			deleteAll(t, d, m.ID)
			if c.vms[0].exists() {
				t.Error("the machine still exists")
			}
			if got := c.vms[0].deleted.Sub(start); got < buildTime || got > buildTime+time.Minute {
				t.Errorf("deleted after %v, want about 5 minutes", got)
			}
		})
	})

	t.Run("after a restart", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			c, d := newCloud(t)
			m := create(t, d)
			deleteAll(t, c.driver(), m.ID)
			c.wantEmpty()
		})
	})
}

// A new process finds a machine that an old one moved to the trash.
func TestDeleteResumes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, d := newCloud(t)
		m := c.add(newName(), "started", time.Hour)
		err := d.Delete(limit(t, 10*time.Second), m.id)
		if !errors.Is(err, context.DeadlineExceeded) || m.deleted.IsZero() {
			t.Fatalf("error = %v, want a deletion that is cut off in the trash", err)
		}
		d = c.driver()
		found := wantList(t, d, map[string]compute.State{m.hostname: compute.StateStopped})
		deleteAll(t, d, found[m.hostname].ID)
		c.wantEmpty()
		if got := c.count("delete"); got != 1 {
			t.Errorf("%d deletions, want 1", got)
		}
	})
}

func TestDeleteLostAnswer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, d := newCloud(t)
		m := c.add(newName(), "stopped", time.Hour)
		c.intercept["delete"] = func(_ int, next exchange, _ *http.Request) (*http.Response, error) {
			_, _ = next()
			return nil, io.ErrUnexpectedEOF
		}
		if err := d.Delete(limit(t, time.Minute), m.id); !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Errorf("error = %v, want the lost connection", err)
		}
		deleteAll(t, d, m.id)
		c.wantEmpty()
	})
}

func TestDeleteRefusesOtherMachines(t *testing.T) {
	for name, change := range map[string]func(*fakeVM){
		"another group":  func(v *fakeVM) { v.group = "vmg_other" },
		"no group":       func(v *fakeVM) { v.group = "" },
		"another config": func(v *fakeVM) { v.hostname = otherConfig() },
		"renamed":        func(v *fakeVM) { v.hostname = "onejob-daemon" },
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c, d := newCloud(t)
				v := c.add(newName(), "stopped", time.Hour)
				v.foreign = true
				change(v)
				if err := d.Delete(limit(t, time.Minute), v.id); !errors.Is(err, errNotOurs) {
					t.Errorf("error = %v, want one that says that the machine is not ours", err)
				}
				if got := c.count("delete"); got != 0 {
					t.Errorf("%d deletions, want none", got)
				}
			})
		})
	}
}

func TestDeleteUnexpectedAnswers(t *testing.T) {
	inTrash := func(object string) string {
		return `{"error":{"code":"object_in_trash","detail":{"trash_object":` + object + `}}}`
	}
	for name, tt := range map[string]struct {
		op     string
		status int
		body   string
		fails  bool // or else the next round succeeds
	}{
		"unknown 404": {"get", 404, `{"error":{"code":"route_not_found"}}`, true},
		"trash object of another machine": {
			"get", 406, inTrash(`{"id":"trash_vm_9","object_id":"vm_9","object_type":"VirtualMachine"}`), true,
		},
		"trash object of a disk": {
			"get", 406, inTrash(`{"id":"trash_disk_vm_1","object_id":"vm_1","object_type":"Disk"}`), true,
		},
		"no trash object":   {"get", 406, inTrash("null"), false},
		"deletion refused":  {"delete", 403, `{"error":{"code":"permission_denied"}}`, true},
		"purge not queued":  {"purge", 406, `{"error":{"code":"task_queueing_error"}}`, false},
		"purged by another": {"purge", 404, `{"error":{"code":"trash_object_not_found"}}`, false},
		"purge refused":     {"purge", 403, `{"error":{"code":"permission_denied"}}`, true},
		"task fails":        {"task", 200, `{"task":{"id":"task_1","status":"failed"}}`, false},
		"task unreadable":   {"task", 200, `{}`, true},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c, d := newCloud(t)
				m := c.add(newName(), "stopped", time.Hour)
				c.intercept[tt.op] = first(1, tt.status, tt.body)
				err := d.Delete(limit(t, time.Minute), m.id)
				if (err != nil) != tt.fails {
					t.Errorf("error = %v, want one: %v", err, tt.fails)
				}
				if err != nil && c.count(tt.op) != 1 {
					t.Errorf("the driver went on after the error")
				}
				if err == nil {
					c.wantEmpty()
				}
			})
		})
	}
}
