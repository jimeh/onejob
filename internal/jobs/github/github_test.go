package github

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jimeh/onejob/internal/jobs"
)

var testQueue = jobs.Queue{RunnerSet: "small", Name: "octo/alpha"}

func TestNew(t *testing.T) {
	f := newFake(t)
	if _, err := New(f.config()); err != nil {
		t.Errorf("valid configuration: %v", err)
	}

	cfg := f.config()
	cfg.Repositories = nil
	cfg.Discover = "octo"
	cfg.DiscoverInterval = 10 * time.Second
	if _, err := New(cfg); err != nil {
		t.Errorf("discover: %v", err)
	}

	for name, tt := range map[string]struct {
		change func(*Config)
		want   string
	}{
		"no client ID":             {func(c *Config) { c.ClientID = "" }, "client ID"},
		"no key":                   {func(c *Config) { c.PrivateKey = "" }, "private key"},
		"no PEM":                   {func(c *Config) { c.PrivateKey = canary }, "private key"},
		"broken key":               {func(c *Config) { c.PrivateKey = strings.Replace(testKey(), "\nMII", "\n"+canary, 1) }, "private key"},
		"no repository":            {func(c *Config) { c.Repositories = nil }, "no repository"},
		"only public":              {func(c *Config) { c.Repositories, c.DiscoverPublic = nil, true }, "no repository"},
		"group of no organization": {func(c *Config) { c.RunnerGroup = "builders" }, "only an organization"},
		"empty group":              {func(c *Config) { c.Repositories, c.Organization, c.RunnerGroup = nil, "octo", " \t" }, "runner group is empty"},
		"organization and list":    {func(c *Config) { c.Organization = "octo" }, "served as a whole"},
		"organization and discover": {
			func(c *Config) { c.Repositories, c.Organization, c.Discover = nil, "octo", "octo" }, "served as a whole",
		},
		"repository of another account": {func(c *Config) { c.Discover = "octopus" }, "does not belong to"},
		"number as interval":            {func(c *Config) { c.DiscoverInterval = 90 }, "at least 10s"},
		"negative interval":             {func(c *Config) { c.DiscoverInterval = -time.Minute }, "at least 10s"},
		"no runner set":                 {func(c *Config) { c.RunnerSets = nil }, "no runner set"},
		"repository twice":              {func(c *Config) { c.Repositories = []string{"octo/alpha", "Octo/Alpha"} }, "twice"},
		"runner set twice":              {func(c *Config) { c.RunnerSets = map[string]RunnerSet{"a": {}, "A": {}} }, "two runner sets"},
		"empty runner set":              {func(c *Config) { c.RunnerSets = map[string]RunnerSet{"": {}} }, "name of runner set"},
		"space in a set":                {func(c *Config) { c.RunnerSets = map[string]RunnerSet{"a b": {}} }, "name of runner set"},
		"NUL byte in a set":             {func(c *Config) { c.RunnerSets = map[string]RunnerSet{"a\x00": {}} }, "name of runner set"},
		"quote in an image":             {func(c *Config) { c.RunnerSets = map[string]RunnerSet{"a": {Image: "a'b"}} }, "name of an image"},
		"line in an image":              {func(c *Config) { c.RunnerSets = map[string]RunnerSet{"a": {Image: "a\n"}} }, "name of an image"},
		"option as an image":            {func(c *Config) { c.RunnerSets = map[string]RunnerSet{"a": {Image: "--privileged"}} }, "name of an image"},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := f.config()
			tt.change(&cfg)
			_, err := New(cfg)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("error = %v, want one about %q", err, tt.want)
			}
			if strings.Contains(err.Error(), canary) {
				t.Errorf("error %q has the key", err)
			}
		})
	}

	for _, repository := range []string{
		"", "alpha", "octo/", "/alpha", "octo/alpha/", "octo/../alpha", "octo/..", "./alpha",
		"octo/al pha", "octo/alpha?x", "octo/alpha\n", "Enterprises/octo", "https://github.com/octo/alpha",
		"octo/\u212Ait", // It is octo/kit in lower case.
	} {
		cfg := f.config()
		cfg.Repositories = append(cfg.Repositories, repository)
		for _, cfg.Discover = range []string{"", "octo"} {
			if _, err := New(cfg); err == nil || !strings.Contains(err.Error(), "is not a repository") {
				t.Errorf("repository %q: error = %v", repository, err)
			}
		}
	}
}

