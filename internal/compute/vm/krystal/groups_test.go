package krystal

import (
	"context"
	"errors"
	"io"
	"maps"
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

// The cloud of these tests fails them if a machine is created without the protection of
// its security group, see checkProtected.

func TestMakeGroups(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := emptyCloud(t)
		cfg := automatic()
		cfg.AllowedSources = nil
		for _, source := range []string{"2001:db8::/64", "203.0.113.10/32", "0.0.0.0/0", "203.0.113.10/32"} {
			cfg.AllowedSources = append(cfg.AllowedSources, netip.MustParsePrefix(source))
		}
		c.rule = "inbound TCP allow 22 [0.0.0.0/0 2001:db8::/64 203.0.113.10/32]"

		start := time.Now()
		create(t, c.driverWith(cfg))
		if len(c.groups) != 1 || len(c.securityGroups) != 1 || c.writes() != 3 {
			t.Errorf("%d and %d groups after %d changes, want one of each after 3",
				len(c.groups), len(c.securityGroups), c.writes())
		}
		if got := c.times("create", start); !slices.Equal(got, []int{30}) {
			t.Errorf("build requests after %v seconds, want 30", got)
		}

		start = time.Now()
		create(t, c.driverWith(cfg))
		if got := c.times("create", start); c.writes() != 3 || got[1] != 0 {
			t.Errorf("%d changes, and a build request after %v seconds, want nothing new after a restart",
				c.writes(), got[1])
		}
	})
}

// Each case begins with groups that are complete and a minute old.
func TestRepairGroups(t *testing.T) {
	edit := func(target string) func(*cloud, *fakeSecurityGroup) {
		return func(_ *cloud, g *fakeSecurityGroup) {
			for id, r := range g.rules {
				r.Targets = []string{target}
				g.rules[id] = r
			}
		}
	}
	for name, tt := range map[string]struct {
		change func(*cloud, *fakeSecurityGroup)
		want   []string // the operations that change something
	}{
		"nothing":                    {func(*cloud, *fakeSecurityGroup) {}, nil},
		"rule edited":                {edit("0.0.0.0/0"), []string{"update rule"}},
		"rule for a virtual machine": {edit("vm_9"), []string{"update rule"}},
		"rule deleted": {
			func(_ *cloud, g *fakeSecurityGroup) { clear(g.rules) }, []string{"create rule"},
		},
		"rules added": {func(_ *cloud, g *fakeSecurityGroup) {
			g.rules["rule_0"], g.rules["rule_9"] = securityGroupRule{Direction: "inbound"}, securityGroupRule{}
		}, []string{"delete rule", "delete rule"}},
		"all incoming traffic": {
			func(_ *cloud, g *fakeSecurityGroup) { g.inbound = true }, []string{"update security group"},
		},
		"no outgoing traffic": {
			func(_ *cloud, g *fakeSecurityGroup) { g.outbound = false }, []string{"update security group"},
		},
		"another association": {func(c *cloud, g *fakeSecurityGroup) {
			c.groups = append(c.groups, &fakeGroup{id: "vmg_other"})
			g.associations = []string{"vmg_other"}
		}, []string{"update security group"}},
		"security group deleted": {
			func(c *cloud, _ *fakeSecurityGroup) { c.securityGroups = nil },
			[]string{"create security group", "create rule"},
		},
		"virtual machine group deleted": {
			func(c *cloud, _ *fakeSecurityGroup) { c.deleteGroup(c.groups[0].id) },
			[]string{"create group", "update security group"},
		},
		"another group of the same name": {func(c *cloud, _ *fakeSecurityGroup) {
			c.groups = slices.Insert(c.groups, 0, &fakeGroup{
				id: "vmg_0", name: c.groups[0].name, created: time.Now(),
			})
		}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c, d := newAutomatic(t)
				if _, err := d.prepare(t.Context()); err != nil {
					t.Fatal(err)
				}
				pass(time.Minute)
				before, g := len(c.requests), c.securityGroups[0]
				tt.change(c, g)
				create(t, d)

				var got []string
				for _, r := range c.requests[before:] {
					if groupWrites[r.op] {
						got = append(got, r.op)
					}
				}
				if !slices.Equal(got, tt.want) {
					t.Errorf("changes = %q, want %q", got, tt.want)
				}
				if name == "another association" && !slices.Contains(g.associations, "vmg_other") {
					t.Errorf("associations = %q, want to keep the one of someone else", g.associations)
				}
			})
		})
	}
}

