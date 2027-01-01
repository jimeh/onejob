package github

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestQueues(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFake(t)
		cfg := f.config()
		cfg.Repositories = []string{"Octo/Alpha", "octo/beta", "octo/gamma"}
		cfg.RunnerSets["large"] = RunnerSet{}
		existing := f.addScaleSet("small")
		existing.assigned = 2
		f.answer = func(request string, r *http.Request) (*http.Response, error) {
			if request == "get registration" && strings.Contains(r.URL.Path, "/beta/") {
				return response(http.StatusNotFound, `{"message":"Not Found"}`), nil
			}
			return nil, nil
		}
		stop := f.run(f.provider(cfg))
		synctest.Wait()

		// The queues have no order.
		slices.Sort(f.events)
		f.wantEvents([]string{"demand"},
			"0s demand octo/alpha large 0",
			"0s demand octo/alpha small 2",
			"0s demand octo/gamma large 0",
			"0s demand octo/gamma small 0",
		)
		for _, s := range f.scaleSets {
			if s.session == "" {
				t.Errorf("no session for %s in %s", s.name, s.repository)
			}
		}
		if got := strings.Count(f.log.String(), "level=WARN"); got != 2 {
			t.Errorf("%d warnings, want one for each queue of octo/beta:\n%s", got, &f.log)
		}
		stop()

		if len(f.scaleSets) != 4 {
			t.Errorf("%d scale sets, want 4", len(f.scaleSets))
		}
		for _, s := range f.scaleSets {
			if s.session != "" {
				t.Errorf("the session for %s in %s is still open", s.name, s.repository)
			}
			if want := `group 1, {"disableUpdate":true}`; s != existing && s.settings != want {
				t.Errorf("settings of %s in %s = %s, want %s", s.name, s.repository, s.settings, want)
			}
		}
	})
}

// Two runner sets of a repository need the same tokens. This is not in a bubble,
// because a queue that waits for a mutex does not count as blocked.
func TestTokenRequestHangs(t *testing.T) {
	for _, hang := range []string{"get installation", "get token"} {
		t.Run(hang, func(t *testing.T) { testTokenRequestHangs(t, hang) })
	}
}

func testTokenRequestHangs(t *testing.T, hang string) {
	f := newFake(t)
	cfg := f.config()
	cfg.RunnerSets["large"] = RunnerSet{}
	var hangs atomic.Bool
	polled := make(chan struct{})
	f.answer = func(request string, r *http.Request) (*http.Response, error) {
		switch {
		case request == hang && hangs.CompareAndSwap(false, true):
			<-r.Context().Done()
			return nil, r.Context().Err()
		case request == "poll":
			close(polled) // It panics if the other queue gets here.
		}
		return nil, nil
	}
	stop := f.run(f.provider(cfg))
	select {
	case <-polled:
	case <-time.After(callTimeout / 2):
		t.Error("a queue waits for the token of another one")
	}
	stop()
	demands := 0
	for _, event := range f.events {
		if strings.Contains(event, " demand ") {
			demands++
		}
	}
	if !t.Failed() && demands != 1 {
		t.Errorf("events = %q, want the demand of one queue", f.events)
	}
}

func TestSecondRun(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFake(t)
		p := f.provider(f.config())
		defer f.run(p)()
		synctest.Wait()
		before := len(f.events)
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if err := p.Run(ctx, f); err == nil || !strings.Contains(err.Error(), "called before") {
			t.Errorf("error = %v, want one about the first call", err)
		}
		if got := f.events[before:]; len(got) != 0 {
			t.Errorf("the second call did something: %q", got)
		}
	})
}

func TestDemandAndCapacity(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFake(t)
		s := f.addScaleSet("small")
		s.assigned = 1
		stop := f.run(f.provider(f.config()))
		// With statistics, without, and with a job that is offered.
		time.Sleep(10 * time.Second)
		synctest.Wait()
		f.capacity = 4
		f.send(s, 3, `[{"messageType":"JobAssigned","runnerRequestId":5}]`)
		time.Sleep(10 * time.Second)
		f.send(s, -1, "")
		time.Sleep(10 * time.Second)
		f.send(s, 0, `[{"messageType":"JobAvailable","runnerRequestId":7},{"messageType":"JobAvailable","runnerRequestId":8}]`)
		time.Sleep(60 * time.Second)
		stop()
		f.wantEvents([]string{"demand", "poll", "acquired", "acknowledge", "session"},
			"0s open session",
			"0s demand octo/alpha small 1",
			"0s poll capacity=1",
			"10s demand octo/alpha small 3",
			"10s acknowledge",
			"10s poll capacity=5",
			"20s acknowledge",
			"20s poll capacity=5",
			"30s acquired [7 8]",
			"30s demand octo/alpha small 0",
			"30s acknowledge",
			"30s poll capacity=5",
			"1m20s poll capacity=5",
			"1m30s close session",
		)
	})
}