func TestNewAccount(t *testing.T) {
	f := newFake(t)
	for mode, change := range map[string]func(*Config, string){
		"the name of an organization": func(c *Config, name string) { c.Organization = name },
		"the name of an account":      func(c *Config, name string) { c.Discover = name },
	} {
		for name, valid := range map[string]bool{
			"octo": true, "Octo-1_x": true,
			"octo/alpha": false, "octo/": false, "..": false, ".": false, "oc to": false, " ": false, "octo?x": false,
			"octo\n": false, "Enterprises": false, "https://github.com/octo": false, "\u212Aite": false,
		} {
			cfg := f.config()
			cfg.Repositories = nil
			change(&cfg, name)
			if _, err := New(cfg); (err == nil) != valid || !valid && !strings.Contains(err.Error(), "is not "+mode) {
				t.Errorf("%q as %s: error = %v, want one: %t", name, mode, err, !valid)
			}
		}
	}
}

func TestSetupScript(t *testing.T) {
	f := newFake(t)
	cfg := f.config()
	cfg.RunnerSets["other"] = RunnerSet{Image: "registry.example:5000/a/b:1@sha256:0"}
	p := f.provider(cfg)
	for set, want := range map[string]string{
		"small":   "image='" + DefaultImage + "'\n",
		"other":   "image='registry.example:5000/a/b:1@sha256:0'\n",
		"unknown": "echo 'onejob: this runner set is not configured' >&2\nexit 1\n",
	} {
		if got := p.SetupScript(set); !strings.HasPrefix(got, want) {
			t.Errorf("%s: script = %q, want %q first", set, got, want)
		}
	}
}

func TestNewRunner(t *testing.T) {
	const name = "onejob-1"
	for test, tt := range map[string]struct {
		prepare func(f *fakeGitHub)
		queue   jobs.Queue // testQueue if empty
		want    string     // in the error
		// requests are those that change something.
		requests []string
	}{
		"new": {requests: []string{"register runner"}},
		"exists": {
			prepare: func(f *fakeGitHub) { f.addRunner(name, 1, false) },
			requests: []string{
				"register runner", "remove runner", "register runner",
			},
		},
		"exists with a job": {
			prepare:  func(f *fakeGitHub) { f.addRunner(name, 1, true) },
			want:     "has a job",
			requests: []string{"register runner", "remove runner"},
		},
		"exists in another scale set": {
			prepare:  func(f *fakeGitHub) { f.addRunner(name, f.addScaleSet("other").id, false) },
			want:     "another scale set",
			requests: []string{"register runner"},
		},
		"exists again and again": {
			prepare: func(f *fakeGitHub) {
				f.answer = func(request string, _ *http.Request) (*http.Response, error) {
					if request == "register runner" {
						return response(http.StatusConflict, exception("AgentExistsException")), nil
					}
					return nil, nil
				}
			},
			want:     "cannot register the runner: HTTP 409",
			requests: []string{"register runner", "register runner"},
		},
		"another conflict": {
			prepare: func(f *fakeGitHub) {
				f.answer = func(request string, _ *http.Request) (*http.Response, error) {
					if request == "register runner" {
						return response(http.StatusConflict, exception("OtherException")), nil
					}
					return nil, nil
				}
			},
			want:     "cannot register the runner: HTTP 409",
			requests: []string{"register runner"},
		},
		// The library sends the request again, and GitHub knows the name by then.
		"lost answer": {
			prepare: func(f *fakeGitHub) {
				lost := false
				f.answer = func(request string, r *http.Request) (*http.Response, error) {
					if request == "register runner" && !lost {
						lost = true
						f.addRunner(name, 1, false)
						return nil, errors.New("connection reset")
					}
					return nil, nil
				}
			},
			requests: []string{"register runner", "register runner", "remove runner", "register runner"},
		},
		"no scale set": {
			prepare: func(f *fakeGitHub) { f.scaleSets = nil },
			want:    "scale set does not exist",
		},
		"unknown queue": {
			queue: jobs.Queue{RunnerSet: "small", Name: "octo/other"},
			want:  "not configured",
		},
		"no configuration": {
			prepare:  func(f *fakeGitHub) { f.answerRunner("null") },
			want:     "there is no configuration",
			requests: []string{"register runner"},
		},
		"empty configuration": {
			prepare:  func(f *fakeGitHub) { f.answerRunner(`{"encodedJITConfig":""}`) },
			want:     "configuration of the runner is not valid",
			requests: []string{"register runner"},
		},
		"quote in the configuration": {
			prepare:  func(f *fakeGitHub) { f.answerRunner(`{"encodedJITConfig":"` + canary + `'"}`) },
			want:     "configuration of the runner is not valid",
			requests: []string{"register runner"},
		},
		"line break in the configuration": {
			prepare:  func(f *fakeGitHub) { f.answerRunner(`{"encodedJITConfig":"Y2Fu\nYXJ5"}`) },
			want:     "configuration of the runner is not valid",
			requests: []string{"register runner"},
		},
	} {
		t.Run(test, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newFake(t)
				f.addScaleSet("small")
				if tt.prepare != nil {
					tt.prepare(f)
				}
				queue := tt.queue
				if queue == (jobs.Queue{}) {
					queue = testQueue
				}
				runner, err := f.provider(f.config()).NewRunner(t.Context(), queue, name)
				f.wantRequests([]string{"register runner", "remove runner", "create scale set"}, tt.requests)
				if tt.want != "" {
					if err == nil || !strings.Contains(err.Error(), tt.want) || strings.Contains(err.Error(), canary) {
						t.Errorf("error = %v, want one with %q", err, tt.want)
					}
					if runner != (jobs.Runner{}) {
						t.Error("there is a runner in spite of the error")
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				// The last one that was registered, not one that was replaced.
				want := "export ACTIONS_RUNNER_INPUT_JITCONFIG='" + jitConfig(f.lastID) + "'\nimage='" + DefaultImage + "'\n"
				if !strings.HasPrefix(runner.Script, want) {
					t.Errorf("script = %q, want %q first", runner.Script, want)
				}
				if len(f.runners) != 1 {
					t.Errorf("runners = %+v, want one", f.runners)
				}
			})
		})
	}
}