func TestChangedSources(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, d := newAutomatic(t)
		create(t, d)
		cfg := automatic()
		cfg.AllowedSources = []netip.Prefix{netip.MustParsePrefix("198.51.100.7/32")}
		c.rule = strings.Replace(wantedRule, "203.0.113.10", "198.51.100.7", 1)
		create(t, c.driverWith(cfg))
		if got := c.count("update rule"); got != 1 || c.writes() != 4 {
			t.Errorf("%d updates of a rule in %d changes, want 1 in 4", got, c.writes())
		}
	})
}

// Krystal keeps a target as it was written.
func TestSameTargets(t *testing.T) {
	for name, tt := range map[string]struct {
		targets []string
		same    bool
	}{
		"another order":      {[]string{"2001:db8::/64", "203.0.113.10/32"}, true},
		"without a length":   {[]string{"203.0.113.10", "2001:0db8:0::/64"}, true},
		"a duplicate":        {[]string{"203.0.113.10", "203.0.113.10/32", "2001:db8::/64"}, true},
		"one missing":        {[]string{"203.0.113.10/32"}, false},
		"one more":           {[]string{"203.0.113.10/32", "2001:db8::/64", "192.0.2.0/24"}, false},
		"a shorter prefix":   {[]string{"203.0.113.0/24", "2001:db8::/64"}, false},
		"one that is a name": {[]string{"203.0.113.10/32", "2001:db8::/64", "vm_9"}, false},
	} {
		wanted := securityGroupRule{Targets: []string{"2001:db8::/64", "203.0.113.10/32"}}
		if got := wanted.equals(securityGroupRule{Targets: tt.targets}); got != tt.same {
			t.Errorf("%s: equals = %v, want %v", name, got, tt.same)
		}
	}
}

// A change whose answer is lost may have been made or not. Neither the same process nor
// another one may make a second group then, or create a machine too early.
func TestChangeWithLostAnswer(t *testing.T) {
	writes := maps.Clone(securityWrites)
	writes["create group"] = nil
	for op, damage := range writes {
		for name, effect := range map[string]bool{"made": true, "not made": false} {
			for process, restart := range map[string]bool{"same process": false, "after a restart": true} {
				t.Run(op+", "+name+", "+process, func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						c, d := damaged(t, damage)
						c.intercept[op] = func(n int, next exchange, req *http.Request) (*http.Response, error) {
							switch {
							case n > 1:
								return next()
							case effect:
								return loseAnswer(n, next, req)
							}
							return nil, io.ErrUnexpectedEOF
						}
						start := time.Now()
						_, err := d.Create(limit(t, createTimeout), createRequest())
						if !errors.Is(err, compute.ErrNotCreated) || !errors.Is(err, io.ErrUnexpectedEOF) {
							t.Fatalf("error = %v, want the lost connection and ErrNotCreated", err)
						}
						if restart {
							// Another process does not know when the change was made.
							pass(settleTime)
							d = c.driverWith(automatic())
						}
						create(t, d)
						if len(c.groups) != 1 || len(c.securityGroups) != 1 {
							t.Errorf("%d and %d groups, want one of each", len(c.groups), len(c.securityGroups))
						}
						// Another process may have to change more. The cloud checks the time then.
						if got := c.times("create", start); !restart && got[0] != 30 {
							t.Errorf("build request after %v seconds, want 30", got)
						}
					})
				})
			}
		}
	}
}

