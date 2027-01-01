package krystal

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jimeh/onejob/internal/compute"
	"github.com/jimeh/onejob/internal/compute/vm"
)

// limit returns a context like the one that the pool passes.
func limit(t *testing.T, d time.Duration) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), d)
	t.Cleanup(cancel)
	return ctx
}

// pass lets time go by.
func pass(d time.Duration) {
	time.Sleep(d)
	synctest.Wait()
}

// wantList checks the names and states of the machines that List returns. It
// returns them by name.
func wantList(t *testing.T, d *Driver, want map[string]compute.State) map[string]vm.Machine {
	t.Helper()
	machines, err := d.List(limit(t, time.Minute))
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	got := make(map[string]vm.Machine)
	for _, m := range machines {
		got[m.Name] = m
		if state, ok := want[m.Name]; !ok || state != m.State {
			t.Errorf("List has %s as %q, want %q", m.Name, m.State, state)
		}
	}
	if len(machines) != len(want) {
		t.Errorf("List has %d machines, want %d", len(machines), len(want))
	}
	return got
}

func TestNew(t *testing.T) {
	for name, tt := range map[string]struct {
		change func(*Config)
		want   string // part of the error, or empty if the config is valid
	}{
		"valid":            {func(*Config) {}, ""},
		"no variants":      {func(c *Config) { c.Variants = nil }, ""},
		"name":             {func(c *Config) { c.Name = "" }, "name"},
		"token":            {func(c *Config) { c.Token = "" }, "token"},
		"token with space": {func(c *Config) { c.Token += "\n" }, "token"},
		"organization":     {func(c *Config) { c.Organization = "" }, "organization"},
		"installation":     {func(c *Config) { c.Installation = "" }, "installation"},
		"no group":         {func(c *Config) { c.Group = "" }, ""},
		"no group and no sources": {
			func(c *Config) { c.Group, c.AllowedSources = "", nil }, "allowed sources",
		},
		"no group and no port": {func(c *Config) { c.Group, c.Port = "", 0 }, "port"},
		"data center":          {func(c *Config) { c.DataCenter = "" }, "data center"},
		"network":              {func(c *Config) { c.Network = "" }, "network"},
		"name of a variant": {func(c *Config) {
			c.Variants = map[string]Variant{"": {"pkg", "disk"}}
		}, "name of a variant"},
		"package": {func(c *Config) {
			c.Variants = map[string]Variant{"small": {"", "disk"}}
		}, "package"},
		"disk template": {func(c *Config) {
			c.Variants = map[string]Variant{"small": {"pkg", ""}}
		}, "disk template"},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := testConfig()
			tt.change(&cfg)
			_, err := New(cfg)
			switch {
			case tt.want == "" && err != nil:
				t.Errorf("New: %v", err)
			case tt.want != "" && (err == nil || !strings.Contains(err.Error(), tt.want)):
				t.Errorf("error = %v, want one about the %s", err, tt.want)
			case err != nil && strings.Contains(err.Error(), tokenCanary):
				t.Errorf("the error has the token: %v", err)
			}
		})
	}
}

func TestState(t *testing.T) {
	const young, old = time.Minute, buildTime
	for name, tt := range map[string]struct {
		before string // a state that the driver saw a minute earlier
		state  string
		age    time.Duration
		want   compute.State
	}{
		"not booted yet":            {"", "stopped", young, compute.StatePending},
		"just not old enough":       {"", "stopped", old - time.Second, compute.StatePending},
		"old and stopped":           {"", "stopped", old, compute.StateStopped},
		"seen while it was stopped": {"stopped", "stopped", young, compute.StatePending},
		"stopped after its boot":    {"started", "stopped", young, compute.StateStopped},
		"stopped while it booted":   {"allocating", "stopped", young, compute.StateStopped},
		"unknown, then stopped":     {"new_state", "stopped", young, compute.StatePending},
		"unknown":                   {"", "new_state", old, compute.StatePending},
		"started":                   {"", "started", young, compute.StateRunning},
		"failed":                    {"", "failed", young, compute.StateStopped},
		"failed, then stopped":      {"failed", "stopped", young, compute.StateStopped},
		"starting":                  {"", "starting", young, compute.StatePending},
		"shutting down":             {"started", "shutting_down", old, compute.StatePending},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c, d := newCloud(t)
				m := c.add(newName(), tt.before, tt.age-time.Minute)
				if tt.before != "" {
					if _, err := d.List(t.Context()); err != nil {
						t.Fatal(err)
					}
				}
				pass(time.Minute)
				m.state = tt.state
				wantList(t, d, map[string]compute.State{m.hostname: tt.want})
			})
		})
	}
}