func (f *fakeGitHub) answerRunner(body string) {
	f.answer = func(request string, _ *http.Request) (*http.Response, error) {
		if request == "register runner" {
			return response(http.StatusOK, body), nil
		}
		return nil, nil
	}
}

// wantRequests compares the names of requests, without their time.
func (f *fakeGitHub) wantRequests(names, want []string) {
	f.t.Helper()
	var got []string
	for _, event := range f.events {
		if _, name, _ := strings.Cut(event, " "); slices.Contains(names, name) {
			got = append(got, name)
		}
	}
	if !slices.Equal(got, want) {
		f.t.Errorf("requests = %q, want %q", got, want)
	}
}

func TestRemoveRunner(t *testing.T) {
	const name = "onejob-1"
	refuse := func(request string, status int, body string, headers ...string) func(*fakeGitHub) {
		return func(f *fakeGitHub) {
			f.addRunner(name, 1, false)
			f.answer = func(got string, _ *http.Request) (*http.Response, error) {
				if got == request {
					return response(status, body, headers...), nil
				}
				return nil, nil
			}
		}
	}
	for test, tt := range map[string]struct {
		prepare func(f *fakeGitHub)
		queue   jobs.Queue // testQueue if empty
		removed bool
		want    string // in the error
		// kept is true if the runner must not be asked to go.
		kept bool
	}{
		"idle": {
			prepare: func(f *fakeGitHub) { f.addRunner(name, 1, false) },
			removed: true,
		},
		"with a job": {prepare: func(f *fakeGitHub) { f.addRunner(name, 1, true) }},
		"gone":       {prepare: func(*fakeGitHub) {}, removed: true, kept: true},
		"gone in between": {
			prepare: refuse("remove runner", http.StatusNotFound, exception("AgentNotFoundException")),
			removed: true,
		},
		// The library sends the request again.
		"lost answer": {
			prepare: func(f *fakeGitHub) {
				f.addRunner(name, 1, false)
				f.answer = func(request string, _ *http.Request) (*http.Response, error) {
					if request == "remove runner" && len(f.runners) > 0 {
						f.runners = nil
						return nil, errors.New("connection reset")
					}
					return nil, nil
				}
			},
			removed: true,
		},
		"another scale set": {
			prepare: func(f *fakeGitHub) { f.addRunner(name, f.addScaleSet("other").id, false) },
			want:    "another scale set", kept: true,
		},
		"no scale set": {
			prepare: func(f *fakeGitHub) {
				f.addRunner(name, 1, false)
				f.scaleSets = nil
			},
			want: "scale set does not exist", kept: true,
		},
		"another 404 for the runner": {
			prepare: refuse("remove runner", http.StatusNotFound, `{"message":"Not Found"}`),
			want:    "cannot remove the runner: HTTP 404, check the client ID and the private key",
		},
		"another 404 for its name": {
			prepare: refuse("get runner", http.StatusNotFound, "<html>"),
			want:    "cannot look up the runner: HTTP 404", kept: true,
		},
		"no access": {
			prepare: refuse("get registration", http.StatusForbidden, `{"message":"Not accessible"}`),
			want:    "cannot look up the runner: HTTP 403, check the client ID and the private key", kept: true,
		},
		"another conflict": {
			prepare: refuse("remove runner", http.StatusConflict, exception("OtherException")),
			want:    "cannot remove the runner: HTTP 409",
		},
		"server error": {
			prepare: refuse("remove runner", http.StatusInternalServerError, ""),
			want:    "cannot remove the runner: HTTP 500",
		},
		"another success": {
			prepare: refuse("remove runner", http.StatusOK, ""),
			want:    "cannot remove the runner: unexpected answer",
		},
		// The limit has the last word, whatever else the answer says.
		"rate limit about a job": {
			prepare: refuse("remove runner", http.StatusTooManyRequests,
				exception("JobStillRunningException"), "Retry-After", "7200"),
			want: "cannot remove the runner: rate limit",
		},
		"rate limit about a missing runner": {
			prepare: refuse("remove runner", http.StatusForbidden,
				exception("AgentNotFoundException"), "Retry-After", "60"),
			want: "cannot remove the runner: rate limit",
		},
		"unknown repository": {
			prepare: func(f *fakeGitHub) { f.addRunner(name, 1, false) },
			queue:   jobs.Queue{RunnerSet: "small", Name: "octo/other"},
			want:    "not configured", kept: true,
		},
		"unknown spelling": {
			prepare: func(f *fakeGitHub) { f.addRunner(name, 1, false) },
			queue:   jobs.Queue{RunnerSet: "small", Name: "Octo/alpha"},
			want:    "not configured", kept: true,
		},
	} {
		t.Run(test, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newFake(t)
				f.addScaleSet("small")
				tt.prepare(f)
				queue := tt.queue
				if queue == (jobs.Queue{}) {
					queue = testQueue
				}
				ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
				defer cancel()
				removed, err := f.provider(f.config()).RemoveRunner(ctx, queue, name)
				if removed != tt.removed || (err == nil) != (tt.want == "") {
					t.Fatalf("RemoveRunner = %t, %v, want %t and an error with %q", removed, err, tt.removed, tt.want)
				}
				if err != nil && (!strings.Contains(err.Error(), tt.want) || strings.Contains(err.Error(), canary)) {
					t.Errorf("error = %v, want one with %q", err, tt.want)
				}
				asked := slices.ContainsFunc(f.events, func(e string) bool { return strings.HasSuffix(e, "remove runner") })
				if asked == tt.kept {
					t.Errorf("GitHub was asked to remove the runner: %t, want %t", asked, !tt.kept)
				}
				if tt.queue != (jobs.Queue{}) && len(f.events) > 0 {
					t.Errorf("requests for an unknown queue: %q", f.events)
				}
			})
		})
	}
}

