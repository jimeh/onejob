package krystal

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestPrepare(t *testing.T) {
	scope := func(name string) string {
		return `{"error":{"code":"scope_not_granted","detail":{"scopes":["` + name + `"]}}}`
	}
	answers := func(status int, body string, ops ...string) func(*cloud) {
		return func(c *cloud) {
			for _, op := range ops {
				c.intercept[op] = always(status, body)
			}
		}
	}
	for name, tt := range map[string]struct {
		cfg    func(*Config)
		cloud  func(*cloud)
		errors []string // parts of all lines with errors, sorted by what the driver does first
		infos  []string
	}{
		"fine, automatic": {
			cfg:   func(c *Config) { c.Group = "" },
			infos: []string{"virtual_machine_group=vmg_1"},
		},
		"fine, with a group": {},
		"no variants":        {cfg: func(c *Config) { c.Variants = nil }},
		"organization": {
			cloud: answers(404, `{"error":{"code":"organization_not_found"}}`,
				"security groups", "networks", "packages", "disk templates"),
			errors: []string{`setting=organization value=org_test`},
		},
		"data center": {
			cfg: func(c *Config) { c.DataCenter = "nowhere" },
			errors: []string{
				`setting=data_center value=nowhere`,
				`setting=network value=test-01-public problem="the network is in the data center \"test-01\" and not in \"nowhere\""`,
			},
		},
		"network": {
			cfg:    func(c *Config) { c.Network = "nothing" },
			errors: []string{`setting=network value=nothing problem="there is no public network with this permalink; available are [\"test-02-public\" \"test-01-public\"]"`},
		},
		"network elsewhere": {
			cfg:    func(c *Config) { c.Network = "test-02-public" },
			errors: []string{`setting=network value=test-02-public problem="the network is in the data center \"test-02\"`},
		},
		"group": {
			cfg:    func(c *Config) { c.Group = "vmg_wrong" },
			errors: []string{`setting=group value=vmg_wrong`},
		},
		"no security group": {
			cloud:  func(c *cloud) { c.securityGroups = nil },
			errors: []string{`setting=group value=vmg_test problem="no security group is associated with the virtual machine group"`},
		},
		"package and disk template": {
			cfg: func(c *Config) {
				c.Variants = map[string]Variant{"a": {"gone", "ubuntu"}, "b": {"gone", "debian"}, "c": {"pkg-small", "ubuntu"}}
			},
			errors: []string{
				`setting="variants.a.package, variants.b.package" value=gone`,
				`setting=variants.b.disk_template value=debian`,
			},
		},
		"scopes that only the checks need": {
			cloud: func(c *cloud) {
				answers(403, scope("virtual_machine_groups:read"), "group")(c)
				answers(403, scope("virtual_machine_packages:read"), "packages")(c)
				answers(403, scope("disk_templates:read"), "disk templates")(c)
			},
			infos: []string{"virtual_machine_groups:read", "virtual_machine_packages:read", "disk_templates:read"},
		},
		"scope for the groups": {
			cfg:    func(c *Config) { c.Group = "" },
			cloud:  answers(403, scope("virtual_machine_groups:read"), "groups"),
			errors: []string{"the token needs the scopes virtual_machine_groups and security_groups"},
		},
		"wrong token": {
			cloud: answers(403, `{"error":{"code":"invalid_api_token"}}`,
				"security groups", "data center", "networks", "group", "packages", "disk templates"),
			errors: []string{"403 invalid_api_token"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c, _ := newCloud(t)
				cfg := testConfig()
				if tt.cfg != nil {
					tt.cfg(&cfg)
				}
				if tt.cloud != nil {
					tt.cloud(c)
				}
				start := time.Now()
				c.driverWith(cfg).Prepare(t.Context())
				if got := time.Since(start); got != 0 {
					t.Errorf("Prepare took %v, although every outcome is certain", got)
				}
				want := map[string][]string{"ERROR": tt.errors, "INFO": tt.infos}
				for line := range strings.Lines(c.log.String()) {
					_, rest, _ := strings.Cut(line, "level=")
					level, _, _ := strings.Cut(rest, " ")
					if len(want[level]) == 0 || !strings.Contains(line, want[level][0]) {
						t.Errorf("the log has the line %s\nwant %q next", line, want[level])
						continue
					}
					want[level] = want[level][1:]
				}
				if missing := slices.Concat(want["ERROR"], want["INFO"]); len(missing) > 0 {
					t.Errorf("the log lacks %q", missing)
				}
			})
		})
	}
}