// The age of a machine must not depend on the local clock, nor on what this
// process knows about the machine.
func TestWrongClock(t *testing.T) {
	for name, tt := range map[string]struct {
		ahead  time.Duration
		noDate bool
	}{
		"Krystal is ahead":  {ahead: time.Hour},
		"Krystal is behind": {ahead: -time.Hour},
		"no header":         {noDate: true},
	} {
		t.Run(name+", after a restart", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c, d := newCloud(t)
				c.ahead, c.noDate = tt.ahead, tt.noDate
				m := create(t, d)
				if want := c.vms[0].created.Add(tt.ahead); !m.CreatedAt.Equal(want) {
					t.Errorf("CreatedAt = %v, want what Krystal says, %v", m.CreatedAt, want)
				}
				d = c.driver()
				wantList(t, d, map[string]compute.State{m.Name: compute.StatePending})
				deleteAll(t, d, m.ID)
				c.wantEmpty()
			})
		})

		t.Run(name+", after a lost answer", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c, d := newCloud(t)
				c.ahead, c.noDate = tt.ahead, tt.noDate
				c.intercept["create"] = loseAnswer
				req := createRequest()
				if _, err := d.Create(limit(t, createTimeout), req); !errors.Is(err, io.ErrUnexpectedEOF) {
					t.Fatalf("error = %v, want the lost connection", err)
				}
				pass(existsAfter)
				m := wantList(t, d, map[string]compute.State{req.Name: compute.StatePending})[req.Name]
				deleteAll(t, d, m.ID)
				c.wantEmpty()
			})
		})

		t.Run(name+", when it is old enough", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c, d := newCloud(t)
				c.ahead, c.noDate = tt.ahead, tt.noDate
				m := c.add(newName(), "stopped", buildTime-time.Second)
				wantList(t, d, map[string]compute.State{m.hostname: compute.StatePending})
				pass(time.Second)
				wantList(t, d, map[string]compute.State{m.hostname: compute.StateStopped})
				if err := d.Delete(limit(t, 30*time.Second), m.id); err != nil {
					t.Errorf("Delete: %v", err)
				}
				c.wantEmpty()
			})
		})
	}
}

// The limit of requests holds for all drivers together. They must cope with it
// even if they create and delete many machines at once.
func TestSharedLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, d := newCloud(t)
		c.perMinute = 200
		done := make(chan struct{})
		var lists, machines sync.WaitGroup
		for _, d := range []*Driver{d, c.driver()} {
			lists.Go(func() {
				for {
					// One that fails is repeated like any other.
					_, _ = d.List(limit(t, time.Minute))
					select {
					case <-done:
						return
					case <-time.After(10 * time.Second):
					}
				}
			})
			for range 8 {
				machines.Go(func() {
					m, err := d.Create(limit(t, createTimeout), createRequest())
					if err != nil {
						t.Errorf("Create: %v", err)
						return
					}
					deleteAll(t, d, m.ID)
				})
			}
		}
		machines.Wait()
		close(done)
		lists.Wait()
		c.wantEmpty()
		if c.refused == 0 {
			t.Error("the drivers did not reach the limit")
		}
	})
}

// An answer from before the boot must not look like a machine that has stopped
// because another call saw it running meanwhile.
func TestSlowOldAnswer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, d := newCloud(t)
		m := c.add(newName(), "stopped", time.Minute)
		release := make(chan struct{})
		c.intercept["get"] = func(n int, next exchange, _ *http.Request) (*http.Response, error) {
			resp, err := next()
			if n == 1 {
				<-release
			}
			return resp, err
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			wantList(t, d, map[string]compute.State{m.hostname: compute.StatePending})
		}()
		pass(time.Second)
		m.state = "started"
		wantList(t, d, map[string]compute.State{m.hostname: compute.StateRunning})
		close(release)
		<-done
	})
}

