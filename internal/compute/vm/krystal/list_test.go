package krystal

import (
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

// The pool deletes what List returns, so nothing else may be in it. All of these
// have the annotation.
func TestListOnlyOwnMachines(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, d := newCloud(t)
		c.pageSize = 2
		ours := []*fakeVM{c.add(newName(), "started", time.Hour), nil}
		c.add(newName(), "stopped", time.Hour).group = "vmg_other"
		c.add(newName(), "stopped", time.Hour).group = ""
		c.add(otherConfig(), "stopped", time.Hour)
		c.add("onejob-daemon", "stopped", time.Hour)
		ours[1] = c.add(newName(), "stopped", time.Hour)

		wantList(t, d, map[string]compute.State{
			ours[0].hostname: compute.StateRunning, ours[1].hostname: compute.StateStopped,
		})
		c.noTotal = true
		wantList(t, d, map[string]compute.State{
			ours[0].hostname: compute.StateRunning, ours[1].hostname: compute.StateStopped,
		})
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

// The pool forgets machines that are missing, so List must fail instead.
func TestListIsNeverPartial(t *testing.T) {
	const page = `"pagination":{"total_pages":1}}`
	machine := func(id, fields string) string {
		return `{"virtual_machine":{"id":"` + id + `",` + fields + `}}`
	}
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
		"another machine":              {"get", 1, 200, machine("vm_9", `"hostname":"a","state":"started","created_at":1`)},
		"no host name":                 {"get", 1, 200, machine("vm_1", `"state":"started","created_at":1`)},
		"no state":                     {"get", 1, 200, machine("vm_1", `"hostname":"a","created_at":1`)},
		"no creation time":             {"get", 1, 200, machine("vm_1", `"hostname":"a","state":"started"`)},
		"trash fails":                  {"trash", 1, 500, ""},
		"trash missing":                {"trash", 1, 200, "{" + page},
		"trash object without machine": {"trash", 1, 200, `{"trash_objects":[{"object_type":"VirtualMachine"}],` + page},
		"disks fail":                   {"disks", 1, 500, ""},
		"disks missing":                {"disks", 1, 200, "{" + page},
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
