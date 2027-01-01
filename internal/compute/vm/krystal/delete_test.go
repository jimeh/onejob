package krystal

import (
	"context"
	"errors"
	"io"
	"net/http"
	"slices"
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
			t.Errorf("Delete: %v", err)
			return
		}
		time.Sleep(10 * time.Second)
	}
	t.Errorf("%s was never deleted", id)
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
		if got := c.count(""); got != 7 {
			t.Errorf("%d requests, want 7", got)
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

	t.Run("waits for its own build after it had another name at first", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			c, d := newCloud(t)
			other := create(t, d)
			pass(builtAfter)
			looks := 0
			c.intercept["get"] = func(_ int, next exchange, _ *http.Request) (*http.Response, error) {
				name := c.vms[1].annotations["onejob-name"]
				if looks++; looks == 1 {
					c.vms[1].annotations["onejob-name"] = other.Name
				}
				resp, err := next()
				c.vms[1].annotations["onejob-name"] = name
				return resp, err
			}
			m := create(t, d)
			c.vms[1].state = "started"
			deleteAll(t, d, m.ID)
			if c.vms[1].exists() || c.leaked > 0 {
				t.Errorf("exists = %v, %d machines left a disk behind", c.vms[1].exists(), c.leaked)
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

// The name of a machine can be changed to that of another one, whose build has ended.
func TestDeleteDuringBuildWithOtherNames(t *testing.T) {
	own, other := newName(), newName()
	for name, tt := range map[string]struct {
		late  bool     // the machine appears after Create has given up
		names []string // what a List sees, one after the other
		known bool     // the driver can know when the build of the machine ends
	}{
		"another name":                    {false, []string{other}, true},
		"no name, then another name":      {false, []string{"", other}, true},
		"late with another name":          {true, []string{other}, false},
		"late with another name at first": {true, []string{other, own}, true},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c, d := newCloud(t)
				req := createRequest()
				req.Name = other
				if _, err := d.Create(limit(t, createTimeout), req); err != nil {
					t.Fatal(err)
				}
				pass(builtAfter)
				c.intercept["create"] = func(_ int, next exchange, _ *http.Request) (*http.Response, error) {
					resp, err := next()
					if tt.late {
						c.vms[1].postpone(15 * time.Minute)
					}
					return resp, err
				}
				req.Name = own
				if _, err := d.Create(limit(t, createTimeout), req); (err != nil) != tt.late {
					t.Fatalf("Create: %v", err)
				}

				m := c.vms[1]
				pass(time.Until(m.created))
				m.state = "started"
				for _, name := range tt.names {
					delete(m.annotations, "onejob-name")
					if name != "" {
						m.annotations["onejob-name"] = name
					}
					if _, err := d.List(limit(t, time.Minute)); err != nil {
						t.Fatal(err)
					}
					pass(time.Second)
				}
				deleteAll(t, d, m.id)
				if m.exists() || c.leaked > 0 {
					t.Errorf("exists = %v, %d machines left a disk behind", m.exists(), c.leaked)
				}
				if got := m.deleted.Sub(m.created); (got < buildTime) != tt.known {
					t.Errorf("deleted after %v, want less than %v: %v", got, buildTime, tt.known)
				}
			})
		})
	}
}

// Only a build that has certainly ended, and that made the machine, does not hold up
// the deletion.
func TestDeleteBuildStates(t *testing.T) {
	const own = `{"id":"vm_1"}`
	for name, tt := range map[string]struct {
		state, machine string
		ended          bool
	}{
		"draft":                      {"draft", own, false},
		"pending":                    {"pending", own, false},
		"building":                   {"building", own, false},
		"unknown state":              {"new_state", own, false},
		"complete":                   {"complete", own, true},
		"failed":                     {"failed", own, true},
		"complete without a machine": {"complete", "null", false},
		"complete with another one":  {"complete", `{"id":"vm_9"}`, false},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c, d := newCloud(t)
				m := create(t, d)
				c.vms[0].state = "started"
				pass(builtAfter) // so that the fake accepts the deletion
				c.intercept["build"] = always(200, `{"virtual_machine_build":{"id":"build_vm_1",`+
					`"state":"`+tt.state+`","virtual_machine":`+tt.machine+`}}`)
				err := d.Delete(limit(t, time.Minute), m.ID)
				if (err == nil) != tt.ended || (c.count("delete") > 0) != tt.ended {
					t.Errorf("error = %v after %d deletions, want a deletion: %v", err, c.count("delete"), tt.ended)
				}
			})
		})
	}
}