func TestTooManyRequests(t *testing.T) {
	const body = "slow down" // Nobody has seen the real one.

	t.Run("delays", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			c, d := newCloud(t)
			c.intercept["list"] = first(5, 429, body)
			start := time.Now()
			if _, err := d.List(limit(t, 3*time.Minute)); err != nil {
				t.Errorf("List: %v", err)
			}
			want := []int{0, 5, 15, 35, 75, 115}
			if got := c.times("list", start); !slices.Equal(got, want) {
				t.Errorf("requests after %v seconds, want %v", got, want)
			}
		})
	})

	t.Run("until the context ends", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			c, d := newCloud(t)
			c.intercept["list"] = always(429, body)
			start := time.Now()
			_, err := d.List(limit(t, time.Minute))
			if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "429") {
				t.Errorf("error = %v, want the end of the context and its reason", err)
			}
			if got := time.Since(start); got != time.Minute {
				t.Errorf("List took %v, want a minute", got)
			}
		})
	})
}

// What Krystal answers can quote the request or contain credentials.
func TestErrorsHaveNoSecrets(t *testing.T) {
	const secrets = tokenCanary + userDataCanary + passwordCanary
	const hidden = "a reason is not shown, because it could quote the request"
	for name, tt := range map[string]struct {
		op     string
		status int
		body   string
		want   string // part of the error
	}{
		"invalid spec": {
			"create", 400,
			`{"error":{"code":"invalid_spec_xml","description":"` + secrets + `","detail":{"errors":"` + secrets + `"}}}`,
			"400 invalid_spec_xml: " + hidden,
		},
		"wrong package": {
			"create", 400,
			`{"error":{"code":"invalid_spec_xml","detail":{"errors":"Could not find suitable package"}}}`,
			"400 invalid_spec_xml: Could not find suitable package",
		},
		"wrong network": {
			"create", 400,
			`{"error":{"code":"invalid_spec_xml","detail":{"errors":"Could not find network where permalink matches 'x'"}}}`,
			"400 invalid_spec_xml: Could not find network where permalink matches 'x'",
		},
		"network of another data center": {
			"create", 422,
			`{"error":{"code":"validation_error","detail":{"errors":["Network is not available in data center for network interface at index 0"]}}}`,
			"422 validation_error: Network is not available in data center for network interface at index 0",
		},
		"invalid user data": {
			"create", 422,
			`{"error":{"code":"validation_error","detail":{"errors":["` + secrets + ` is invalid"]}}}`,
			"422 validation_error: " + hidden,
		},
		"several reasons": {
			"create", 422,
			`{"error":{"code":"validation_error","detail":{"errors":["Hostname (a) is already in use","` + secrets +
				`","cloud-init user data can be no longer than 9 characters","` + secrets + `"]}}}`,
			"422 validation_error: Hostname (a) is already in use: " +
				"cloud-init user data can be no longer than 9 characters: " + hidden,
		},
		"unreadable reasons": {
			"create", 422,
			`{"error":{"code":"validation_error","detail":{"errors":{"user_data":"` + secrets + `"}}}}`,
			"422 validation_error",
		},
		"another code": {
			"create", 403,
			`{"error":{"code":"permission_denied","description":"` + secrets + `","detail":{"errors":"` + secrets + `"}}}`,
			"403 permission_denied",
		},
		"missing scope": {
			"create", 403,
			`{"error":{"code":"scope_not_granted","detail":{"scopes":["virtual_machines"]}}}`,
			"403 scope_not_granted: virtual_machines",
		},
		"error that is not JSON":  {"create", 502, secrets, "status 502"},
		"answer that is not JSON": {"create", 201, secrets, "unexpected answer"},
		"wrong type": {
			"get", 200, `{"virtual_machine":{"created_at":"` + secrets + `"}}`, "unexpected answer",
		},
		"incomplete machine": {
			"get", 200, `{"virtual_machine":{"initial_root_password":"` + secrets + `"}}`, "unexpected answer",
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c, d := newCloud(t)
				c.intercept[tt.op] = always(tt.status, tt.body)
				req := createRequest()
				req.UserData = userDataCanary
				_, err := d.Create(limit(t, createTimeout), req)
				if err == nil || !strings.Contains(err.Error(), tt.want) {
					t.Fatalf("error = %v, want %q", err, tt.want)
				}
				if strings.Contains(err.Error(), "canary") {
					t.Errorf("the error has a secret: %v", err)
				}
			})
		})
	}
}

func TestAddress(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, d := newCloud(t)
		m := c.add(newName(), "started", time.Hour)
		got := wantList(t, d, map[string]compute.State{m.hostname: compute.StateRunning})[m.hostname]
		if want := netip.MustParseAddr("192.0.2.1"); got.Address != want {
			t.Errorf("address = %v, want the first IPv4 address %v", got.Address, want)
		}
		if !got.CreatedAt.Equal(m.created) || got.ID != m.id {
			t.Errorf("got %+v", got)
		}
	})
}
