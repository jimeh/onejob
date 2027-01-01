package krystal

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jimeh/onejob/internal/compute"
)

func otherConfig() string {
	return compute.NewName(compute.ConfigTag("two"), compute.SetTag("ci", "set"))
}

// otherMachines change a machine of the compute config to one that does not belong
// to it. All of them still have a host name of the compute config, and the
// annotation by which the list is filtered.
var otherMachines = map[string]func(*fakeVM){
	"another installation": func(v *fakeVM) {
		v.group, v.annotations["onejob-installation"] = "vmg_other", otherInstallation
	},
	"no installation and no group": func(v *fakeVM) {
		delete(v.annotations, "onejob-installation")
		v.group = ""
	},
	"no name":        func(v *fakeVM) { delete(v.annotations, "onejob-name") },
	"another config": func(v *fakeVM) { v.annotations["onejob-name"] = otherConfig() },
	"another format": func(v *fakeVM) { v.annotations["onejob-name"] = "onejob-daemon" },
}

// The pool deletes what List returns, so nothing else may be in it.
func TestListOnlyOwnMachines(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, d := newCloud(t)
		c.pageSize = 2
		ours := []*fakeVM{c.add(newName(), "started", time.Hour), nil}
		for _, change := range otherMachines {
			change(c.add(newName(), "stopped", time.Hour))
		}
		ours[1] = c.add(newName(), "stopped", time.Hour)

		wantList(t, d, map[string]compute.State{
			ours[0].hostname: compute.StateRunning, ours[1].hostname: compute.StateStopped,
		})
	})
}

// The pool deletes what List returns, so this decides which machines are deleted.
func TestOwnership(t *testing.T) {
	for name, tt := range map[string]struct {
		configured   bool // the config has the group groupID
		installation string
		group        string
		ours         bool
	}{
		"automatic, ours without a group":       {false, installation, "", true},
		"automatic, ours in another group":      {false, installation, "vmg_other", true},
		"automatic, of an older version":        {false, "", groupID, false},
		"automatic, of another installation":    {false, otherInstallation, groupID, false},
		"configured, ours without a group":      {true, installation, "", true},
		"configured, ours in another group":     {true, installation, "vmg_other", true},
		"configured, of an older version":       {true, "", groupID, true},
		"configured, of a replaced key":         {true, otherInstallation, groupID, true},
		"configured, of another installation":   {true, otherInstallation, "vmg_other", false},
		"configured, older in another group":    {true, "", "vmg_other", false},
		"configured, older one without a group": {true, "", "", false},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c, d := newCloud(t)
				if !tt.configured {
					d = c.driverWith(automatic())
				}
				m := c.add(newName(), "stopped", time.Hour)
				m.group, m.annotations["onejob-installation"] = tt.group, tt.installation
				if tt.installation == "" {
					delete(m.annotations, "onejob-installation")
				}
				m.foreign = !tt.ours

				want := map[string]compute.State{}
				if tt.ours {
					want[m.hostname] = compute.StateStopped
				}
				wantList(t, d, want)
				err := d.Delete(limit(t, time.Minute), m.id)
				if tt.ours && (err != nil || m.exists()) || !tt.ours && !errors.Is(err, errNotOurs) {
					t.Errorf("Delete = %v, the machine exists: %v", err, m.exists())
				}
				warnings := 0
				if !tt.ours && !tt.configured {
					warnings = 1
				}
				c.wantLogged("level=WARN", warnings)
			})
		})
	}
}

// Two installations can have a compute config with the same name by accident.
func TestTwoInstallations(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, d := newAutomatic(t)
		cfg := automatic()
		cfg.Installation = otherInstallation
		other := c.driverWith(cfg)
		ours, theirs := create(t, d), create(t, other)
		if c.vms[0].group == c.vms[1].group {
			t.Errorf("both use the group %q", c.vms[0].group)
		}
		wantList(t, other, map[string]compute.State{theirs.Name: compute.StatePending})
		if err := other.Delete(limit(t, time.Minute), ours.ID); !errors.Is(err, errNotOurs) {
			t.Errorf("error = %v, want one that says that the machine is not theirs", err)
		}

		c.add(newName(), "started", time.Hour).annotations["onejob-installation"] = otherInstallation
		for _, tt := range []struct {
			wait     time.Duration
			warnings int
		}{{10 * time.Minute, 1}, {59 * time.Minute, 1}, {time.Minute, 2}} {
			pass(tt.wait)
			wantList(t, d, map[string]compute.State{ours.Name: compute.StateRunning})
			c.wantLogged("installation="+otherInstallation+" count=2", tt.warnings)
		}
		c.wantLogged(theirs.Name, 2)
	})
}

