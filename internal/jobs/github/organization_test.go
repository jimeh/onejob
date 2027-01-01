package github

import (
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// organizing serves the organization in a runner group, or in the default one.
func (f *fakeGitHub) organizing(group string) Config {
	cfg := f.config()
	cfg.Repositories = nil
	cfg.Organization = "Octo"
	cfg.RunnerGroup = group
	return cfg
}

func (f *fakeGitHub) wantScaleSets(want ...string) {
	f.t.Helper()
	f.edit(func() {
		var got []string
		for _, s := range f.scaleSets {
			got = append(got, s.repository+" "+s.name+" "+s.settings)
		}
		if strings.Join(got, "\n") != strings.Join(want, "\n") {
			f.t.Errorf("scale sets = %q, want %q", got, want)
		}
	})
}

func TestOrganization(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFake(t)
		f.addScaleSetIn(organizationHome, "small").assigned = 2
		cfg := f.organizing("")
		cfg.RunnerSets["large"] = RunnerSet{}
		p := f.provider(cfg)
		stop := f.run(p)
		f.after(time.Second)
		if demand := f.lastDemand(); len(demand) != 1 || demand["octo"] == "" {
			t.Errorf("demand = %v, want only that of octo", demand)
		}
		f.eventsWith("0s demand octo small 2", "0s demand octo large 0")
		f.wantScaleSets("orgs/octo small ", `orgs/octo large group 1, {"disableUpdate":true}`)
		f.wantEvents([]string{"get group"})

		f.register(p, "octo", "waiting")
		f.register(p, "octo", "busy")
		f.setBusy("busy")
		f.wantRemove(p, "octo", "waiting", true, "")
		f.wantRemove(p, "octo", "busy", false, "")
		f.silent(func() {
			for _, queue := range []string{"octo/alpha", "Octo", "octo@", "octo@default", ""} {
				f.wantRemove(p, queue, "busy", false, "not configured")
			}
		})

		f.after(5 * time.Minute)
		stop()
		sessions := 0
		for _, event := range f.allEvents() {
			if strings.Contains(event, "open session") {
				sessions++
			}
		}
		if sessions != 2 {
			t.Errorf("%d sessions, want one for each runner set", sessions)
		}
		for _, s := range f.scaleSets {
			if s.session != "" {
				t.Errorf("the session for %s is still open", s.name)
			}
		}
	})
}

func TestRunnerGroup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const queue = "octo@big%2F%23builders"
		f := newFake(t)
		f.groups = map[string]int{"Big/#Builders": 5, "others": 6}
		// This one has the same name, but is in the default group.
		f.addScaleSetIn(organizationHome, "small").assigned = 3
		p := f.provider(f.organizing("Big/#Builders"))
		stop := f.run(p)
		f.after(time.Second)
		f.wantDemand("map[" + queue + ":0]")
		f.wantScaleSets("orgs/octo small ", `orgs/octo small group 5, {"disableUpdate":true}`)
		f.register(p, queue, testRunner)
		if len(f.runners) != 1 || f.runners[0].ScaleSet != f.scaleSets[len(f.scaleSets)-1].id {
			t.Errorf("runners = %+v, want one in the scale set of the group", f.runners)
		}
		stop()

		// Another group does not know the scale set, so it cannot tell about the runner.
		for _, group := range []string{"", "others"} {
			other := f.provider(f.organizing(group))
			f.silent(func() { f.wantRemove(other, queue, testRunner, false, "not configured") })
		}
		f.wantRemove(f.provider(f.organizing("Big/#Builders")), queue, testRunner, true, "")
	})
}

func TestUnknownRunnerGroup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const problem = `the organization has no runner group with the name "builders"`
		f := newFake(t)
		p := f.provider(f.organizing("builders"))
		defer f.run(p)()
		f.after(10 * time.Minute)
		if _, err := p.NewRunner(t.Context(), small("octo@builders"), testRunner); err == nil ||
			!strings.Contains(err.Error(), problem) {
			t.Errorf("NewRunner: error = %v, want one with %q", err, problem)
		}
		if !strings.Contains(f.log.String(), strings.ReplaceAll(problem, `"`, `\"`)) {
			t.Errorf("the log has no %q:\n%s", problem, &f.log)
		}
		f.wantScaleSets()
		f.edit(func() { f.groups = map[string]int{"builders": 5} })
		f.after(11*time.Minute + time.Second)
		f.wantDemand("map[octo@builders:0]")
	})
}

// Another group has other runners, so without the one of the configuration, nothing is
// known about a runner.
func TestDoubtfulRunnerGroup(t *testing.T) {
	for name, tt := range map[string]struct {
		group map[string]any // in the answer, or nil for none
		want  string         // the error, or empty
	}{
		"gone":             {nil, `no runner group with the name "builders"`},
		"another name":     {map[string]any{"id": 5, "name": "others"}, "cannot look up the runner group: unexpected answer"},
		"no ID":            {map[string]any{"name": "builders"}, "cannot look up the runner group: unexpected answer"},
		"another spelling": {map[string]any{"id": 5, "name": "Builders"}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newFake(t)
				s := f.addScaleSetIn(organizationHome, "small")
				s.group = 5
				f.addRunnerIn(organizationHome, testRunner, s.id, true)
				f.answer = func(request string, _ *http.Request) (*http.Response, error) {
					if request != "get group" {
						return nil, nil
					}
					groups := []map[string]any{}
					if tt.group != nil {
						groups = append(groups, tt.group)
					}
					return response(http.StatusOK, encode(t, list(groups))), nil
				}
				f.wantRemove(f.provider(f.organizing("builders")), "octo@builders", testRunner, false, tt.want)
				if tt.want != "" {
					f.wantEvents([]string{"get scale set", "remove runner"})
				}
			})
		})
	}
}

