package github

import (
	"net/http"
	"strings"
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
			checks: []string{"0s check group", "1s check group"}, want: map[string]int{public: 1, failed: 1, "HTTP 403": 1},
		},
		"no answer to the question": {
			public: 1, answer: response(http.StatusOK, `{"id":1,"default":true}`),
			checks: []string{"0s check group", "1s check group"}, want: map[string]int{public: 1, failed: 1},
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
				f.after(time.Minute)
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