func TestListTrash(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, d := newCloud(t)
		c.pageSize = 2
		running := c.add(newName(), "started", time.Hour)
		c.otherTrash = []any{map[string]any{
			"id": "trash_9", "object_id": "disk_9", "object_type": "Disk",
		}}
		wantList(t, d, map[string]compute.State{running.hostname: compute.StateRunning})
		if got := c.count("disks"); got != 0 {
			t.Errorf("%d requests for disks without a machine in the trash", got)
		}

		for _, name := range []string{otherConfig(), "onejob-daemon"} {
			c.add(name, "stopped", time.Hour).deleted = time.Now()
		}
		trashed := c.add(newName(), "stopped", time.Hour)
		trashed.deleted = time.Now()
		got := wantList(t, d, map[string]compute.State{
			running.hostname: compute.StateRunning, trashed.hostname: compute.StateStopped,
		})[trashed.hostname]
		if got.ID != trashed.id || !got.CreatedAt.Equal(time.Now()) {
			t.Errorf("got %+v, want %s, created now", got, trashed.id)
		}

		// Only a machine in the trash needs a name there. A new driver does not know
		// the other machine in the trash.
		c.intercept["disks"] = always(200, `{"disk":[{"virtual_machine_disk":null},`+
			`{"virtual_machine_disk":{"virtual_machine":{"id":"vm_9","fqdn":""}}}],`+
			`"pagination":{"total_pages":1,"total":2}}`)
		wantList(t, c.driver(), map[string]compute.State{running.hostname: compute.StateRunning})
	})
}

// A machine can move between two requests of the same List.
func TestListWhileMachinesMove(t *testing.T) {
	toTrash := func(v *fakeVM) { v.deleted = time.Now() }
	for name, tt := range map[string]struct {
		before string // the operation before which the machine moves
		move   func(*fakeVM)
		found  bool
	}{
		"to the trash before its details": {"get", toTrash, true},
		"to the trash after its details":  {"trash", toTrash, true},
		"gone before its details":         {"get", func(v *fakeVM) { v.gone = time.Now() }, false},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c, d := newCloud(t)
				moving := c.add(newName(), "started", time.Hour)
				c.intercept[tt.before] = func(_ int, next exchange, _ *http.Request) (*http.Response, error) {
					tt.move(moving)
					return next()
				}
				want := make(map[string]compute.State)
				if tt.found {
					want[moving.hostname] = compute.StateStopped
				}
				wantList(t, d, want)
			})
		})
	}
}

// A machine that disappears between two pages moves another one out of view.
func TestListWhilePagesMove(t *testing.T) {
	for name, tt := range map[string]struct {
		op      string
		noTotal bool // in that list only
	}{
		"machines": {"list", false}, "machines without total": {"list", true},
		"trash": {"trash", false}, "trash without total": {"trash", true},
		"disks": {"disks", false}, "disks without total": {"disks", true},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c, d := newCloud(t)
				c.pageSize = 2
				if tt.noTotal {
					c.noTotal = tt.op
				}
				want := make(map[string]compute.State)
				for range 5 {
					m := c.add(newName(), "started", time.Hour)
					want[m.hostname] = compute.StateRunning
					if tt.op != "list" {
						m.deleted = time.Now()
						want[m.hostname] = compute.StateStopped
					}
				}
				c.intercept[tt.op] = func(n int, next exchange, _ *http.Request) (*http.Response, error) {
					if n == 2 {
						c.vms[0].gone = time.Now()
					}
					return next()
				}
				machines, err := d.List(limit(t, time.Minute))
				if err == nil || !strings.Contains(err.Error(), "entries instead of") || machines != nil {
					t.Errorf("List = %v, %v, want only an error about the number of entries", machines, err)
				}
				if got := c.requests[len(c.requests)-1].op; got != tt.op {
					t.Errorf("the list of %s failed, want that of %s", got, tt.op)
				}
				c.vms[0].gone, c.noTotal = time.Now(), ""
				delete(want, c.vms[0].hostname)
				wantList(t, d, want)
			})
		})
	}
}