// The check is only for a warning, so a check that hangs must not hold up anything.
func TestGroupCheckHangs(t *testing.T) {
	for name, tt := range map[string]struct {
		request string
		nth     int // the request of this kind that hangs
		stop    time.Duration
	}{
		"stop during the check":    {"check group", 1, 10 * time.Second},
		"stop before the next one": {"check group", 1, time.Minute},
		// The session made the first lookup.
		"lookup for the check": {"get installation", 2, 10 * time.Second},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newFake(t)
				f.groups = map[string]int{"builders": 5}
				s := f.addScaleSetIn(organizationHome, "small")
				s.group, s.assigned = 5, 2
				var seen atomic.Int32
				f.answer = func(request string, r *http.Request) (*http.Response, error) {
					if request == tt.request && int(seen.Add(1)) == tt.nth {
						<-r.Context().Done()
						return nil, r.Context().Err()
					}
					return nil, nil
				}
				stop := f.run(f.provider(f.organizing("builders")))
				f.after(tt.stop)
				if int(seen.Load()) != tt.nth {
					t.Errorf("%d requests to %s, want %d", seen.Load(), tt.request, tt.nth)
				}
				f.wantEvents([]string{"open session", "demand"}, "0s open session", "0s demand octo@builders small 2")
				// Another lookup of the group would share the token of the session.
				f.wantEvents([]string{"get group"}, "0s get group")
				stop()
				if got := time.Since(f.began); got != tt.stop {
					t.Errorf("Run returned %s after it was told to", got-tt.stop)
				}
			})
		})
	}
}

func TestPublicRepositories(t *testing.T) {
	const public, failed = "public repositories can use the runner group, so", "cannot find out whether public"
	for name, tt := range map[string]struct {
		group  string
		public int            // the group that allows them
		answer *http.Response // to the first check, if the fake does not answer it
		checks []string
		want   map[string]int // how often a part of the log is there
	}{
		"private":       {checks: []string{"0s check group"}},
		"default group": {public: 1, checks: []string{"0s check group"}, want: map[string]int{public: 1}},
		"named group":   {group: "builders", public: 5, checks: []string{"0s check group"}, want: map[string]int{public: 1}},
		"another group": {group: "builders", public: 1, checks: []string{"0s check group"}},
		"refused": {
			public: 1, answer: response(http.StatusForbidden, canary),
			checks: []string{"0s check group", "15m0s check group"}, want: map[string]int{public: 1, failed: 1, "HTTP 403": 1},
		},
		"no answer to the question": {
			public: 1, answer: response(http.StatusOK, `{"id":1,"default":true}`),
			checks: []string{"0s check group", "15m0s check group"}, want: map[string]int{public: 1, failed: 1},
		},
		"limited": {
			public: 1, answer: response(http.StatusTooManyRequests, "", "Retry-After", "70"),
			checks: []string{"0s check group", "15m0s check group"}, want: map[string]int{public: 1, failed: 1},
		},
		"limited for longer": {
			public: 1, answer: response(http.StatusTooManyRequests, "", "Retry-After", "1200"),
			checks: []string{"0s check group", "20m0s check group"}, want: map[string]int{public: 1, failed: 1},
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newFake(t)
				f.groups = map[string]int{"builders": 5}
				f.publicGroup = tt.public
				f.answer = func(request string, _ *http.Request) (*http.Response, error) {
					since := time.Since(f.began)
					switch {
					case request == "check group" && since == 0:
						return tt.answer, nil
					case request == "poll" && since < 7*time.Second: // It needs several sessions.
						return response(http.StatusBadRequest, ""), nil
					}
					return nil, nil
				}
				stop := f.run(f.provider(f.organizing(tt.group)))
				f.after(21 * time.Minute)
				stop()
				f.wantEvents([]string{"check group"}, tt.checks...)
				f.wantEvents([]string{"open session"}, "0s open session", "1s open session", "3s open session", "7s open session")
				for _, part := range []string{public, failed, "HTTP 403"} {
					if got := strings.Count(f.log.String(), part); got != tt.want[part] {
						t.Errorf("the log has %q %d times, want %d:\n%s", part, got, tt.want[part], &f.log)
					}
				}
			})
		})
	}
}

// The warning about public repositories is for organizations. A repository that is
// listed was chosen.
func TestNoGroupCheckForRepositories(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFake(t)
		stop := f.run(f.provider(f.config()))
		f.after(time.Second)
		stop()
		f.wantEvents([]string{"demand", "check group"}, "0s demand octo/alpha small 0")
	})
}
