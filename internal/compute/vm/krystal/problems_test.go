package krystal

import (
	"fmt"
	"net/http"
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

// A check is not repeated once its outcome is certain. What it found before Krystal accepted
// a request that shows otherwise must therefore not come back after that.
func TestProblemsOfLateChecks(t *testing.T) {
	// held answers the request with that number 10 seconds late.
	held := func(number int, late exchange) func(int, exchange, *http.Request) (*http.Response, error) {
		return func(n int, next exchange, _ *http.Request) (*http.Response, error) {
			if n != number {
				return next()
			}
			time.Sleep(10 * time.Second)
			if late == nil {
				return next()
			}
			return late()
		}
	}
	refuse := func() (*http.Response, error) { return refusal(403, "invalid_api_token", nil), nil }
	for name, tt := range map[string]struct {
		op      string // the request of the check
		number  int
		answer  exchange // or nil for the usual one
		prepare time.Duration
		// build is when Krystal gets to the request for a machine of the variant.
		build   time.Duration
		variant string
		want    []string
	}{
		"about all machines": {
			op: "data center", number: 1, answer: refuse, build: 5 * time.Second, variant: "small",
		},
		"about the variant": {op: "packages", number: 1, build: 5 * time.Second, variant: "large"},
		"about another variant": {
			op: "packages", number: 1, build: 5 * time.Second, variant: "small", want: []string{`"gone"`},
		},
		// The creation is at its own look at the groups before that.
		"about the groups": {
			op: "security groups", number: 2, answer: refuse, prepare: 15 * time.Second,
			build: 20 * time.Second, variant: "small",
		},
		"that began after it": {
			op: "data center", number: 1, answer: refuse, prepare: 5 * time.Second, build: time.Second,
			variant: "small", want: []string{"Krystal refused a request: "},
		},
		"about the groups that began after it": {
			op: "security groups", number: 2, answer: refuse, prepare: 15 * time.Second,
			build: time.Second, variant: "small", want: []string{"the groups are not ready: "},
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c, _ := newCloud(t)
				cfg := testConfig()
				cfg.Variants = map[string]Variant{"small": {"pkg-small", "ubuntu"}, "large": {"pkg-small", "ubuntu"}}
				if tt.op == "packages" {
					cfg.Variants["large"] = Variant{"gone", "ubuntu"}
				}
				d := c.driverWith(cfg)
				began := time.Now()
				c.intercept[tt.op] = held(tt.number, tt.answer)
				c.intercept["create"] = func(_ int, next exchange, _ *http.Request) (*http.Response, error) {
					time.Sleep(time.Until(began.Add(tt.build)))
					return next()
				}
				go func() {
					time.Sleep(tt.prepare)
					d.Prepare(t.Context())
				}()
				req := createRequest()
				req.Variant = tt.variant
				if _, err := d.Create(limit(t, createTimeout), req); err != nil {
					t.Error(err)
				}
				pass(time.Hour)
				wantProblems(t, d, "long after both", tt.want...)
			})
		})
	}
}

// Nothing repeats a refusal until a job needs the next machine.
func TestProblemsOfOldGroups(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, d := newAutomatic(t)
		c.intercept["groups"] = always(403, `{"error":{"code":"permission_denied"}}`)
		d.Prepare(t.Context())
		pass(2 * time.Hour)
		wantProblems(t, d, "after a while", "the groups are not ready: ")
		if got := d.Problems(); !strings.HasSuffix(got[0], " (checked 2h ago)") {
			t.Errorf("problems = %q, want how old it is", got)
		}
		if _, err := d.Create(limit(t, createTimeout), createRequest()); err == nil {
			t.Error("no error")
		}
		pass(time.Minute)
		if got := d.Problems(); len(got) != 1 || !strings.HasSuffix(got[0], " (checked 1m ago)") {
			t.Errorf("after another attempt: problems = %q", got)
		}
	})
}