// A change can be sent long after the call began, and while another call waits.
func TestLateChange(t *testing.T) {
	t.Run("after too many requests", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			c, d := newAutomatic(t)
			c.intercept["create rule"] = first(2, 429, "")
			start := time.Now()
			create(t, d)
			if got := c.times("create", start); got[0] != 45 {
				t.Errorf("build request after %v seconds, want 30 after the change at 15", got)
			}
		})
	})

	t.Run("while another call waits", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			c, d := newAutomatic(t)
			start := time.Now()
			var calls sync.WaitGroup
			calls.Go(func() { create(t, d) })
			pass(12 * time.Second)
			c.securityGroups[0].inbound = true
			calls.Go(func() { create(t, d) })
			calls.Wait()
			if got := c.times("create", start); !slices.Equal(got, []int{42, 42}) {
				t.Errorf("build requests after %v seconds, want 42 for both", got)
			}
		})
	})
}

// What an earlier look found does not count after a wait. Another call may have found
// something else meanwhile, or the groups may have changed.
func TestChangeBeforeBuild(t *testing.T) {
	denied := always(403, `{"error":{"code":"permission_denied"}}`)
	open := func(c *cloud) { c.securityGroups[0].inbound = true }
	for name, tt := range map[string]struct {
		settled bool // the groups are complete and a minute old
		tooMany int  // how many build requests exceed the limit
		damage  func(*cloud)
		refused string // the operation that Krystal refuses after the damage
		another bool   // another call begins right after the damage
		want    []int  // the seconds of the build requests
	}{
		"while it settles, another call cannot repair it": {
			damage: func(c *cloud) { c.securityGroups = nil }, refused: "create security group", another: true,
		},
		"while it settles, nobody can repair it": {
			damage: open, refused: "update security group",
		},
		"before a repeated build, another call repairs it": {
			settled: true, tooMany: 2, damage: open, another: true, want: []int{0, 5, 42, 42},
		},
		"before a repeated build, another call makes a new group": {
			settled: true, tooMany: 2, damage: func(c *cloud) { c.deleteGroup(c.groups[0].id) },
			another: true, want: []int{0, 5, 42, 42},
		},
		"before a repeated build, another call cannot repair it": {
			settled: true, tooMany: 2, damage: open, refused: "update security group",
			another: true, want: []int{0, 5},
		},
		"before a repeated build, nobody else looks": {
			settled: true, tooMany: 2, damage: open, want: []int{0, 5, 45},
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c, d := newAutomatic(t)
				if tt.settled {
					if _, err := d.prepare(t.Context()); err != nil {
						t.Fatal(err)
					}
					pass(time.Minute)
				}
				c.intercept["create"] = first(tt.tooMany, 429, "")
				start := time.Now()
				var calls sync.WaitGroup
				build := func() {
					_, err := d.Create(limit(t, createTimeout), createRequest())
					if tt.refused == "" && err != nil || tt.refused != "" && !errors.Is(err, compute.ErrNotCreated) {
						t.Errorf("error = %v, want ErrNotCreated: %v", err, tt.refused != "")
					}
				}
				calls.Go(build)
				pass(12 * time.Second)
				c.mu.Lock()
				tt.damage(c)
				if tt.refused != "" {
					c.intercept[tt.refused] = denied
				}
				c.mu.Unlock()
				if tt.another {
					calls.Go(build)
				}
				calls.Wait()
				if got := c.times("create", start); !slices.Equal(got, tt.want) {
					t.Errorf("build requests after %v seconds, want %v", got, tt.want)
				}
			})
		})
	}
}

// securityWrites are the operations that change a security group, each with the damage
// that makes the driver use it, if it needs any.
var securityWrites = map[string]func(*fakeSecurityGroup){
	"create security group": nil,
	"create rule":           nil,
	"update security group": func(g *fakeSecurityGroup) { g.inbound = true },
	"update rule": func(g *fakeSecurityGroup) {
		for id := range g.rules {
			g.rules[id] = securityGroupRule{}
		}
	},
	"delete rule": func(g *fakeSecurityGroup) { g.rules["rule_9"] = securityGroupRule{} },
}