// Only what is not certain is tried again, and the log does not repeat itself.
func TestPrepareTriesAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, d := newAutomatic(t)
		c.intercept["groups"] = first(7, 503, "")
		c.intercept["packages"] = first(1, 404, "<html>")
		start := time.Now()
		d.Prepare(t.Context())
		// The last attempt makes the groups, so another look follows at once.
		if got, want := c.times("groups", start), []int{0, 10, 30, 70, 150, 310, 610, 910, 910}; !slices.Equal(got, want) {
			t.Errorf("attempts after %v seconds, want %v", got, want)
		}
		if c.count("packages") != 2 || c.count("data center") != 1 {
			t.Errorf("%d lists of packages and %d requests for the data center, want 2 and 1",
				c.count("packages"), c.count("data center"))
		}
		c.wantLogged("level=WARN", 2)
		c.wantLogged("level=ERROR", 0)
		c.wantLogged("are ready", 1)
	})
}

// The groups are only ready if a change had an effect. Otherwise, that is not certain.
func TestPrepareChangeWithoutEffect(t *testing.T) {
	for op, damage := range securityWrites {
		once, always200 := []int{0, 0}, []int{0, 0, 10, 10, 30, 30, 70, 70}
		problem := "a change of the security group had no effect"
		if op == "create security group" {
			// The answer lacks the ID, so the first attempt fails already.
			once, always200 = []int{0, 10}, []int{0, 10, 30, 70}
			problem = "create security group: unexpected answer"
		}
		t.Run(op+", once", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c, d := damaged(t, damage)
				c.intercept[op] = first(1, 200, "<html>")
				start := time.Now()
				go d.Prepare(t.Context())
				pass(firstCheckDelay - time.Second)
				c.wantLogged("level=WARN", 1)
				c.wantLogged(problem, 1)
				c.wantLogged("are ready", 0)
				pass(time.Hour)
				c.wantLogged("level=WARN", 1)
				c.wantLogged("are ready", 1)
				if got := c.times(op, start); !slices.Equal(got, once) {
					t.Errorf("changes after %v seconds, want %v", got, once)
				}
				// The cloud checks the groups.
				writes := c.writes()
				create(t, d)
				if got := c.writes(); got != writes {
					t.Errorf("%d changes after the groups were ready, want none", got-writes)
				}
			})
		})
		t.Run(op+", always", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c, d := damaged(t, damage)
				c.intercept[op] = always(200, "<html>")
				start := time.Now()
				d.Prepare(limit(t, 100*time.Second))
				if got := c.times(op, start); !slices.Equal(got, always200) {
					t.Errorf("changes after %v seconds, want %v", got, always200)
				}
				c.wantLogged("level=WARN", 1)
				c.wantLogged(problem, 1)
				c.wantLogged("are ready", 0)
			})
		})
	}
}

// A check that gets no answer ends after a minute, so that the others run too.
func TestPrepareTooManyRequests(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, d := newCloud(t)
		c.intercept["data center"] = first(9, 429, "")
		start := time.Now()
		d.Prepare(t.Context())
		want := []int{0, 5, 15, 35, 70, 75, 85, 105, 150, 155}
		if got := c.times("data center", start); !slices.Equal(got, want) {
			t.Errorf("requests for the data center after %v seconds, want %v", got, want)
		}
		for _, op := range []string{"networks", "group", "packages", "disk templates"} {
			if got := c.times(op, start); !slices.Equal(got, []int{60}) {
				t.Errorf("%s: requests after %v seconds, want one after 60", op, got)
			}
		}
		c.wantLogged("level=", 1)
		c.wantLogged("level=WARN", 1)
		c.wantLogged("get data center: unexpected answer with status 429", 1)
	})
}

// An answer that does not come from Krystal proves nothing, even if it says 200.
func TestPrepareUnclearAnswer(t *testing.T) {
	for _, op := range []string{"data center", "group"} {
		t.Run(op, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c, d := newCloud(t)
				c.intercept[op] = first(1, 200, "<html>")
				d.Prepare(t.Context())
				if got := c.count(op); got != 2 {
					t.Errorf("%d requests, want 2", got)
				}
				c.wantLogged("level=WARN", 1)
			})
		})
	}
}

func TestPrepareCanceled(t *testing.T) {
	for name, answer := range map[string]func(int, exchange, *http.Request) (*http.Response, error){
		"in a request": hang, "in the delay after a 429": always(429, ""),
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c, d := newAutomatic(t)
				c.intercept["security groups"] = answer
				ctx, cancel := context.WithTimeout(t.Context(), time.Second)
				defer cancel()
				start := time.Now()
				d.Prepare(ctx)
				if got := time.Since(start); got != time.Second || c.log.String() != "" {
					t.Errorf("Prepare ended after %v, want at once and nothing in the log:\n%s", got, &c.log)
				}
			})
		})
	}
}
