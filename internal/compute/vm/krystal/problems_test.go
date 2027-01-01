package krystal

import (
	"fmt"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// wantProblems compares the problems with texts that each must have, in order.
func wantProblems(t *testing.T, d *Driver, when string, want ...string) {
	t.Helper()
	got := d.Problems()
	fine := len(got) == len(want)
	for i := 0; fine && i < len(want); i++ {
		fine = strings.Contains(got[i], want[i])
	}
	if !fine || strings.Contains(strings.Join(got, ""), tokenCanary) {
		t.Errorf("%s: problems = %q, want %q", when, got, want)
	}
}

func TestProblemsOfGroups(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, d := newAutomatic(t)
		c.intercept["groups"] = always(503, "")
		go d.Prepare(t.Context())
		pass(time.Second)
		wantProblems(t, d, "while it fails", "the groups are not ready: ")
		c.mu.Lock()
		delete(c.intercept, "groups")
		c.mu.Unlock()
		pass(time.Hour)
		wantProblems(t, d, "after it works again")
	})
}

func TestProblemsOfSettings(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, _ := newCloud(t)
		cfg := testConfig()
		cfg.DataCenter = "nowhere"
		cfg.Variants = map[string]Variant{
			"small": {"pkg-small", "ubuntu"}, "large": {"gone", "ubuntu"}, "old": {"pkg-small", "debian"},
		}
		d := c.driverWith(cfg)
		wantProblems(t, d, "before the check")
		d.Prepare(t.Context())
		pass(2 * time.Hour)
		requests := c.count("")
		wantProblems(t, d, "after the check", "(checked 2h ago)", "network is in the data center", `"gone"`, `"debian"`)
		if got := c.count("") - requests; got != 0 {
			t.Errorf("%d requests, want none", got)
		}
		// The cloud of the tests takes every data center.
		d.noteAccepted("old")
		wantProblems(t, d, "after Krystal accepted a machine", `"gone"`)
		d.noteAccepted("large")
		wantProblems(t, d, "after it accepted the other one")
	})
}

func TestCreateClearsProblems(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, d := newCloud(t)
		c.intercept["data center"] = always(403, `{"error":{"code":"invalid_api_token"}}`)
		d.Prepare(t.Context())
		wantProblems(t, d, "after the check", "Krystal refused a request: ")
		create(t, d)
		wantProblems(t, d, "after a creation")
	})
}

// A scope that only the checks need is no problem, and one answer for all of them is one.
func TestProblemsOfToken(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, d := newCloud(t)
		c.intercept["packages"] = always(403, `{"error":{"code":"scope_not_granted","detail":{"scopes":["packages"]}}}`)
		d.Prepare(t.Context())
		wantProblems(t, d, "without a scope")
		for _, op := range []string{"security groups", "data center", "networks", "group", "packages", "disk templates"} {
			c.intercept[op] = always(403, `{"error":{"code":"invalid_api_token"}}`)
		}
		d = c.driver()
		d.Prepare(t.Context())
		wantProblems(t, d, "with a wrong token", "invalid_api_token")
	})
}

func TestProblemsOfUncertainChecks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, d := newCloud(t)
		c.intercept["packages"] = first(1, 503, "")
		c.intercept["data center"] = first(1, 502, "")
		go d.Prepare(t.Context())
		pass(time.Second)
		wantProblems(t, d, "before another attempt", "cannot check all settings yet")
		pass(time.Hour)
		wantProblems(t, d, "after it")
	})
}

func TestProblemsOfStrangers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, d := newAutomatic(t)
		list := func() {
			t.Helper()
			if _, err := d.List(t.Context()); err != nil {
				t.Fatal(err)
			}
		}
		for range 5 {
			c.add(newName(), "started", time.Hour).annotations["onejob-installation"] = otherInstallation
		}
		wantProblems(t, d, "before the list")
		list()
		wantProblems(t, d, "after it", "another SSH key made them (5): ")
		if got := d.Problems()[0]; !strings.HasSuffix(got, " and 2 more") || strings.Count(got, "onejob-") != 3 {
			t.Errorf("problem = %q, want 3 names", got)
		}

		// A list that fails knows nothing.
		c.intercept["list"] = always(503, "")
		if _, err := d.List(limit(t, time.Minute)); err == nil {
			t.Error("no error")
		}
		wantProblems(t, d, "after a list that failed", fmt.Sprintf("(%d)", 5))
		delete(c.intercept, "list")

		c.mu.Lock()
		c.vms = nil
		c.mu.Unlock()
		list()
		wantProblems(t, d, "after they are gone")
	})
}

// What the old driver found is about settings that are not in use anymore.
func TestProblemsAfterTakeover(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, old := newAutomatic(t)
		c.intercept["packages"] = always(403, `{"error":{"code":"invalid_api_token"}}`)
		old.Prepare(t.Context())
		wantProblems(t, old, "the old one", "invalid_api_token")
		next, succeed := c.successor(old)
		succeed()
		wantProblems(t, next, "the new one")
	})
}