// damaged returns a cloud whose groups are complete and a minute old, except for the
// damage. Without any, it has no groups.
func damaged(t *testing.T, damage func(*fakeSecurityGroup)) (*cloud, *Driver) {
	t.Helper()
	c, d := newAutomatic(t)
	if damage != nil {
		if _, err := d.prepare(t.Context()); err != nil {
			t.Fatal(err)
		}
		pass(time.Minute)
		damage(c.securityGroups[0])
	}
	return c, d
}

// Something in between can answer a change that Krystal never got.
func TestChangeWithoutEffect(t *testing.T) {
	for op, damage := range securityWrites {
		t.Run(op+", once", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c, d := damaged(t, damage)
				c.intercept[op] = first(1, 200, "<html>")
				// The time may not be enough to repair the groups and to wait again.
				_, err := d.Create(limit(t, createTimeout), createRequest())
				if err != nil && !errors.Is(err, compute.ErrNotCreated) {
					t.Errorf("error = %v, want none or ErrNotCreated", err)
				}
				create(t, d)
				if got := c.count(op); got != 2 {
					t.Errorf("%d requests for the change, want 2", got)
				}
			})
		})
		t.Run(op+", always", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c, d := damaged(t, damage)
				c.intercept[op] = always(200, "<html>")
				_, err := d.Create(limit(t, createTimeout), createRequest())
				if !errors.Is(err, compute.ErrNotCreated) || c.count("create") != 0 {
					t.Errorf("error = %v after %d build requests, want ErrNotCreated and none",
						err, c.count("create"))
				}
			})
		})
	}
}

// An attempt can end so late that its own success would still count after the wait, or
// that there is nothing left to wait. Both calls get the result of the same attempt.
func TestChangeWithoutEffectInSlowAttempt(t *testing.T) {
	for op, damage := range securityWrites {
		for _, delay := range []time.Duration{25 * time.Second, prepareTimeout} {
			t.Run(op+", "+delay.String(), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					c, d := damaged(t, damage)
					c.intercept[op] = always(200, "<html>")
					last := op // the last request of the attempt
					if op == "update security group" {
						last = "rules"
					}
					answer := c.intercept[last]
					c.intercept[last] = func(n int, next exchange, req *http.Request) (*http.Response, error) {
						time.Sleep(delay)
						if answer != nil {
							return answer(n, next, req)
						}
						return next()
					}
					var calls sync.WaitGroup
					for range 2 {
						calls.Go(func() {
							_, err := d.Create(limit(t, createTimeout), createRequest())
							if !errors.Is(err, compute.ErrNotCreated) {
								t.Errorf("error = %v, want ErrNotCreated", err)
							}
						})
					}
					calls.Wait()
					if got := c.count("create"); got != 0 {
						t.Errorf("%d build requests, want none", got)
					}
				})
			})
		}
	}
}

// A change can take effect long after it was sent, and the answer can still get lost.
func TestSlowChange(t *testing.T) {
	const delay = 25 * time.Second
	for op, damage := range securityWrites {
		for name, lost := range map[string]bool{"answered": false, "answer lost": true} {
			t.Run(op+", "+name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					c, d := damaged(t, damage)
					c.intercept[op] = func(n int, next exchange, req *http.Request) (*http.Response, error) {
						time.Sleep(delay)
						if lost {
							return loseAnswer(n, next, req)
						}
						return next()
					}
					start := time.Now()
					if lost {
						_, err := d.Create(limit(t, createTimeout), createRequest())
						if !errors.Is(err, compute.ErrNotCreated) {
							t.Fatalf("error = %v, want ErrNotCreated", err)
						}
					}
					create(t, d)
					if got := c.times("create", start); !slices.Equal(got, []int{55}) {
						t.Errorf("build requests after %v seconds, want 30 after the change at 25", got)
					}
				})
			})
		}
	}
}

