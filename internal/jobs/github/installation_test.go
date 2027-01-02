package github

import (
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// configs has one of each kind. They all serve something of octo.
func (f *fakeGitHub) configs() map[string]Config {
	return map[string]Config{
		"list": f.config(), "discover": f.discovering(), "organization": f.organizing(""),
	}
}

func (f *fakeGitHub) answerLookup(answer func(r *http.Request) (*http.Response, error)) {
	f.answer = func(request string, r *http.Request) (*http.Response, error) {
		if request == "get installation" {
			return answer(r)
		}
		return nil, nil
	}
}

func encode(t *testing.T, value any) string {
	t.Helper()
	out, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

// The fake refuses a token that is not for the installation of the account.
func TestLookup(t *testing.T) {
	for mode, tt := range map[string]struct{ demand, lookups string }{
		"list":         {"map[octo/alpha:0 other/beta:0]", "repos/octo/alpha repos/other/beta"},
		"discover":     {"map[octo/alpha#1:0]", "users/octo"},
		"organization": {"map[octo:0]", "orgs/Octo"},
	} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newFake(t)
				f.installations["other"] = 34
				cfg := f.configs()[mode]
				switch mode {
				case "list":
					cfg.Repositories = append(cfg.Repositories, "other/beta")
				case "discover":
					f.install(1, "octo/alpha", 0)
				}
				stop := f.run(f.provider(cfg))
				synctest.Wait()
				stop()
				f.wantDemand(tt.demand)
				var lookups []string
				for _, event := range f.allEvents() {
					if _, where, ok := strings.Cut(event, "get installation "); ok {
						lookups = append(lookups, where)
					}
				}
				slices.Sort(lookups)
				if got := strings.Join(slices.Compact(lookups), " "); got != tt.lookups {
					t.Errorf("lookups = %s, want %s", got, tt.lookups)
				}
			})
		})
	}
}

func TestLookupAnswers(t *testing.T) {
	const moved = "https://api.github.com/repositories/1/installation"
	type answer struct {
		status  int
		body    any // text, or something to encode
		headers []string
	}
	for name, tt := range map[string]struct {
		answers []answer // to the first requests, and then the fake answers
		want    string   // the error, or empty
	}{
		"not installed":   {[]answer{{status: 404, body: `{"message":"Not Found"}`}}, "HTTP 404, check the client ID and the private key, that the GitHub App is installed"},
		"another account": {[]answer{{status: 200, body: installation(12, "octopus")}}, "HTTP 404"},
		"no account":      {[]answer{{status: 200, body: `{"id":12}`}}, "HTTP 404"},
		"no ID":           {[]answer{{status: 200, body: `{"account":{"login":"octo"}}`}}, "HTTP 404"},
		"negative ID":     {[]answer{{status: 200, body: installation(-12, "octo")}}, "HTTP 404"},
		"another success": {[]answer{{status: 201, body: `{"token":"` + canary + `-octo"}`}}, "HTTP 404"},
		"not JSON":        {[]answer{{status: 200, body: "<html>"}}, "HTTP 404"},
		"refused":         {[]answer{{status: 403}}, "HTTP 403, check the client ID and the private key, that the GitHub App is installed"},
		// The library tries this 5 times.
		"limited": {
			slices.Repeat([]answer{{status: 429, headers: []string{"Retry-After", "70"}}}, 5),
			"cannot look up the runner: rate limit",
		},
		"limited in the body": {
			[]answer{{status: 403, body: `{"message":"You have exceeded a secondary rate limit."}`}},
			"rate limit",
		},
		"server errors": {[]answer{{status: 500}, {status: 502}}, ""},
		"renamed": {
			[]answer{{status: 301, headers: []string{"Location", moved}}, {status: 200, body: installation(12, "octo")}},
			"",
		},
		"moved to another account": {
			[]answer{{status: 301, headers: []string{"Location", moved}}, {status: 200, body: installation(34, "other")}},
			"HTTP 404",
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newFake(t)
				f.installations["other"] = 34
				f.addScaleSet("small")
				answers := tt.answers
				f.answerLookup(func(*http.Request) (*http.Response, error) {
					if len(answers) == 0 {
						return nil, nil
					}
					a := answers[0]
					answers = answers[1:]
					body, isText := a.body.(string)
					if !isText {
						body = encode(t, a.body)
					}
					return response(a.status, body, a.headers...), nil
				})
				f.wantRemove(f.provider(f.config()), testQueue.Name, testRunner, tt.want == "", tt.want)
				if tt.want != "" {
					f.wantEvents([]string{"get token"})
				}
			})
		})
	}
}