// What the driver knows about a machine must last until its build has ended, also
// if the machine appears late, and others are listed and created meanwhile.
func TestDeleteKeepsBuild(t *testing.T) {
	for name, delay := range map[string]time.Duration{"soon": 0, "late": 15 * time.Minute} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c, d := newCloud(t)
				c.intercept["create"] = func(n int, next exchange, _ *http.Request) (*http.Response, error) {
					resp, err := next()
					if n == 1 {
						c.vms[0].postpone(delay)
					}
					return resp, err
				}
				_, err := d.Create(limit(t, createTimeout), createRequest())
				if (err != nil) != (delay > 0) {
					t.Fatalf("Create: %v", err)
				}
				if _, err := d.List(limit(t, time.Minute)); err != nil {
					t.Fatal(err)
				}
				pass(time.Until(c.vms[0].created))
				create(t, d)
				c.vms[0].state = "started"
				deleteAll(t, d, c.vms[0].id)
				if c.vms[0].exists() || c.leaked > 0 {
					t.Errorf("exists = %v, %d machines left a disk behind", c.vms[0].exists(), c.leaked)
				}
			})
		})
	}
}

// Another call can delete the machine between the look at it and the deletion.
func TestDeleteAtTheSameTime(t *testing.T) {
	for name, move := range map[string]func(*fakeVM){
		"in the trash": func(v *fakeVM) { v.deleted = time.Now() },
		"gone":         func(v *fakeVM) { v.gone = time.Now() },
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c, d := newCloud(t)
				m := c.add(newName(), "stopped", time.Hour)
				c.intercept["delete"] = func(_ int, next exchange, _ *http.Request) (*http.Response, error) {
					move(m)
					return next()
				}
				if err := d.Delete(limit(t, time.Minute), m.id); err != nil {
					t.Errorf("Delete: %v", err)
				}
				c.wantEmpty()
			})
		})
	}
}

// The driver must not use up the limit of requests if the machine is still there
// after its deletion.
func TestDeleteTakesEffectLate(t *testing.T) {
	for name, tt := range map[string]struct {
		status int
		body   string
	}{
		"accepted":  {200, "{}"},
		"not found": {404, `{"error":{"code":"virtual_machine_not_found"}}`},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c, d := newCloud(t)
				m := c.add(newName(), "stopped", time.Hour)
				start := time.Now()
				c.intercept["delete"] = first(2, tt.status, tt.body)
				if err := d.Delete(limit(t, time.Minute), m.id); err != nil {
					t.Errorf("Delete: %v", err)
				}
				c.wantEmpty()
				if got := c.times("delete", start); !slices.Equal(got, []int{0, 10, 20}) {
					t.Errorf("deletions after %v seconds, want 0, 10 and 20", got)
				}
			})
		})
	}
}

// The time of a call can run out at every point. The error says that the deletion only
// needs more time if this call has seen that, and if no answer says that it failed.
func TestDeleteNeedsMoreTime(t *testing.T) {
	hang := func(from int) func(int, exchange, *http.Request) (*http.Response, error) {
		return func(n int, next exchange, req *http.Request) (*http.Response, error) {
			if n < from {
				return next()
			}
			<-req.Context().Done()
			return nil, req.Context().Err()
		}
	}
	limited := func(from int) func(int, exchange, *http.Request) (*http.Response, error) {
		return func(n int, next exchange, _ *http.Request) (*http.Response, error) {
			if n < from {
				return next()
			}
			return text(429, "slow down"), nil
		}
	}
	// late answers right when the time of the call ends.
	late := func(from, status int, body string) func(int, exchange, *http.Request) (*http.Response, error) {
		return func(n int, next exchange, req *http.Request) (*http.Response, error) {
			if n < from {
				return next()
			}
			<-req.Context().Done()
			return text(status, body), nil
		}
	}
	const denied = `{"error":{"code":"permission_denied"}}`
	const failedTask = `{"task":{"id":"task_1","status":"failed"}}`
	for name, tt := range map[string]struct {
		state   string
		age     time.Duration
		prepare func(c *cloud)
		time    time.Duration
		want    bool
	}{
		"boots":          {"allocating", time.Minute, nil, 25 * time.Second, true},
		"still stops":    {"started", time.Hour, nil, 15 * time.Second, true},
		"the purge runs": {"stopped", time.Hour, nil, 7 * time.Second, true},
		"the task fails": {"stopped", time.Hour, func(c *cloud) { c.intercept["task"] = always(200, failedTask) }, 12 * time.Second, true},
		"the purge is not queued": {
			"stopped", time.Hour,
			func(c *cloud) { c.intercept["purge"] = always(406, `{"error":{"code":"task_queueing_error"}}`) },
			25 * time.Second, true,
		},
		"the deletion has no effect": {
			"stopped", time.Hour, func(c *cloud) { c.intercept["delete"] = always(200, "{}") }, 5 * time.Second, true,
		},
		"in a request after the deletion": {
			"stopped", time.Hour, func(c *cloud) { c.intercept["get"] = hang(2) }, 20 * time.Second, true,
		},
		"in the request for the task": {
			"stopped", time.Hour, func(c *cloud) { c.intercept["task"] = hang(1) }, 20 * time.Second, true,
		},
		"in the delay after a 429": {
			"stopped", time.Hour, func(c *cloud) { c.intercept["get"] = limited(2) }, 20 * time.Second, true,
		},

		"beyond the limit at the end": {
			"stopped", time.Hour, func(c *cloud) { c.intercept["get"] = late(2, 429, "slow down") }, 20 * time.Second, true,
		},

		"the look at it is refused at the end": {
			"stopped", time.Hour, func(c *cloud) { c.intercept["get"] = late(2, 403, denied) }, 20 * time.Second, false,
		},
		"the purge is refused at the end": {
			"stopped", time.Hour, func(c *cloud) { c.intercept["purge"] = late(1, 403, denied) }, 20 * time.Second, false,
		},
		"the look at the task is refused at the end": {
			"stopped", time.Hour, func(c *cloud) { c.intercept["task"] = late(1, 403, denied) }, 20 * time.Second, false,
		},
		"Krystal fails at the end": {
			"stopped", time.Hour, func(c *cloud) { c.intercept["get"] = late(2, 500, "") }, 20 * time.Second, false,
		},

		"in the first request": {
			"stopped", time.Hour, func(c *cloud) { c.intercept["get"] = hang(1) }, 20 * time.Second, false,
		},
		"in the first delay": {
			"stopped", time.Hour, func(c *cloud) { c.intercept["get"] = limited(1) }, 20 * time.Second, false,
		},
		"in the request to delete it": {
			"stopped", time.Hour, func(c *cloud) { c.intercept["delete"] = hang(1) }, 20 * time.Second, false,
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c, d := newCloud(t)
				m := c.add(newName(), tt.state, tt.age)
				if tt.prepare != nil {
					tt.prepare(c)
				}
				err := d.Delete(limit(t, tt.time), m.id)
				if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, compute.ErrDeleting) != tt.want {
					t.Errorf("error = %v, want the end of the context, and that it needs more time: %v", err, tt.want)
				}
			})
		})
	}

	t.Run("refused after the deletion", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			c, d := newCloud(t)
			m := c.add(newName(), "stopped", time.Hour)
			c.intercept["purge"] = always(403, `{"error":{"code":"permission_denied"}}`)
			err := d.Delete(limit(t, time.Minute), m.id)
			if err == nil || errors.Is(err, compute.ErrDeleting) {
				t.Errorf("error = %v, want only that the purge was refused", err)
			}
		})
	})
}