// All queues share the requests that GitHub allows, and the pool asks about each
// machine every 10 seconds.
func TestRemoveRunnerRefused(t *testing.T) {
	refused := func() *http.Response { return response(http.StatusForbidden, "") }
	failed := func() *http.Response { return response(http.StatusBadRequest, "") }
	limited := func(headers ...string) func() *http.Response {
		return func() *http.Response { return response(http.StatusForbidden, "", headers...) }
	}
	for name, tt := range map[string]struct {
		answers []func() *http.Response // to the first requests
		foreign bool                    // The first runner belongs to another scale set.
		alone   []string                // requests before GitHub answers
		// after is when it does. Then there is a request for each machine.
		after time.Duration
	}{
		"other error":         {answers: []func() *http.Response{failed}},
		"refused":             {[]func() *http.Response{refused, refused}, false, []string{"0s", "1m0s"}, 2 * time.Minute},
		"refused, then error": {[]func() *http.Response{refused, failed}, false, []string{"0s", "1m0s"}, 2 * time.Minute},
		"refused, then limited": {
			[]func() *http.Response{refused, limited("Retry-After", "65")},
			false,
			[]string{"0s", "1m0s"},
			130 * time.Second,
		},
		"limited without a time": {
			[]func() *http.Response{limited("X-RateLimit-Remaining", "0")},
			false,
			[]string{"0s"},
			time.Minute,
		},
		// The first machine must not use up the only attempt every time.
		"refused, then foreign": {[]func() *http.Response{refused}, true, []string{"0s"}, time.Minute},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newFake(t)
				f.addScaleSet("small")
				if tt.foreign {
					f.addRunner("onejob-1", 999, false)
				}
				answers := tt.answers
				f.answer = func(request string, _ *http.Request) (*http.Response, error) {
					if request != "get runner" || len(answers) == 0 {
						return nil, nil
					}
					answer := answers[0]
					answers = answers[1:]
					return answer(), nil
				}
				p := f.provider(f.config())
				var want []string
				for _, at := range tt.alone {
					want = append(want, at+" get runner")
				}
				const step = 10 * time.Second
				for at := time.Duration(0); at < 150*time.Second; at += step {
					for _, name := range []string{"onejob-1", "onejob-2"} {
						if at >= tt.after {
							want = append(want, at.String()+" get runner")
						}
						before := len(f.events)
						removed, err := p.RemoveRunner(t.Context(), testQueue, name)
						if silent := len(f.events) == before; removed != (err == nil) || silent && err == nil {
							t.Errorf("after %s: RemoveRunner = %t, %v", at, removed, err)
						}
					}
					time.Sleep(step)
				}
				f.wantEvents([]string{"get runner"}, want...)
			})
		})
	}
}