func TestNoTimeToSettle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, d := newAutomatic(t)
		_, err := d.Create(limit(t, appearTime+settleTime-time.Second), createRequest())
		if !errors.Is(err, compute.ErrNotCreated) || c.count("create") != 0 {
			t.Errorf("error = %v after %d build requests, want none", err, c.count("create"))
		}
	})
}

func TestRuleIsGoneAlready(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, d := newAutomatic(t)
		create(t, d)
		pass(time.Minute)
		g := c.securityGroups[0]
		g.rules["rule_9"] = securityGroupRule{}
		c.intercept["delete rule"] = func(_ int, next exchange, _ *http.Request) (*http.Response, error) {
			delete(g.rules, "rule_9")
			return next()
		}
		create(t, d)
	})
}

// A list that cannot be read must not look like one without our group, and a group needs
// an ID.
func TestUnclearGroups(t *testing.T) {
	const page = `"pagination":{"total_pages":1,"total":1}}`
	name := "onejob-" + compute.ConfigTag(configName) + "-" + installation
	for label, tt := range map[string]struct {
		op, body string
		writes   int // including the one with that answer
	}{
		"no list":               {"groups", `{}`, 0},
		"list null":             {"groups", `{"virtual_machine_groups":null}`, 0},
		"group without ID":      {"groups", `{"virtual_machine_groups":[{"name":"` + name + `"}]}`, 0},
		"new group without ID":  {"create group", `{"virtual_machine_group":{}}`, 1},
		"no security groups":    {"security groups", `{` + page, 1},
		"associations missing":  {"security groups", `{"security_groups":[{"id":"sg_1","name":"` + name + `","allow_all_inbound":false,"allow_all_outbound":true}],` + page, 1},
		"flag missing":          {"security groups", `{"security_groups":[{"id":"sg_1","name":"` + name + `","associations":[],"allow_all_outbound":true}],` + page, 1},
		"new security group":    {"create security group", `{}`, 2},
		"no rules":              {"rules", `{` + page, 2},
		"rule without ID":       {"rules", `{"security_group_rules":[{}],` + page, 2},
		"answer is not JSON":    {"groups", `<html>`, 0},
		"list without a number": {"rules", `{"security_group_rules":[]}`, 2},
	} {
		t.Run(label, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c, d := newAutomatic(t)
				c.intercept[tt.op] = always(200, tt.body)
				_, err := d.Create(limit(t, createTimeout), createRequest())
				if !errors.Is(err, compute.ErrNotCreated) || !errors.Is(err, errAnswer) ||
					!strings.HasPrefix(err.Error(), "krystal: ") {
					t.Errorf("error = %v, want one about the answer and ErrNotCreated", err)
				}
				if got := c.writes(); got != tt.writes || c.count("create") != 0 {
					t.Errorf("%d changes and %d build requests, want %d and none", got, c.count("create"), tt.writes)
				}
			})
		})
	}
}

func TestCreateTogether(t *testing.T) {
	t.Run("shared looks", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			c, d := newAutomatic(t)
			c.intercept["groups"] = func(_ int, next exchange, _ *http.Request) (*http.Response, error) {
				time.Sleep(time.Second)
				return next()
			}
			var calls sync.WaitGroup
			for range 8 {
				calls.Go(func() { create(t, d) })
			}
			calls.Wait()
			// They look again together once the change is in force.
			if c.count("groups") != 2 || c.writes() != 3 || c.count("create") != 8 {
				t.Errorf("%d looks, %d changes and %d build requests, want 2, 3 and 8",
					c.count("groups"), c.writes(), c.count("create"))
			}
		})
	})

	t.Run("Krystal hangs", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			c, d := newAutomatic(t)
			c.intercept["security groups"] = hang
			start := time.Now()
			var calls sync.WaitGroup
			for range 8 {
				calls.Go(func() {
					_, err := d.Create(limit(t, createTimeout), createRequest())
					if got := time.Since(start); !errors.Is(err, compute.ErrNotCreated) || got != prepareTimeout {
						t.Errorf("error = %v after %v, want ErrNotCreated after %v", err, got, prepareTimeout)
					}
				})
			}
			calls.Wait()
			if got := c.count("security groups"); got != 1 {
				t.Errorf("%d attempts, want 1", got)
			}
		})
	})
}