// The pool forgets machines that are missing, so List must fail instead.
func TestListIsNeverPartial(t *testing.T) {
	const page = `"pagination":{"total_pages":1,"total":1}}`
	machine := func(id, fields string) string {
		return `{"virtual_machine":{"id":"` + id + `",` + fields + `},"annotations":[]}`
	}
	const complete = `{"virtual_machine":{"id":"vm_1","group":null,"state":"started","created_at":1}`
	disk := func(fields string) string { return `{"disk":[{"id":"disk_9"` + fields + `}],` + page }
	for name, tt := range map[string]struct {
		op     string
		only   int // the number of the request that has another answer
		status int
		body   string
	}{
		"second page fails":            {"list", 2, 500, ""},
		"second machine fails":         {"get", 2, 500, ""},
		"unknown 404":                  {"get", 1, 404, `{"error":{"code":"route_not_found"}}`},
		"list missing":                 {"list", 1, 200, "{" + page},
		"list null":                    {"list", 1, 200, `{"virtual_machines":null,` + page},
		"machine without ID":           {"list", 1, 200, `{"virtual_machines":[{}],` + page},
		"another machine":              {"get", 1, 200, machine("vm_9", `"group":null,"state":"started","created_at":1`)},
		"annotations missing":          {"get", 1, 200, complete + "}"},
		"annotations null":             {"get", 1, 200, complete + `,"annotations":null}`},
		"no state":                     {"get", 1, 200, machine("vm_1", `"group":null,"created_at":1`)},
		"no creation time":             {"get", 1, 200, machine("vm_1", `"group":null,"state":"started"`)},
		"no group":                     {"get", 1, 200, machine("vm_1", `"state":"started","created_at":1`)},
		"group without ID":             {"get", 1, 200, machine("vm_1", `"group":{},"state":"started","created_at":1`)},
		"trash fails":                  {"trash", 1, 500, ""},
		"trash missing":                {"trash", 1, 200, "{" + page},
		"trash object without machine": {"trash", 1, 200, `{"trash_objects":[{"object_type":"VirtualMachine"}],` + page},
		"disks fail":                   {"disks", 1, 500, ""},
		"disks missing":                {"disks", 1, 200, "{" + page},
		"disk without attachment":      {"disks", 1, 200, disk("")},
		"disk without machine":         {"disks", 1, 200, disk(`,"virtual_machine_disk":{}`)},
		"disk with machine null":       {"disks", 1, 200, disk(`,"virtual_machine_disk":{"virtual_machine":null}`)},
		"disk with machine without ID": {"disks", 1, 200, disk(`,"virtual_machine_disk":{"virtual_machine":{"fqdn":"a"}}`)},
		"trashed machine without name": {"disks", 1, 200, disk(`,"virtual_machine_disk":{"virtual_machine":{"id":"vm_3"}}`)},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c, d := newCloud(t)
				c.pageSize = 1
				c.add(newName(), "started", time.Hour)
				c.add(newName(), "started", time.Hour)
				c.add(newName(), "stopped", time.Hour).deleted = time.Now()
				c.intercept[tt.op] = func(n int, next exchange, _ *http.Request) (*http.Response, error) {
					if n == tt.only {
						return text(tt.status, tt.body), nil
					}
					return next()
				}
				machines, err := d.List(limit(t, time.Minute))
				if err == nil || !strings.HasPrefix(err.Error(), "krystal: ") || machines != nil {
					t.Errorf("List = %v, %v, want only an error", machines, err)
				}
			})
		})
	}
}

func TestListRequests(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, d := newCloud(t)
		want := make(map[string]compute.State)
		for range 20 {
			want[c.add(newName(), "started", time.Hour).hostname] = compute.StateRunning
		}
		wantList(t, d, want)
		if got := c.count(""); got != 22 {
			t.Errorf("%d requests, want 22", got)
		}
	})
}

// Someone can change the host name of a machine at Krystal, but it still costs
// money and may have a job.
func TestHostNameChanged(t *testing.T) {
	for name, restart := range map[string]bool{"same process": false, "after a restart": true} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c, d := newCloud(t)
				name := newName()
				m := c.add(name, "started", time.Hour)
				wantList(t, d, map[string]compute.State{name: compute.StateRunning})
				if restart {
					d = c.driver()
				}
				m.hostname = "renamed"
				wantList(t, d, map[string]compute.State{name: compute.StateRunning})
				m.state = "stopped"
				got := wantList(t, d, map[string]compute.State{name: compute.StateStopped})[name]
				if got.ID != m.id {
					t.Errorf("ID = %q, want %q", got.ID, m.id)
				}
				if err := d.Delete(limit(t, time.Minute), m.id); err != nil {
					t.Errorf("Delete: %v", err)
				}
				c.wantEmpty()
			})
		})
	}
}