// The pool logs each error that is new, so a cause at GitHub has one text for as long as it
// lasts. Each minute has one attempt here, and both machines ask every 20 seconds.
func TestRemoveRunnerErrors(t *testing.T) {
	type answer struct {
		request string // the one that fails
		status  int
		wait    string // for a rate limit, or empty
	}
	const (
		lookup  = "github: cannot look up the runner: "
		refused = lookup + "HTTP 403, check the client ID"
		limited = lookup + "rate limit"
	)
	for name, tt := range map[string]struct {
		attempts [3]answer
		stop     int       // the number of the attempt that is stopped, if there is one
		want     [3]string // the error of each attempt, and of the calls until the next one
	}{
		"refused": {
			attempts: [3]answer{{"get runner", 403, ""}, {"get runner", 403, ""}, {"get runner", 403, ""}},
			want:     [3]string{refused, refused, refused},
		},
		"limited with another wait each time": {
			attempts: [3]answer{{"get runner", 403, "60"}, {"get runner", 403, "42"}, {"get runner", 403, "7"}},
			want:     [3]string{limited, limited, limited},
		},
		"limited in another request": {
			attempts: [3]answer{{"get runner", 403, "60"}, {"get scale set", 403, "60"}, {"remove runner", 403, "60"}},
			want:     [3]string{limited, limited, limited},
		},
		"refused, then limited": {
			attempts: [3]answer{{"get runner", 403, ""}, {"get runner", 403, "60"}, {"get runner", 403, ""}},
			want:     [3]string{refused, limited, refused},
		},
		"refused with another status": {
			attempts: [3]answer{{"get runner", 403, ""}, {"remove runner", 404, ""}, {"remove runner", 404, ""}},
			want: [3]string{
				refused, "github: cannot remove the runner: HTTP 404", "github: cannot remove the runner: HTTP 404",
			},
		},
		// This is no refusal, but the next attempt still waits for a minute.
		"another error in between": {
			attempts: [3]answer{{"get runner", 403, ""}, {"get runner", 400, ""}, {"get runner", 403, ""}},
			want:     [3]string{refused, lookup + "HTTP 400", refused},
		},
		"an attempt is stopped": {
			attempts: [3]answer{{"get runner", 403, ""}, {"get runner", 403, ""}, {"get runner", 403, ""}},
			stop:     1,
			want:     [3]string{refused, refused, refused},
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newFake(t)
				set := f.addScaleSet("small")
				f.addRunner("onejob-1", set.id, true)
				f.addRunner("onejob-2", set.id, true)
				stop := func() {}
				f.answer = func(request string, _ *http.Request) (*http.Response, error) {
					answer := tt.attempts[int(time.Since(f.began)/time.Minute)]
					if request != answer.request {
						return nil, nil
					}
					stop()
					if answer.wait == "" {
						return response(answer.status, ""), nil
					}
					return response(answer.status, "", "Retry-After", answer.wait), nil
				}
				p := f.provider(f.config())
				seen := map[string]bool{}
				for i, want := range tt.want {
					if i > 0 && i == tt.stop {
						ctx, cancel := context.WithCancel(t.Context())
						stop = cancel
						if _, err := p.RemoveRunner(ctx, testQueue, "onejob-1"); !errors.Is(err, context.Canceled) {
							t.Errorf("the call that is stopped: error = %v", err)
						}
						stop = func() {}
					}
					for range 3 {
						for _, runner := range []string{"onejob-1", "onejob-2"} {
							f.wantRemove(p, testQueue.Name, runner, false, want)
							_, err := p.RemoveRunner(t.Context(), testQueue, runner)
							if err == nil || strings.Contains(err.Error(), "try again after") {
								t.Fatalf("error = %v, want one without a time", err)
							}
							seen[err.Error()] = true
						}
						time.Sleep(20 * time.Second)
					}
				}
				causes := map[string]bool{}
				for _, want := range tt.want {
					causes[want] = true
				}
				if len(seen) != len(causes) {
					t.Errorf("%d texts, want %d: %q", len(seen), len(causes), slices.Sorted(maps.Keys(seen)))
				}
			})
		})
	}
}