func TestReconnect(t *testing.T) {
	// refuse answers a request in this way until a time has passed.
	refuse := func(f *fakeGitHub, request string, from, to time.Duration, status int, headers ...string) {
		f.answer = func(got string, _ *http.Request) (*http.Response, error) {
			if since := time.Since(f.began); got == request && since >= from && since < to {
				return response(status, "", headers...), nil
			}
			return nil, nil
		}
	}
	const (
		minute = time.Minute
		demand = " demand octo/alpha small "
	)
	for name, tt := range map[string]struct {
		prepare func(f *fakeGitHub, s *fakeScaleSet)
		length  time.Duration
		events  []string
		want    []string
	}{
		"session of an earlier process": {
			prepare: func(f *fakeGitHub, s *fakeScaleSet) {
				s.session = "other"
				time.AfterFunc(35*time.Second, func() {
					f.mu.Lock()
					defer f.mu.Unlock()
					s.session = ""
				})
			},
			length: minute,
			events: []string{"open", "close", "demand"},
			want: []string{
				"0s open session", "10s open session", "20s open session", "30s open session",
				"40s open session", "40s" + demand + "2", "1m0s close session",
			},
		},
		"session without statistics": {
			prepare: func(f *fakeGitHub, s *fakeScaleSet) {
				s.assigned = -1
				time.AfterFunc(2*time.Second, func() {
					f.mu.Lock()
					defer f.mu.Unlock()
					s.assigned = 2
				})
			},
			length: 10 * time.Second,
			events: []string{"open", "close", "demand", "poll"},
			want: []string{
				"0s open session", "0s close session", "1s open session", "1s close session",
				"3s open session", "3s" + demand + "2", "3s poll capacity=1", "10s close session",
			},
		},
		// A poll that ends well starts the delays over.
		"polls": {
			prepare: func(f *fakeGitHub, _ *fakeScaleSet) {
				f.answer = func(request string, _ *http.Request) (*http.Response, error) {
					since := time.Since(f.began)
					if request == "poll" && (since < 7*time.Second || since == 57*time.Second) {
						return response(http.StatusBadRequest, ""), nil
					}
					return nil, nil
				}
			},
			length: 70 * time.Second,
			events: []string{"open", "poll"},
			want: []string{
				"0s open session", "0s poll capacity=1",
				"1s open session", "1s poll capacity=1",
				"3s open session", "3s poll capacity=1",
				"7s open session", "7s poll capacity=1",
				"57s poll capacity=1",
				"58s open session", "58s poll capacity=1",
			},
		},
		"acknowledgments": {
			prepare: func(f *fakeGitHub, s *fakeScaleSet) {
				f.send(s, 3, "")
				refuse(f, "acknowledge", 0, 2*minute, http.StatusBadRequest)
			},
			length: 4 * minute,
			events: []string{"open", "acknowledge"},
			want: []string{
				"0s open session", "0s acknowledge", "1s open session", "1s acknowledge",
				"3s open session", "3s acknowledge", "7s open session", "7s acknowledge",
				"15s open session", "15s acknowledge", "31s open session", "31s acknowledge",
				"1m3s open session", "1m3s acknowledge",
				// The delay does not grow beyond one minute.
				"2m3s open session", "2m3s acknowledge",
			},
		},
		"short outage": {
			prepare: func(f *fakeGitHub, _ *fakeScaleSet) {
				refuse(f, "poll", 0, 1, http.StatusBadRequest)
				poll := f.answer
				f.answer = func(request string, r *http.Request) (*http.Response, error) {
					if since := time.Since(f.began); request == "open session" && since > 0 && since < 4*minute {
						return response(http.StatusBadRequest, ""), nil
					}
					return poll(request, r)
				}
			},
			length: 10 * minute,
			events: []string{"demand"},
			want:   []string{"0s" + demand + "2", "4m3s" + demand + "2"},
		},
		"long outage": {
			prepare: func(f *fakeGitHub, _ *fakeScaleSet) {
				// The first poll ends well, so this is what counts.
				f.answer = func(request string, _ *http.Request) (*http.Response, error) {
					since := time.Since(f.began)
					if (request == "poll" || request == "open session") && since > 0 && since < 20*minute {
						return response(http.StatusBadRequest, ""), nil
					}
					return nil, nil
				}
			},
			length: 25 * minute,
			events: []string{"demand"},
			want:   []string{"0s" + demand + "2", "5m50s" + demand + "0", "20m53s" + demand + "2"},
		},
		// Each attempt costs requests, and all queues share the limit for them.
		"refused": {
			prepare: func(f *fakeGitHub, _ *fakeScaleSet) {
				refuse(f, "get registration", 0, time.Hour, http.StatusForbidden)
			},
			length: 50 * minute,
			events: []string{"registration"},
			want: []string{
				"0s get registration", "1s get registration", "3s get registration", "7s get registration",
				"15s get registration", "31s get registration", "1m3s get registration", "2m7s get registration",
				"4m15s get registration", "8m31s get registration", "17m3s get registration",
				"32m3s get registration", "47m3s get registration",
			},
		},
		"never reachable": {
			prepare: func(f *fakeGitHub, _ *fakeScaleSet) {
				refuse(f, "get registration", 0, time.Hour, http.StatusNotFound)
			},
			length: 20 * minute,
			events: []string{"demand"},
		},
		// The other session reports the demand, so this worker must not.
		"session of another process": {
			prepare: func(_ *fakeGitHub, s *fakeScaleSet) { s.session = "other" },
			length:  20 * minute,
			events:  []string{"demand"},
		},
		// The demand has to go in the middle of the wait.
		"long rate limit": {
			prepare: func(f *fakeGitHub, _ *fakeScaleSet) {
				refuse(f, "poll", 0, 1, http.StatusTooManyRequests, "Retry-After", "600")
			},
			length: 11 * minute,
			events: []string{"demand", "poll"},
			want: []string{
				"0s" + demand + "2", "0s poll capacity=1", "5m0s" + demand + "0",
				"10m0s" + demand + "2", "10m0s poll capacity=1", "10m50s poll capacity=1",
			},
		},
		"endless rate limit": {
			prepare: func(f *fakeGitHub, _ *fakeScaleSet) {
				refuse(f, "poll", 0, 1, http.StatusTooManyRequests, "Retry-After", "86400")
			},
			length: 60*minute + time.Second,
			events: []string{"poll"},
			want:   []string{"0s poll capacity=1", "1h0m0s poll capacity=1"},
		},
		"rate limit without a time": {
			prepare: func(f *fakeGitHub, _ *fakeScaleSet) {
				refuse(f, "poll", 0, 1, http.StatusForbidden, "X-RateLimit-Remaining", "0")
			},
			length: 61 * time.Second,
			events: []string{"poll"},
			want:   []string{"0s poll capacity=1", "1m0s poll capacity=1"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newFake(t)
				s := f.addScaleSet("small")
				s.assigned = 2
				tt.prepare(f, s)
				stop := f.run(f.provider(f.config()))
				time.Sleep(tt.length)
				synctest.Wait()
				stop()
				f.wantEvents(tt.events, tt.want...)
			})
		})
	}
}

// onejob must not wait for GitHub when it stops, not even for a session that
// cannot be closed.
func TestStopWhileGitHubHangs(t *testing.T) {
	for _, hang := range []string{"get scale set", "open session", "poll", "close session"} {
		t.Run(hang, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newFake(t)
				f.addScaleSet("small")
				f.answer = func(request string, r *http.Request) (*http.Response, error) {
					if request == hang {
						<-r.Context().Done()
						return nil, r.Context().Err()
					}
					return nil, nil
				}
				stop := f.run(f.provider(f.config()))
				synctest.Wait()
				began := time.Now()
				stop()
				if got := time.Since(began); got > closeTimeout {
					t.Errorf("Run returned after %s", got)
				}
			})
		})
	}
}