// The driver must recognize a machine until it is gone, however long that takes and
// whatever happens to others.
func TestHostNameChangedInTrash(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, d := newCloud(t)
		name := newName()
		m := c.add(name, "started", 0)
		want := map[string]compute.State{name: compute.StateRunning}
		wantList(t, d, want)
		passHours := func() {
			for range 9 {
				pass(20 * time.Minute)
				want[c.add(newName(), "started", 0).hostname] = compute.StateRunning
				wantList(t, d, want)
			}
		}
		passHours()

		m.hostname = "renamed"
		cutOff := func(after time.Duration) {
			t.Helper()
			err := d.Delete(limit(t, after), m.id)
			if !errors.Is(err, context.DeadlineExceeded) || m.deleted.IsZero() || !m.exists() {
				t.Fatalf("error = %v, want a deletion that is cut off in the trash", err)
			}
		}
		cutOff(10 * time.Second)
		want[name] = compute.StateStopped
		wantList(t, d, want)
		passHours()

		cutOff(purgeTime - time.Second)
		if m.hasDisk() {
			t.Fatal("the machine still has its disk")
		}
		wantList(t, d, want)
		if got := c.count("disks"); got != 0 {
			t.Errorf("%d requests for disks, want none", got)
		}

		if err := d.Delete(limit(t, time.Minute), m.id); err != nil {
			t.Errorf("Delete: %v", err)
		}
		delete(want, name)
		wantList(t, d, want)
	})
}

// Krystal does not keep the annotation unique. What the driver knows about one
// machine must not count for another one.
func TestSameName(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, d := newCloud(t)
		name := newName()
		old, young := c.add(name, "started", time.Hour), c.add(name, "stopped", time.Minute)
		states := func() map[string]compute.State {
			t.Helper()
			machines, err := d.List(limit(t, time.Minute))
			if err != nil {
				t.Fatal(err)
			}
			got := make(map[string]compute.State)
			for _, m := range machines {
				if m.Name != name {
					t.Errorf("%s has the name %q, want %q", m.ID, m.Name, name)
				}
				got[m.ID] = m.State
			}
			return got
		}
		states()
		pass(time.Second)
		want := map[string]compute.State{old.id: compute.StateRunning, young.id: compute.StatePending}
		if got := states(); !maps.Equal(got, want) {
			t.Errorf("List = %v, want %v", got, want)
		}

		for _, m := range []*fakeVM{old, young} {
			m.hostname, m.deleted = "renamed-"+m.id, time.Now()
			want[m.id] = compute.StateStopped
		}
		if got := states(); !maps.Equal(got, want) {
			t.Errorf("List = %v, want %v", got, want)
		}
	})
}

// Someone can take a machine over and rename it. What the driver knew before must
// not count anymore once it saw that, also if the machine is in the trash later.
func TestMachineTakenOver(t *testing.T) {
	changes := maps.Clone(otherMachines)
	changes["no annotations"] = func(v *fakeVM) { clear(v.annotations) }
	for name, change := range changes {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c, d := newCloud(t)
				m := c.add(newName(), "started", time.Hour)
				wantList(t, d, map[string]compute.State{m.hostname: compute.StateRunning})

				pass(time.Second)
				change(m)
				m.hostname, m.foreign = "renamed", true
				wantList(t, d, nil)

				pass(time.Second)
				m.deleted = time.Now()
				for _, listed := range wantList(t, d, nil) {
					deleteAll(t, d, listed.ID) // like the pool
				}
			})
		})
	}
}

// The same List can see first that the machine belongs to someone else, and then that
// it is in the trash.
func TestMachineTakenOverDuringList(t *testing.T) {
	for name, change := range otherMachines {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c, d := newCloud(t)
				m := c.add(newName(), "started", time.Hour)
				wantList(t, d, map[string]compute.State{m.hostname: compute.StateRunning})

				pass(time.Second)
				change(m)
				m.hostname = "renamed"
				c.intercept["trash"] = func(_ int, next exchange, _ *http.Request) (*http.Response, error) {
					m.deleted = time.Now()
					return next()
				}
				wantList(t, d, nil)
			})
		})
	}
}