// Calls for several machines overlap, and the last one to end can know less.
func TestLateErrorAfterRefusal(t *testing.T) {
	for name, tt := range map[string]struct {
		first, late *http.Response
		pause       time.Duration
		want        string // the error during the pause
	}{
		"other error": {
			response(http.StatusForbidden, ""), response(http.StatusBadRequest, ""), time.Minute, "HTTP 403",
		},
		"refused": {
			response(http.StatusForbidden, "", "Retry-After", "600"), response(http.StatusForbidden, ""),
			10 * time.Minute, "rate limit",
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newFake(t)
				f.addScaleSet("small")
				f.answer = func(request string, r *http.Request) (*http.Response, error) {
					switch {
					case request != "get runner" || time.Since(f.began) > 2*time.Second:
						return nil, nil
					case strings.Contains(r.URL.RawQuery, "late"):
						time.Sleep(2 * time.Second)
						return tt.late, nil
					}
					return tt.first, nil
				}
				p := f.provider(f.config())
				var late sync.WaitGroup
				late.Go(func() {
					if _, err := p.RemoveRunner(t.Context(), testQueue, "late"); err == nil {
						t.Error("there is no error for the late call")
					}
				})
				synctest.Wait()
				if _, err := p.RemoveRunner(t.Context(), testQueue, "onejob-1"); err == nil {
					t.Error("there is no error for the first answer")
				}
				late.Wait()
				time.Sleep(tt.pause - time.Since(f.began) - time.Second)
				f.silent(func() { f.wantRemove(p, testQueue.Name, "onejob-1", false, tt.want) })
				time.Sleep(time.Second)
				f.wantRemove(p, testQueue.Name, "onejob-1", true, "")
			})
		})
	}
}