// The App is removed from the account and installed again, which gives it another ID.
func TestInstalledAgain(t *testing.T) {
	for mode, queue := range map[string]string{
		"list": "octo/alpha", "discover": "octo/alpha#1", "organization": "octo",
	} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newFake(t)
				cfg := f.configs()[mode]
				if mode == "discover" {
					f.install(1, "octo/alpha", 0)
				}
				p := f.provider(cfg)
				defer f.run(p)()
				f.after(time.Minute)
				f.register(p, queue, testRunner)
				f.setInstallation(0)
				f.after(time.Hour + 5*time.Second) // The queue needs a new token.
				f.wantRemove(p, queue, testRunner, false, "HTTP 404")
				f.setInstallation(13)
				f.after(time.Hour + 70*time.Second)
				f.wantRemove(p, queue, testRunner, true, "")
				f.register(p, queue, "onejob-2")
			})
		})
	}
}

// The pool deletes the machine of a runner that counts as removed.
func TestRemoveRunnerWhileLookupFails(t *testing.T) {
	for name, fail := range map[string]func() (*http.Response, error){
		"not found":     func() (*http.Response, error) { return response(http.StatusNotFound, ""), nil },
		"server error":  func() (*http.Response, error) { return response(http.StatusBadGateway, ""), nil },
		"network error": func() (*http.Response, error) { return nil, errors.New("connection reset") },
	} {
		for mode, queue := range map[string]string{"list": "octo/alpha", "organization": "octo"} {
			t.Run(name+", "+mode, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					f := newFake(t)
					home := map[string]string{"list": "octo/alpha", "organization": organizationHome}[mode]
					set := f.addScaleSetIn(home, "small").id
					f.addRunnerIn(home, "waiting", set, false)
					f.addRunnerIn(home, "busy", set, true)
					f.answerLookup(func(*http.Request) (*http.Response, error) {
						if time.Since(f.began) < 5*time.Minute {
							return fail()
						}
						return nil, nil
					})
					p := f.provider(f.configs()[mode]) // There was no earlier request.
					for time.Since(f.began) < 4*time.Minute {
						for _, name := range []string{"waiting", "busy", "gone"} {
							f.wantRemove(p, queue, name, false, "cannot look up the runner")
						}
						time.Sleep(10 * time.Second)
					}
					f.after(7 * time.Minute)
					f.wantRemove(p, queue, "waiting", true, "")
					f.wantRemove(p, queue, "busy", false, "")
				})
			})
		}
	}
}

// Only the Actions service knows whether a runner exists. The queue can need new tokens
// right before the request to remove it, and their failure must not count as the answer.
func TestRemoveRunnerWhileTokensFail(t *testing.T) {
	for name, tt := range map[string]struct {
		request string
		status  int
		want    string
	}{
		"lookup":                     {"get installation", 404, "HTTP 404"},
		"lookup, redirected nowhere": {"get installation", 301, "HTTP 301"},
		"token":                      {"get token", 404, "HTTP 404"},
		"registration":               {"get registration", 404, "HTTP 404"},
		"registration, as a success": {"get registration", 200, "unexpected answer"},
		"connection":                 {"get connection", 404, "HTTP 404"},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newFake(t)
				f.addRunner(testRunner, f.addScaleSet("small").id, true)
				expired := false
				f.answer = func(request string, _ *http.Request) (*http.Response, error) {
					switch {
					case request == "get scale set":
						time.Sleep(time.Hour) // The token expires.
						expired = true
					case request == tt.request && expired:
						return response(tt.status, exception("AgentNotFoundException")), nil
					}
					return nil, nil
				}
				f.wantRemove(f.provider(f.config()), testQueue.Name, testRunner, false, "cannot remove the runner: "+tt.want)
				f.wantEvents([]string{"get runner", "get scale set", "remove runner"}, "0s get runner", "0s get scale set")
			})
		})
	}
}

// Discovery is one request cycle for everything, so its delay stays short.
func TestLookupOfDiscoverIsRefused(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFake(t)
		f.install(1, "octo/alpha", 0)
		f.setInstallation(0)
		defer f.run(f.provider(f.discovering()))()
		f.after(3*time.Minute + 30*time.Second)
		var want []string
		for _, at := range []string{"0s", "1s", "3s", "7s", "15s", "31s", "1m3s", "2m3s", "3m3s"} {
			want = append(want, at+" get installation users/octo")
		}
		f.wantEvents([]string{"get installation", "get token"}, want...)
		f.setInstallation(12)
		f.after(5 * time.Minute)
		f.wantDemand("map[octo/alpha#1:0]")
	})
}