// A build shows which machine it made, but not whose it is now.
func TestMachineTakenOverDuringCreate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, d := newCloud(t)
		c.intercept["build"] = always(200, `{"virtual_machine_build":{"id":"build_vm_1","state":"building"}}`)
		created := make(chan struct{})
		go func() {
			defer close(created)
			if _, err := d.Create(limit(t, createTimeout), createRequest()); err == nil {
				t.Error("Create returned a machine of someone else")
			}
		}()
		pass(existsAfter + time.Second)
		m := c.vms[0]
		wantList(t, d, map[string]compute.State{m.hostname: compute.StatePending})

		pass(time.Second)
		clear(m.annotations)
		m.hostname, m.foreign = "renamed", true
		release := make(chan struct{})
		c.intercept["trash"] = func(_ int, next exchange, _ *http.Request) (*http.Response, error) {
			<-release
			return next()
		}
		listed := make(chan struct{})
		go func() {
			defer close(listed)
			wantList(t, d, nil)
		}()
		synctest.Wait()
		// Create reads the build until it shows the machine, and only then the list.
		delete(c.intercept, "build")
		lists := c.count("list")
		pass(pollInterval)
		if c.count("list") == lists {
			t.Error("Create has not learned the ID of the machine")
		}
		delete(c.intercept, "trash")
		close(release)
		<-listed

		m.deleted = time.Now()
		for _, found := range wantList(t, d, nil) {
			deleteAll(t, d, found.ID) // like the pool
		}
		<-created
	})
}

// A List that fails does not prove anything about the machines that it did not see.
func TestFailedListForgetsNothing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, d := newCloud(t)
		name := newName()
		m := c.add(name, "started", time.Hour)
		wantList(t, d, map[string]compute.State{name: compute.StateRunning})

		pass(time.Second)
		m.hostname, m.deleted = "renamed", time.Now()
		c.intercept["trash"] = always(500, "")
		if _, err := d.List(limit(t, time.Minute)); err == nil {
			t.Fatal("no error")
		}
		delete(c.intercept, "trash")
		wantList(t, d, map[string]compute.State{name: compute.StateStopped})
	})
}

// A List that takes long can miss a machine that another call recognizes
// meanwhile.
func TestSlowListForgetsNothingNew(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, d := newCloud(t)
		release := make(chan struct{})
		c.intercept["list"] = func(n int, next exchange, _ *http.Request) (*http.Response, error) {
			resp, err := next()
			if n == 1 {
				<-release
			}
			return resp, err
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			wantList(t, d, nil)
		}()
		pass(time.Second)
		name := newName()
		m := c.add(name, "started", 0)
		wantList(t, d, map[string]compute.State{name: compute.StateRunning})
		pass(time.Second)
		close(release)
		<-done

		m.hostname, m.deleted = "renamed", time.Now()
		wantList(t, d, map[string]compute.State{name: compute.StateStopped})
	})
}

// The host name only counts for a machine that the driver does not know, also if
// it looks like the name of another machine.
func TestKnownAndUnknownInTrash(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, d := newCloud(t)
		name := newName()
		known := c.add(name, "started", time.Hour)
		wantList(t, d, map[string]compute.State{name: compute.StateRunning})

		known.hostname, known.deleted = newName(), time.Now()
		unknown := c.add(newName(), "stopped", time.Hour)
		unknown.deleted = time.Now()
		got := wantList(t, d, map[string]compute.State{
			name: compute.StateStopped, unknown.hostname: compute.StateStopped,
		})
		if got[name].ID != known.id || got[unknown.hostname].ID != unknown.id {
			t.Errorf("got %v, want %s and %s", got, known.id, unknown.id)
		}
	})
}

// Another call can recognize a machine while List waits for the disks.
func TestRecognizedWhileDisksAreListed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, d := newCloud(t)
		name := newName()
		m := c.add(name, "started", time.Hour)
		m.hostname = newName()
		release := map[string]chan struct{}{"get": make(chan struct{}), "disks": make(chan struct{})}
		for op, released := range release {
			c.intercept[op] = func(_ int, next exchange, _ *http.Request) (*http.Response, error) {
				resp, err := next()
				<-released
				return resp, err
			}
		}
		want := map[string]compute.State{name: compute.StateStopped}
		list := func() chan struct{} {
			done := make(chan struct{})
			go func() {
				defer close(done)
				wantList(t, d, want)
			}()
			synctest.Wait()
			return done
		}
		recognizes := list()
		m.deleted = time.Now()
		waits := list()
		if c.count("get") != 1 || c.count("disks") != 1 {
			t.Fatal("the lists do not wait for the machine and for the disks")
		}
		close(release["get"])
		<-recognizes
		close(release["disks"])
		<-waits
		wantList(t, d, want)
	})
}
