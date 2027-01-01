package krystal

import (
	"errors"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jimeh/onejob/internal/compute"
)

// successor returns a driver that lets another address connect, and takes over from the
// old one when succeed is called. The cloud expects the new rule once it was changed.
func (c *cloud) successor(old *Driver) (next *Driver, succeed func()) {
	cfg := automatic()
	cfg.AllowedSources = []netip.Prefix{netip.MustParsePrefix("198.51.100.7/32")}
	c.intercept["update rule"] = func(_ int, next exchange, _ *http.Request) (*http.Response, error) {
		c.mu.Lock()
		c.rule = strings.Replace(wantedRule, "203.0.113.10", "198.51.100.7", 1)
		c.mu.Unlock()
		return next()
	}
	next = c.driverWith(cfg)
	return next, func() { next.Succeed(old) }
}

func TestSucceedWithAnotherToken(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, old := newAutomatic(t)
		young := create(t, old)
		c.vms[0].state = "started" // Only the build shows that it is too early to delete it.

		cfg := automatic()
		cfg.Token = tokenCanary + "-2"
		next := c.driverWith(cfg)
		next.Succeed(old)
		start := time.Now()
		var calls sync.WaitGroup
		calls.Go(func() { create(t, next) })
		deleteAll(t, next, young.ID)
		calls.Wait()
		if got := c.times("create", start); got[1] != 0 {
			t.Errorf("the new driver requested a machine after %d seconds, want at once", got[1])
		}
		if c.leaked > 0 {
			t.Error("the machine of the old driver left a disk behind")
		}
	})
}

// The old driver goes on with everything but new machines.
func TestSuperseded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, old := newAutomatic(t)
		m := create(t, old)
		next, succeed := c.successor(old)
		succeed()
		create(t, next)
		builds, writes := c.count("create"), c.writes()

		pass(time.Minute) // What it knows about the groups is old enough to look again.
		if _, err := old.Create(limit(t, createTimeout), createRequest()); !errors.Is(err, compute.ErrNotCreated) {
			t.Errorf("error = %v, want ErrNotCreated", err)
		}
		old.Prepare(t.Context())
		c.wantLogged("WARN", 0)
		c.wantLogged("ERROR", 0)
		if c.count("create") != builds || c.writes() != writes {
			t.Errorf("the old driver sent %d requests for machines and changed the groups %d times",
				c.count("create")-builds, c.writes()-writes)
		}
		deleteAll(t, old, m.ID)
	})
}

// A machine is only requested when the new rule is there for 30 seconds, and the fake
// checks that too.
func TestSucceedDuringCreate(t *testing.T) {
	for name, tt := range map[string]struct {
		settled bool
		// operation is the one during which the new driver takes over, 5 seconds after it
		// began. It takes 20 seconds.
		operation string
		created   bool  // the old driver has sent its request already
		rule      int   // the second when the new driver changes the rule
		builds    []int // the seconds of the build requests
	}{
		"while the old one waits":             {false, "", false, 5, []int{35}},
		"while the old one looks":             {true, "rules", false, 20, []int{50}},
		"while the old one sends its request": {true, "create", true, 20, []int{0, 50}},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c, old := newAutomatic(t)
				if tt.settled {
					if _, err := old.prepare(t.Context()); err != nil {
						t.Fatal(err)
					}
					pass(time.Minute)
				}
				slow := true
				if tt.operation != "" {
					c.intercept[tt.operation] = func(_ int, next exchange, _ *http.Request) (*http.Response, error) {
						if slow {
							slow = false
							time.Sleep(20 * time.Second)
						}
						return next()
					}
				}
				next, succeed := c.successor(old)
				start := time.Now()
				var calls sync.WaitGroup
				calls.Go(func() {
					_, err := old.Create(limit(t, createTimeout), createRequest())
					if tt.created && err != nil || !tt.created && !errors.Is(err, compute.ErrNotCreated) {
						t.Errorf("error of the old driver = %v, want ErrNotCreated: %v", err, !tt.created)
					}
				})
				pass(5 * time.Second)
				succeed()
				create(t, next)
				calls.Wait()
				if got := c.times("update rule", start); !slices.Equal(got, []int{tt.rule}) {
					t.Errorf("rule changed after %v seconds, want %d", got, tt.rule)
				}
				if got := c.times("create", start); !slices.Equal(got, tt.builds) {
					t.Errorf("build requests after %v seconds, want %v", got, tt.builds)
				}
			})
		})
	}
}