// An attempt can find nothing out about a longer pause that began after it.
func TestAttemptDuringLongerPause(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFake(t)
		f.addScaleSet("small")
		f.answer = func(request string, r *http.Request) (*http.Response, error) {
			switch {
			case request != "get runner":
				return nil, nil
			case strings.Contains(r.URL.RawQuery, "slow"):
				time.Sleep(15 * time.Second)
				return response(http.StatusForbidden, "", "Retry-After", "600"), nil
			case time.Since(f.began) == 0:
				return response(http.StatusForbidden, "", "Retry-After", "5"), nil
			}
			time.Sleep(10 * time.Second)
			return response(http.StatusBadRequest, ""), nil
		}
		p := f.provider(f.config())
		var slow sync.WaitGroup
		slow.Go(func() { f.wantRemove(p, testQueue.Name, "slow", false, "rate limit") })
		synctest.Wait()
		f.wantRemove(p, testQueue.Name, "onejob-1", false, "rate limit")
		time.Sleep(10 * time.Second)
		f.wantRemove(p, testQueue.Name, "onejob-1", false, "HTTP 400") // 20 seconds after the start
		slow.Wait()
		f.silent(func() { f.wantRemove(p, testQueue.Name, "onejob-1", false, "rate limit") })
	})
}

// Otherwise the requests would grow with the number of machines.
func TestOneCallAfterRefusal(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFake(t)
		f.addScaleSet("small")
		asked, release := make(chan struct{}, 2), make(chan struct{})
		f.answer = func(request string, _ *http.Request) (*http.Response, error) {
			if request != "get runner" {
				return nil, nil
			}
			if asked <- struct{}{}; time.Since(f.began) > 0 {
				<-release
			}
			return response(http.StatusForbidden, ""), nil
		}
		p := f.provider(f.config())
		ask := func() {
			if _, err := p.RemoveRunner(t.Context(), testQueue, "onejob-1"); err == nil {
				t.Error("there is no error")
			}
		}
		ask()
		<-asked
		time.Sleep(time.Minute)
		go ask()
		<-asked
		go ask()
		synctest.Wait()
		if len(asked) > 0 {
			t.Error("a second call sent a request before the first one had its answer")
		}
		close(release)
	})
}

// The library waits for a token that another call requests, and does not look at
// the context. This is not in a bubble, because a mutex does not count as blocked.
func TestCancelWhileAnotherCallHangs(t *testing.T) {
	f := newFake(t)
	f.addScaleSet("small")
	reached, release := make(chan struct{}), make(chan struct{})
	f.answer = func(request string, _ *http.Request) (*http.Response, error) {
		if request == "get token" {
			close(reached) // It panics if a second call gets here.
			<-release
		}
		return nil, nil
	}
	p := f.provider(f.config())
	first := make(chan error, 1)
	go func() {
		_, err := p.RemoveRunner(t.Context(), testQueue, "onejob-1")
		first <- err
	}()
	<-reached

	ctx, cancel := context.WithCancel(t.Context())
	second := make(chan error, 1)
	go func() {
		_, err := p.RemoveRunner(ctx, testQueue, "onejob-2")
		second <- err
	}()
	cancel()
	if err := <-second; !errors.Is(err, context.Canceled) {
		t.Errorf("error = %v, want %v", err, context.Canceled)
	}
	close(release)
	if err := <-first; err != nil {
		t.Errorf("the first call: %v", err)
	}
}

// A connection can die without being closed. Requests must not wait for it for as
// long as the system does.
func TestDeadConnection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server := httptest.NewTestServer(t, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			if r.ProtoMajor != 2 {
				t.Errorf("protocol = %s, want HTTP/2", r.Proto)
			}
		}))
		server.EnableHTTP2 = true
		dial := transportOf(t, server.Client()).DialTLSContext

		client := newHTTPClient()
		defer client.CloseIdleConnections()
		client.Timeout = 20 * time.Second
		transport := transportOf(t, client)
		transport.Proxy = nil // The environment can have one.
		transport.TLSClientConfig.InsecureSkipVerify = true
		var last *lossyConn
		transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
			conn, err := dial(ctx, network, address)
			if err != nil {
				return nil, err
			}
			// The client does TLS itself.
			plain, ok := conn.(interface{ NetConn() net.Conn })
			if !ok {
				return nil, fmt.Errorf("connection = %T, want one with TLS", conn)
			}
			last = &lossyConn{Conn: plain.NetConn()}
			return last, nil
		}
		get := func() error {
			response, err := client.Get("https://service.example/")
			if err != nil {
				return err
			}
			return response.Body.Close()
		}

		if err := get(); err != nil {
			t.Fatal(err)
		}
		last.dead.Store(true)
		died := time.Now()
		err := get()
		if err == nil {
			t.Fatal("the connection is not dead")
		}
		for err != nil && time.Since(died) < 5*time.Minute {
			err = get()
		}
		if got := time.Since(died); err != nil || got > 45*time.Second {
			t.Errorf("the first request that worked was after %s, error = %v", got, err)
		}
	})
}