// A call that waits for the attempt of another one must not fail because that one has no
// time left.
func TestAttemptOfEndedCall(t *testing.T) {
	for name, tt := range map[string]struct {
		cancelAfter time.Duration
		want        int // the second of the build request
	}{
		"out of time": {createTimeout, 60},
		"canceled":    {57 * time.Second, 57},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c, d := newAutomatic(t)
				c.intercept["groups"] = func(n int, next exchange, _ *http.Request) (*http.Response, error) {
					switch n {
					case 1:
						time.Sleep(25500 * time.Millisecond)
					case 2: // after 55.5 seconds
						return text(429, ""), nil
					}
					return next()
				}
				ctx, cancel := context.WithCancel(limit(t, createTimeout))
				defer cancel()
				time.AfterFunc(tt.cancelAfter, cancel)
				start := time.Now()
				var calls sync.WaitGroup
				calls.Go(func() {
					_, err := d.Create(ctx, createRequest())
					if got := int(time.Since(start).Seconds()); !errors.Is(err, compute.ErrNotCreated) || got != tt.want {
						t.Errorf("error = %v after %d seconds, want ErrNotCreated after %d", err, got, tt.want)
					}
				})
				pass(56 * time.Second)
				calls.Go(func() {
					if _, err := d.Create(limit(t, createTimeout), createRequest()); err != nil {
						t.Errorf("the call that waited failed too: %v", err)
					}
				})
				calls.Wait()
				if got := c.times("create", start); !slices.Equal(got, []int{tt.want}) {
					t.Errorf("build requests after %v seconds, want one after %d", got, tt.want)
				}
			})
		})
	}
}

// The cloud fails the test if the driver changes a group although the config has one.
func TestConfiguredGroup(t *testing.T) {
	const (
		wrongID = "there is no virtual machine group with this ID"
		alone   = "no security group is associated with the virtual machine group"
		unclear = "no security group is associated with the virtual machine group, or its ID is wrong"
		noScope = `{"error":{"code":"scope_not_granted","detail":{"scopes":["virtual_machine_groups:read"]}}}`
	)
	for name, tt := range map[string]struct {
		group  string
		alone  bool // without a security group
		status int  // of the request for the virtual machine group, if it fails
		body   string
		want   string // part of the error, or empty if there is a machine
	}{
		"only security_groups:read":         {groupID, false, 403, noScope, ""},
		"no security group":                 {groupID, true, 0, "", alone},
		"no security group, without scope":  {groupID, true, 403, noScope, unclear},
		"no security group, Krystal is off": {groupID, true, 503, "", unclear},
		"no security group, not JSON":       {groupID, true, 200, "<html>", unclear},
		"wrong ID":                          {"vmg_wrong", false, 0, "", wrongID},
		"wrong ID, without scope":           {"vmg_wrong", false, 403, noScope, unclear},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c, _ := newCloud(t)
				cfg := testConfig()
				cfg.Group = tt.group
				if tt.alone {
					c.securityGroups = nil
				}
				if tt.status != 0 {
					c.intercept["group"] = always(tt.status, tt.body)
				}
				_, err := c.driverWith(cfg).Create(limit(t, createTimeout), createRequest())
				switch {
				case tt.want == "" && err != nil:
					t.Errorf("Create: %v", err)
				case tt.want != "" && (!errors.Is(err, compute.ErrNotCreated) || c.count("create") != 0 ||
					!strings.Contains(err.Error(), tt.want+", check group = ")):
					t.Errorf("error = %v, want %q and ErrNotCreated", err, tt.want)
				}
				if got := c.count("groups") + c.writes(); got != 0 {
					t.Errorf("%d requests that need more scopes, want none", got)
				}
			})
		})
	}
}