// The error must not name a reason that is over.
func TestDeleteReason(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, d := newCloud(t)
		m := c.add(newName(), "allocating", time.Minute)
		c.intercept["get"] = func(n int, next exchange, _ *http.Request) (*http.Response, error) {
			if n == 2 {
				m.state = "stopped"
			}
			return next()
		}
		err := d.Delete(limit(t, pollInterval+time.Second), m.id)
		if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "purge") ||
			strings.Contains(err.Error(), "not booted") {
			t.Errorf("error = %v, want only that the purge has not ended", err)
		}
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
		name := m.hostname
		wantList(t, d, map[string]compute.State{name: compute.StateStopped})
		m.hostname = "renamed" // The driver knows the machine now.
		found := wantList(t, d, map[string]compute.State{name: compute.StateStopped})
		if got := c.count("disks"); got != 1 {
			t.Errorf("%d requests for disks, want 1", got)
		}
		deleteAll(t, d, found[name].ID)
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
		c.intercept["delete"] = loseAnswer
		if err := d.Delete(limit(t, time.Minute), m.id); !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Errorf("error = %v, want the lost connection", err)
		}
		deleteAll(t, d, m.id)
		c.wantEmpty()
	})
}

func TestDeleteRefusesOtherMachines(t *testing.T) {
	for name, change := range otherMachines {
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

// The pool repeats a deletion that failed, although List does not return the machine
// anymore.
func TestDeleteAfterTakeover(t *testing.T) {
	for name, change := range otherMachines {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c, d := newCloud(t)
				m := c.add(newName(), "stopped", time.Hour)
				wantList(t, d, map[string]compute.State{m.hostname: compute.StateStopped})
				c.intercept["delete"] = first(1, 500, "")
				if err := d.Delete(limit(t, time.Minute), m.id); err == nil {
					t.Fatal("no error")
				}

				change(m)
				m.hostname, m.foreign = "renamed", true
				for range 2 {
					pass(time.Second)
					wantList(t, d, nil)
					if err := d.Delete(limit(t, time.Minute), m.id); !errors.Is(err, errNotOurs) {
						t.Errorf("error = %v, want one that says that the machine is not ours", err)
					}
					m.deleted = time.Now()
				}
				if got := c.count("purge"); got != 0 {
					t.Errorf("%d purges, want none", got)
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
		"no group": {
			"get", 200, `{"virtual_machine":{"id":"vm_1","state":"stopped","created_at":1},"annotations":[]}`, true,
		},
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
				wantList(t, d, map[string]compute.State{m.hostname: compute.StateStopped})
				c.requests = nil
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