func transportOf(t *testing.T, client *http.Client) *http.Transport {
	t.Helper()
	transport, ok := client.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("transport = %T", client.Transport)
	}
	return transport
}

// lossyConn loses everything that is sent once it is dead.
type lossyConn struct {
	net.Conn
	dead atomic.Bool
}

func (c *lossyConn) Write(b []byte) (int, error) {
	if c.dead.Load() {
		return len(b), nil
	}
	return c.Conn.Write(b)
}

func TestErrorsHideCredentials(t *testing.T) {
	// If an answer cannot be decoded, the error of the library has what the decoder
	// did not read. That is only the end of a long answer, because the decoder reads
	// some hundred bytes at once.
	malformed := `{"id":x` + strings.Repeat(" ", 4096) + `,"token":"` + canary + `","encodedJITConfig":"` + canary + `"}`
	operations := map[string]func(*fakeGitHub, *Provider) error{
		"NewRunner": func(f *fakeGitHub, p *Provider) error {
			_, err := p.NewRunner(f.t.Context(), testQueue, "onejob-1")
			return err
		},
		"Run": func(f *fakeGitHub, p *Provider) error {
			stop := f.run(p)
			synctest.Wait()
			stop()
			// The fake looks for credentials in the whole log.
			_, text, _ := strings.Cut(f.log.String(), "level=WARN")
			return errors.New(text)
		},
	}
	malformedAnswer := func(*http.Request) (*http.Response, error) {
		return response(http.StatusOK, malformed), nil
	}
	created := func(*http.Request) (*http.Response, error) {
		return response(http.StatusCreated, malformed), nil
	}
	for name, tt := range map[string]struct {
		operation, request string
		answer             func(*http.Request) (*http.Response, error)
		want               string
	}{
		"installation":       {"NewRunner", "get installation", malformedAnswer, "HTTP 404"},
		"token of the App":   {"NewRunner", "get token", created, "unexpected answer"},
		"registration token": {"NewRunner", "get registration", created, "unexpected answer"},
		"refused registration": {"NewRunner", "get registration", func(*http.Request) (*http.Response, error) {
			return response(http.StatusForbidden, malformed), nil
		}, "HTTP 403"},
		"connection":           {"NewRunner", "get connection", malformedAnswer, "unexpected answer"},
		"runner configuration": {"NewRunner", "register runner", malformedAnswer, "unexpected answer"},
		"session":              {"Run", "open session", malformedAnswer, "unexpected answer"},
		"message":              {"Run", "poll", malformedAnswer, "unexpected answer"},
		"refused poll": {"Run", "poll", func(*http.Request) (*http.Response, error) {
			return response(http.StatusBadRequest, malformed), nil
		}, "HTTP 400"},
		"network error with text of the other side": {"Run", "poll", func(r *http.Request) (*http.Response, error) {
			// The library does not send a request again after an error of this type.
			return nil, &tls.CertificateVerificationError{Err: fmt.Errorf("answer %q", r.URL.RawQuery)}
		}, "cannot poll for jobs: tls: failed to verify certificate: answer"},
		"network error of the lookup": {"NewRunner", "get installation", func(*http.Request) (*http.Response, error) {
			return nil, &tls.CertificateVerificationError{Err: fmt.Errorf("answer %q", canary)}
		}, "cannot look up the scale set: tls: failed to verify certificate: answer"},
		"URL that is not valid": {"Run", "open session", func(*http.Request) (*http.Response, error) {
			return response(http.StatusOK, `{"messageQueueUrl":"https://queue.example:`+canary+`/","statistics":{}}`), nil
		}, "cannot poll for jobs: invalid port"},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newFake(t)
				f.addScaleSet("small")
				f.answer = func(request string, r *http.Request) (*http.Response, error) {
					if request == tt.request {
						return tt.answer(r)
					}
					return nil, nil
				}
				err := operations[tt.operation](f, f.provider(f.config()))
				if err == nil || !strings.Contains(err.Error(), tt.want) || strings.Contains(err.Error(), canary) {
					t.Errorf("error = %v, want one with %q", err, tt.want)
				}
			})
		})
	}
}
