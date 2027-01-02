package github

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jimeh/onejob/internal/jobs"
)

// reports returns what Report says about each queue of the runner set "small".
func reports(p *Provider) map[string]jobs.QueueReport {
	queues := map[string]jobs.QueueReport{}
	for _, q := range p.Report().Queues {
		queues[q.Queue.Name] = q
	}
	return queues
}

// wantReachable checks since when nothing answers, as the time after the start. It is
// negative if something does.
func (f *fakeGitHub) wantReachable(p *Provider, when string, since time.Duration) {
	f.t.Helper()
	got := time.Duration(-1)
	if at := p.Report().Unreachable; !at.IsZero() {
		got = at.Sub(f.began)
	}
	if got != since {
		f.t.Errorf("%s: unreachable since %v, want %v", when, got, since)
	}
}

// The workers begin one after another.
func TestReportSlowStart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFake(t)
		var names []string
		for i := range 60 {
			names = append(names, fmt.Sprintf("octo/repo-%d", i))
			f.install(i+1, names[i], 0)
		}
		p := f.provider(f.listing(names...))
		f.wantReachable(p, "before it runs", -1)
		defer f.run(p)()
		connected := 0
		for at := time.Second; connected < 60; at += time.Minute {
			f.after(at)
			before := connected
			connected = 0
			for name, q := range reports(p) {
				switch {
				case q.Connected:
					connected++
				case !q.Failing.IsZero() || q.Failure != "" || !q.Answered.IsZero():
					t.Errorf("%s has not begun yet: %+v", name, q)
				}
			}
			if len(reports(p)) != 60 || connected <= before {
				t.Fatalf("after %v: %d of %d queues are connected, and %d before", at, connected, len(reports(p)), before)
			}
			f.wantReachable(p, "at the start", -1)
		}
	})
}

// The new workers are at the end of the line that the old ones made. Nothing asks GitHub
// before their turn, so its silence until then says nothing.
func TestReportSlowStartAgain(t *testing.T) {
	for name, tt := range map[string]struct {
		at, back time.Duration // of the change, and of the end of a break if there is one
		change   func(p *Provider, cfg *Config)
	}{
		"another App":        {at: time.Second, change: func(_ *Provider, cfg *Config) { cfg.ClientID = "other" }},
		"other repositories": {at: time.Second, change: func(_ *Provider, cfg *Config) { cfg.Repositories = repositories("new", 200) }},
		"only the last in line are left": {at: time.Second, change: func(p *Provider, cfg *Config) {
			queues := reports(p)
			cfg.Repositories = slices.DeleteFunc(cfg.Repositories, func(name string) bool {
				return time.Until(queues[name].NextAttempt) < 2*pollTimeout
			})
		}},
		"retired for a moment":      {at: time.Second, back: 2 * time.Second},
		"retired for a long time":   {at: 20 * time.Minute, back: time.Hour},
		"another App after a while": {at: time.Hour, change: func(_ *Provider, cfg *Config) { cfg.ClientID = "other" }},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newFake(t)
				cfg := f.config()
				cfg.Repositories = repositories("old", 200)
				p := f.provider(cfg)
				defer f.run(p)()
				f.after(tt.at)
				if tt.back > 0 {
					p.Retire()
					f.after(tt.back)
				}
				if tt.change != nil {
					tt.change(p, &cfg)
				}
				p.Update(f.provider(cfg))
				began := time.Since(f.began)
				for at := time.Duration(0); at < 25*time.Minute; at += 10 * time.Second {
					f.wantReachable(p, fmt.Sprintf("%v after the change", at), -1)
					f.after(began + at)
				}
				for _, name := range cfg.Repositories {
					if q := reports(p)[name]; !q.Connected {
						t.Errorf("%s is not connected: %+v", name, q)
					}
				}
			})
		})
	}
}

// repositories returns as many names as the number says.
func repositories(prefix string, n int) []string {
	var names []string
	for i := range n {
		names = append(names, fmt.Sprintf("octo/%s-%d", prefix, i))
	}
	return names
}

// The failure of the refused one says nothing about GitHub, also if it is the only one that
// asks for many minutes because all that work were replaced.
func TestReportRefusedAmongNew(t *testing.T) {
	const refused = "octo/refused"
	both := []string{"octo/works", refused}
	line := repositories("old", 120) // They take more than 5 minutes to begin.
	more := slices.Concat(line, both)
	all := append(repositories("new", 120), refused)
	// Each step replaces the repositories. Within one, the order of the workers is random.
	for name, steps := range map[string][][]string{
		"all others are new":     {both, more, all},
		"the only other is new":  {both, more, {refused, "octo/new"}},
		"it has its turn before": {line[:20], slices.Concat(line[:20], both[1:]), slices.Concat(line, both[1:]), all},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newFake(t)
				f.answer = func(request string, r *http.Request) (*http.Response, error) {
					if strings.Contains(r.URL.Path, refused) {
						return response(http.StatusNotFound, ""), nil
					}
					if request == "open session" {
						sleepUntil(r.Context(), time.Now().Add(2*time.Second))
					}
					return nil, nil
				}
				cfg := f.config()
				cfg.Repositories = steps[0]
				p := f.provider(cfg)
				defer f.run(p)()
				at := time.Duration(0)
				for _, names := range steps[1:] {
					at += 3 * time.Second // The first one has its answer.
					f.after(at)
					cfg.Repositories = names
					p.Update(f.provider(cfg))
				}
				for end := at + 9*time.Minute; at < end; at += time.Second {
					f.after(at)
					f.wantReachable(p, fmt.Sprintf("at %v", at), -1)
				}
			})
		})
	}
}

// An answer from before a change must not hide that no new worker gets one. The time begins
// when the last of them has its turn.
func TestReportOutageAfterChange(t *testing.T) {
	const queues = 60
	for name, tt := range map[string]struct {
		at, back time.Duration // when GitHub fails and the repositories change, and when a break ends
		last     time.Duration // when the last new worker asks
	}{
		"behind the line of the old ones": {at: time.Second, last: (2*queues - startBurst) * startInterval},
		"after a while":                   {at: time.Hour, last: time.Hour + (queues-startBurst)*startInterval},
		"after a break":                   {at: time.Hour, back: 2 * time.Hour, last: 2*time.Hour + (queues-startBurst)*startInterval},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newFake(t)
				works := true
				f.answer = func(request string, _ *http.Request) (*http.Response, error) {
					f.mu.Lock()
					defer f.mu.Unlock()
					if !works && request == "open session" { // The old ones can still close theirs.
						return response(http.StatusServiceUnavailable, ""), nil
					}
					return nil, nil
				}
				cfg := f.config()
				cfg.Repositories = repositories("old", queues)
				p := f.provider(cfg)
				defer f.run(p)()
				f.after(tt.at)
				f.edit(func() { works = false })
				if tt.back > 0 {
					p.Retire()
					f.after(tt.back)
				}
				cfg.Repositories = repositories("new", queues)
				p.Update(f.provider(cfg))
				f.after(tt.last + pollTimeout)
				f.wantReachable(p, "not long enough", -1)
				for _, later := range []time.Duration{time.Second, 2 * time.Minute, 10 * time.Minute} {
					f.after(tt.last + pollTimeout + later)
					f.wantReachable(p, fmt.Sprintf("%v later", later), tt.last)
				}
			})
		})
	}
}

// Those that had their turn may all be refused, so an outage only shows once the last one has
// had its turn too, also if it was added later.
func TestReportOutageWhileOneWaits(t *testing.T) {
	const queues = 60
	for name, added := range map[string]time.Duration{
		"while the others work": time.Second,
		"while none works":      time.Minute,
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newFake(t)
				works := true
				f.answer = func(string, *http.Request) (*http.Response, error) {
					f.mu.Lock()
					defer f.mu.Unlock()
					if !works {
						return response(http.StatusServiceUnavailable, ""), nil
					}
					return nil, nil
				}
				cfg := f.config()
				cfg.Repositories = repositories("old", queues)
				p := f.provider(cfg)
				defer f.run(p)()
				outage := func() { f.edit(func() { works = false }) }
				if added == time.Minute {
					f.after(2 * time.Second)
					outage()
				}
				f.after(added)
				cfg.Repositories = append(cfg.Repositories, "octo/new")
				p.Update(f.provider(cfg))
				f.after(added + time.Second)
				outage()
				const last = (queues + 1 - startBurst) * startInterval
				f.after(last + pollTimeout)
				f.wantReachable(p, "not long enough", -1)
				f.after(last + pollTimeout + time.Second)
				f.wantReachable(p, "long enough", last)
				f.after(last + 10*time.Minute)
				f.wantReachable(p, "much later", last)
			})
		})
	}
}

// A worker can go on through several changes, if the sessions of others take a while to close
// and the last change wants it again.
func TestReportOutageAfterChangeBack(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFake(t)
		opened := 0
		f.answer = func(request string, r *http.Request) (*http.Response, error) {
			switch {
			case request == "close session":
				sleepUntil(r.Context(), time.Now().Add(3*time.Second))
			case time.Since(f.began) >= time.Hour:
				return response(http.StatusServiceUnavailable, ""), nil
			case request == "open session":
				f.edit(func() { opened++ })
			}
			return nil, nil
		}
		cfg := f.config()
		cfg.Repositories = []string{"octo/alpha", "octo/beta"}
		p := f.provider(cfg)
		defer f.run(p)()
		for i, step := range []struct{ app, repository string }{
			{cfg.ClientID, "octo/alpha"}, {"other", "octo/gamma"}, {cfg.ClientID, "octo/alpha"},
		} {
			f.after(time.Minute + time.Duration(i)*time.Second)
			cfg.ClientID, cfg.Repositories = step.app, []string{step.repository}
			p.Update(f.provider(cfg))
		}
		f.after(time.Hour - time.Second)
		f.wantReachable(p, "while GitHub works", -1)
		f.edit(func() {
			if opened != 2 {
				t.Errorf("%d sessions were opened, want only the first 2", opened)
			}
		})
		f.after(time.Hour + 10*time.Minute)
		// A poll can be in progress when the outage begins.
		if at := p.Report().Unreachable.Sub(f.began); at < 59*time.Minute || at > 61*time.Minute {
			t.Errorf("unreachable since %v, want the last answer", at)
		}
	})
}

// Until Run has made the queue of a new repository, it waits for its turn like one that is made.
func TestReportBeforeQueueIsMade(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFake(t)
		f.answer = func(string, *http.Request) (*http.Response, error) {
			return response(http.StatusServiceUnavailable, ""), nil
		}
		cfg := f.config()
		p := f.provider(cfg)
		stop := f.run(p)
		f.after(10 * time.Minute)
		f.wantReachable(p, "before the change", 0)
		stop() // So nothing makes the queue.
		cfg.Repositories = append(cfg.Repositories, "octo/new")
		p.Update(f.provider(cfg))
		f.wantReachable(p, "after the change", -1)
	})
}

// One queue less is no outage, but then only the list of repositories can show that GitHub
// works.
func TestReportDiscoveryAlone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFake(t)
		f.installed = []*fakeRepository{}
		f.answer = func(request string, _ *http.Request) (*http.Response, error) {
			if request == "list repositories" {
				return response(http.StatusServiceUnavailable, ""), nil
			}
			return nil, nil
		}
		cfg := f.discovering()
		p := f.provider(cfg)
		defer f.run(p)()
		f.after(pollTimeout)
		f.wantReachable(p, "not long enough", -1)
		f.after(pollTimeout + time.Second)
		f.wantReachable(p, "long enough", 0)
		// An answer for a queue that is not served anymore is one too.
		p.mu.Lock()
		p.answered = f.began.Add(time.Minute)
		p.mu.Unlock()
		f.wantReachable(p, "after an answer", -1)
		f.after(pollTimeout + time.Minute + time.Second)
		f.wantReachable(p, "long after an answer", time.Minute)
	})
}

// One that is refused is enough if there is no other.
func TestReportOnlyRefused(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFake(t)
		f.answer = func(_ string, r *http.Request) (*http.Response, error) {
			if strings.Contains(r.URL.Path, "octo/refused") {
				return response(http.StatusNotFound, ""), nil
			}
			return nil, nil
		}
		cfg := f.config()
		cfg.Repositories = []string{"octo/refused", "octo/works"}
		p := f.provider(cfg)
		defer f.run(p)()
		f.after(time.Hour)
		f.wantReachable(p, "with both", -1)
		cfg.Repositories = []string{"octo/refused"}
		p.Update(f.provider(cfg))
		f.after(time.Hour + time.Second)
		f.wantReachable(p, "right after the change", -1)
		f.after(2 * time.Hour)
		if at := p.Report().Unreachable.Sub(f.began); at < 58*time.Minute || at > time.Hour {
			t.Errorf("unreachable since %v, want the last answer for the other one", at)
		}
	})
}

// Only the time after the first attempt of every worker counts. Later attempts do not move
// it.
func TestReportOutageWithManyQueues(t *testing.T) {
	const (
		queues = 60
		line   = (queues - startBurst) * startInterval
	)
	for name, tt := range map[string]struct {
		change bool          // whether there is another App after a second
		last   time.Duration // when the last worker has its turn then
	}{
		"from the start":               {false, line},
		"another App during the start": {true, line + queues*startInterval},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newFake(t)
				f.answer = func(string, *http.Request) (*http.Response, error) {
					return response(http.StatusServiceUnavailable, ""), nil
				}
				cfg := f.config()
				cfg.Repositories = nil
				for i := range queues {
					cfg.Repositories = append(cfg.Repositories, fmt.Sprintf("octo/repo-%d", i))
				}
				p := f.provider(cfg)
				stop := f.run(p)
				if tt.change {
					f.after(time.Second)
					cfg.ClientID = "other"
					p.Update(f.provider(cfg))
				}
				f.after(tt.last + pollTimeout)
				f.wantReachable(p, "not long enough", -1)
				for _, at := range []time.Duration{time.Second, time.Minute, 5 * time.Minute} {
					f.after(tt.last + pollTimeout + at)
					f.wantReachable(p, fmt.Sprintf("%v later", at), tt.last)
				}

				// A break ends it, also for workers that wait for another attempt.
				p.Retire()
				f.after(30 * time.Minute)
				p.Update(f.provider(cfg))
				f.wantReachable(p, "back", -1)
				f.after(40 * time.Minute)
				f.wantReachable(p, "a while after that", 30*time.Minute+line)

				// What was so before onejob stops is still so after it.
				stop()
				f.wantReachable(p, "stopped", 30*time.Minute+line)
			})
		})
	}
}

func TestReportFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFake(t)
		f.install(1, "octo/alpha", 0)
		f.install(2, "octo/beta", 0)
		// broken has the repositories for which GitHub does not work.
		broken := map[string]bool{}
		f.answer = func(request string, r *http.Request) (*http.Response, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			for home := range broken {
				if strings.Contains(r.URL.Path, home+"/") && request != "close session" {
					return response(http.StatusServiceUnavailable, ""), nil
				}
			}
			return nil, nil
		}
		p := f.provider(f.listing("octo/alpha", "octo/beta"))
		stop := f.run(p)
		f.after(30 * time.Second)
		if q := reports(p)["octo/alpha"]; !q.Connected || !q.Answered.Equal(f.began) || !q.Failing.IsZero() || !q.NextAttempt.IsZero() {
			t.Errorf("connected: %+v", q)
		}

		// The session is lost with the next poll.
		f.edit(func() { broken["id/1"] = true })
		f.after(10 * time.Minute)
		alpha := reports(p)["octo/alpha"]
		if alpha.Connected || alpha.Answered.IsZero() || alpha.Failing.Before(alpha.Answered) ||
			!strings.Contains(alpha.Failure, "503") || !alpha.NextAttempt.After(time.Now()) {
			t.Errorf("lost: %+v", alpha)
		}
		if beta := reports(p)["octo/beta"]; !beta.Connected {
			t.Errorf("the other one: %+v", beta)
		}
		f.wantReachable(p, "one of two works", -1)

		f.edit(func() { broken["id/2"] = true })
		f.after(20 * time.Minute)
		if got := reports(p)["octo/alpha"]; !got.Failing.Equal(alpha.Failing) {
			t.Errorf("failing since %v, want the first failure at %v", got.Failing, alpha.Failing)
		}
		f.wantReachable(p, "none works", reports(p)["octo/beta"].Answered.Sub(f.began))

		f.edit(func() { clear(broken) })
		f.after(40 * time.Minute)
		if q := reports(p)["octo/alpha"]; !q.Connected || !q.Failing.IsZero() || q.Failure != "" || !q.NextAttempt.IsZero() {
			t.Errorf("recovered: %+v", q)
		}
		f.wantReachable(p, "all work again", -1)

		// A stop is no failure.
		stop()
		if q := reports(p)["octo/alpha"]; q.Connected || !q.Failing.IsZero() || q.Failure != "" {
			t.Errorf("stopped: %+v", q)
		}
	})
}

func TestReportAfterUpdate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFake(t)
		works := true
		f.answer = func(request string, _ *http.Request) (*http.Response, error) {
			if f.mu.Lock(); !works && request != "close session" {
				f.mu.Unlock()
				return response(http.StatusServiceUnavailable, ""), nil
			}
			f.mu.Unlock()
			return nil, nil
		}
		p := f.provider(f.config())
		defer f.run(p)()
		f.after(time.Second)
		f.edit(func() { works = false })
		f.after(10 * time.Minute)
		f.wantReachable(p, "while GitHub does not work", 50*time.Second) // when the poll in progress ended

		// Another App has its own time, and not the failures of the last one.
		cfg := f.config()
		cfg.ClientID = "other"
		p.Update(f.provider(cfg))
		if q := reports(p)["octo/alpha"]; !q.Failing.IsZero() || !q.Answered.IsZero() {
			t.Errorf("right after another App: %+v", q)
		}
		f.wantReachable(p, "right after another App", -1)
		f.after(20 * time.Minute)
		f.wantReachable(p, "long after another App", 10*time.Minute)

		p.Retire()
		if got := p.Report(); len(got.Queues) != 0 || !got.Unreachable.IsZero() || len(got.Problems) != 0 {
			t.Errorf("retired: %+v", got)
		}
		// It had nothing to do meanwhile.
		f.after(40 * time.Minute)
		p.Update(f.provider(f.config()))
		f.wantReachable(p, "back", -1)
	})
}

func TestReportDiscovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFake(t)
		f.installed = []*fakeRepository{}
		works := true
		f.answer = func(request string, _ *http.Request) (*http.Response, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			if !works && request == "list repositories" {
				return response(http.StatusServiceUnavailable, ""), nil
			}
			return nil, nil
		}
		cfg := f.discovering()
		cfg.DiscoverInterval = time.Hour
		p := f.provider(cfg)
		defer f.run(p)()
		f.after(59 * time.Minute)
		f.wantReachable(p, "no repositories", -1)
		if got := p.Report(); len(got.Queues)+len(got.Problems) != 0 {
			t.Errorf("no repositories: %+v", got)
		}

		f.edit(func() { works = false })
		f.after(90 * time.Minute)
		got := p.Report()
		failing := got.Unreachable.Sub(f.began)
		if failing < time.Hour || failing > 70*time.Minute || len(got.Problems) != 1 ||
			!strings.Contains(got.Problems[0].String(), "cannot get the repositories from GitHub") {
			t.Errorf("the list fails: %+v", got)
		}

		// The time for the first queue begins when it is served.
		f.edit(func() { works = true })
		f.install(1, "octo/alpha", 0)
		f.after(3 * time.Hour)
		f.wantReachable(p, "after the first repository", -1)
		if got := p.Report(); len(got.Queues) != 1 || !got.Queues[0].Connected || len(got.Problems) != 0 {
			t.Errorf("after the first repository: %+v", got)
		}

		// The queues still answer, so a list that fails is only a problem.
		f.edit(func() { works = false })
		f.after(5 * time.Hour)
		f.wantReachable(p, "only the list fails", -1)
		if got := p.Report().Problems; len(got) != 1 {
			t.Errorf("problems = %q, want one", got)
		}
		f.update(p, f.listing("octo/alpha"))
		if got := p.Report().Problems; len(got) != 0 {
			t.Errorf("without discover: problems = %q", got)
		}
	})
}

// GitHub names another duration for each queue, which would make the same failure look like
// many. NextAttempt has the time.
func TestReportRateLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFake(t)
		f.install(1, "octo/alpha", 0)
		f.install(2, "octo/beta", 0)
		f.answer = func(request string, r *http.Request) (*http.Response, error) {
			after := "600"
			if strings.Contains(r.URL.Path, "id/2/") {
				after = "601"
			}
			if request == "open session" {
				return response(http.StatusTooManyRequests, "", "Retry-After", after), nil
			}
			return nil, nil
		}
		p := f.provider(f.listing("octo/alpha", "octo/beta"))
		defer f.run(p)()
		f.after(time.Second)
		for name, seconds := range map[string]int{"octo/alpha": 600, "octo/beta": 601} {
			q := reports(p)[name]
			next := f.began.Add(time.Duration(seconds) * time.Second)
			if q.Failure != "github: cannot open a session: rate limit" || !q.NextAttempt.Equal(next) {
				t.Errorf("%s: %+v, want the same failure for both and an attempt at %v", name, q, next)
			}
		}
		for _, text := range []string{"rate limit, try again after 10m0s", "rate limit, try again after 10m1s"} {
			if !strings.Contains(f.log.String(), text) {
				t.Errorf("the log has no %q:\n%s", text, &f.log)
			}
		}
	})
}

func TestReportDemandKnown(t *testing.T) {
	// start returns a provider, and a function that changes whether GitHub opens sessions and
	// answers polls.
	start := func(t *testing.T) (*fakeGitHub, *Provider, func(works bool)) {
		f := newFake(t)
		refuses := false
		f.answer = func(request string, r *http.Request) (*http.Response, error) {
			f.mu.Lock()
			refused := refuses && (request == "open session" || request == "poll")
			f.mu.Unlock()
			if refused {
				return response(http.StatusServiceUnavailable, ""), nil
			}
			if request == "close session" { // A change has to wait for it.
				sleepUntil(r.Context(), time.Now().Add(2*time.Second))
			}
			return nil, nil
		}
		p := f.provider(f.config())
		return f, p, func(works bool) { f.edit(func() { refuses = !works }) }
	}
	want := func(t *testing.T, p *Provider, when string, known bool) {
		t.Helper()
		if q, ok := reports(p)["octo/alpha"]; !ok || q.DemandKnown != known {
			t.Errorf("%s: %+v, want a known demand = %t", when, q, known)
		}
	}

	t.Run("outage", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			f, p, answer := start(t)
			want(t, p, "before it runs", false)
			answer(false)
			defer f.run(p)()
			f.after(10 * time.Minute)
			want(t, p, "before the first session", false)
			answer(true)
			f.after(12 * time.Minute)
			want(t, p, "in a session", true)
			answer(false)
			f.after(15 * time.Minute)
			want(t, p, "after a short outage", true)
			f.after(25 * time.Minute)
			want(t, p, "after the demand was given up", false)
			answer(true)
			f.after(27 * time.Minute)
			want(t, p, "after the outage", true)
		})
	})

	t.Run("served again", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			f, p, answer := start(t)
			defer f.run(p)()
			f.after(time.Minute)
			want(t, p, "at first", true)
			p.Retire()
			f.after(2 * time.Minute)
			answer(false)
			p.Update(f.provider(f.config()))
			want(t, p, "right after it is back", false)
			f.after(3 * time.Minute)
			want(t, p, "before its new session", false)
			answer(true)
			f.after(5 * time.Minute)
			want(t, p, "in its new session", true)
		})
	})

	// The pool keeps the demand until the new worker reports it or gives it up.
	t.Run("another App", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			f, p, answer := start(t)
			defer f.run(p)()
			f.after(time.Minute)
			answer(false)
			cfg := f.config()
			cfg.ClientID = "other"
			p.Update(f.provider(cfg))
			want(t, p, "right after the change", true)
			f.after(time.Minute + time.Second)
			want(t, p, "while the old session is closed", true)
			f.after(5 * time.Minute)
			want(t, p, "before the new session", true)
			f.after(10 * time.Minute)
			want(t, p, "after the demand was given up", false)
			answer(true)
			f.after(12 * time.Minute)
			want(t, p, "in the new session", true)
		})
	})
}

// GitHub refuses a second session with the same status for two reasons, which need something
// else from an operator.
func TestReportConflict(t *testing.T) {
	const hint = "github: cannot open a session: HTTP 409, because GitHub still has a session for this queue: " +
		"that of an earlier process ends after about a minute, and if it takes longer, another onejob " +
		"serves the same queue"

	t.Run("open session", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			f := newFake(t)
			for _, home := range []string{"octo/alpha", "octo/beta"} {
				f.addScaleSetIn(home, "small").session = "other"
			}
			cfg := f.config()
			cfg.Repositories = []string{"octo/alpha", "octo/beta"}
			p := f.provider(cfg)
			defer f.run(p)()
			f.after(25 * time.Second)
			for name, q := range reports(p) {
				if q.Failure != hint || !q.NextAttempt.Equal(f.began.Add(30*time.Second)) {
					t.Errorf("%s: %+v, want the hint and another attempt after 10 seconds", name, q)
				}
			}
			if got := strings.Count(f.log.String(), `error="`+hint+`"`); got != 6 {
				t.Errorf("%d lines with the hint, want 3 for each queue:\n%s", got, &f.log)
			}
			if len(hint) >= 300 {
				t.Errorf("the hint has %d characters, so the status would cut it", len(hint))
			}
		})
	})

	for _, request := range []string{"get scale set", "create scale set", "poll"} {
		t.Run(request, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newFake(t)
				f.answer = func(got string, _ *http.Request) (*http.Response, error) {
					if got == request {
						return response(http.StatusConflict, ""), nil
					}
					return nil, nil
				}
				p := f.provider(f.config())
				defer f.run(p)()
				f.after(time.Second)
				if got := reports(p)["octo/alpha"].Failure; !strings.HasSuffix(got, ": HTTP 409") {
					t.Errorf("failure = %q, want only the status", got)
				}
			})
		})
	}
}

func TestReadCreated(t *testing.T) {
	now := time.Date(2027, 1, 31, 12, 0, 0, 0, time.UTC)
	for name, tt := range map[string]struct {
		note  string
		known bool
		old   bool
	}{
		"new":                    {"2027-01-30T01:02:03.123456789Z\n", true, false},
		"exactly 30 days":        {"2027-01-01T12:00:00Z\n", true, false},
		"more than 30 days":      {"2027-01-01T11:59:59Z\n", true, true},
		"another time zone":      {"2027-01-01T13:59:59+02:00\n", true, true},
		"first possible time":    {"2020-01-01T00:00:00Z\n", true, true},
		"just before that":       {"2019-12-31T23:59:59Z\n", false, false},
		"1970":                   {"1970-01-01T00:00:00Z\n", false, false},
		"1980":                   {"1980-01-01T00:00:01Z\n", false, false},
		"zero":                   {"0001-01-01T00:00:00Z\n", false, false},
		"future":                 {"2027-01-31T12:00:01Z\n", false, false},
		"no note":                {"", false, false},
		"empty line":             {"\n", false, false},
		"no value":               {"<no value>\n", false, false},
		"only a date":            {"2026-01-01\n", false, false},
		"two times":              {"2026-01-01T00:00:00Z\n2026-01-01T00:00:00Z\n", false, false},
		"something after a time": {"2026-01-01T00:00:00Z \x1b[31m\n", false, false},
	} {
		t.Run(name, func(t *testing.T) {
			image := pulledImage{created: readCreated(tt.note, now), observed: now}
			if known := !image.created.IsZero(); known != tt.known || image.old() != tt.old {
				t.Errorf("created = %v, old = %v, want known = %v, old = %v", image.created, image.old(), tt.known, tt.old)
			}
		})
	}
}

// madeBefore returns the note of a machine whose image was made so long ago.
func madeBefore(d time.Duration) string { return time.Now().Add(-d).Format(time.RFC3339Nano) + "\n" }

const month = 31 * 24 * time.Hour

// wantOldImages checks which runner sets have a problem with their image, in order, and how
// many warnings the log has so far.
func (f *fakeGitHub) wantOldImages(p *Provider, when string, warnings int, sets ...string) {
	f.t.Helper()
	var got []string
	for _, problem := range p.Report().Problems {
		set, _, _ := strings.Cut(strings.TrimPrefix(problem.String(), `runner set "`), `"`)
		got = append(got, set)
	}
	if !slices.Equal(got, sets) {
		f.t.Errorf("%s: problems with %q, want %q", when, got, sets)
	}
	if got := strings.Count(f.log.String(), "level=WARN"); got != warnings {
		f.t.Errorf("%s: %d warnings, want %d:\n%s", when, got, warnings, &f.log)
	}
}

func TestOldImage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		time.Sleep(27 * 365 * 24 * time.Hour) // The clock begins in 2000, when there was no such image.
		f := newFake(t)
		cfg := f.config()
		cfg.RunnerSets["large"] = RunnerSet{Image: "other"}
		p := f.provider(cfg)
		for range 20 {
			p.ReadNote("small", madeBefore(month))
		}
		f.wantOldImages(p, "many machines", 1, "small")
		for _, part := range []string{"runner_set=small", "image=" + DefaultImage, "created=", "age=31d"} {
			if !strings.Contains(f.log.String(), part) {
				t.Errorf("the log has no %s:\n%s", part, &f.log)
			}
		}
		p.ReadNote("large", madeBefore(month))
		f.wantOldImages(p, "two runner sets", 2, "large", "small")
		p.ReadNote("unknown", madeBefore(month))
		f.wantOldImages(p, "a runner set that is not there", 2, "large", "small")

		for what, note := range map[string]string{
			"newer": madeBefore(time.Hour), "none": "", "garbage": "secret", "placeholder": "1970-01-01T00:00:00Z\n",
		} {
			p.ReadNote("small", note)
			f.wantOldImages(p, what, 2, "large")
			p.ReadNote("small", madeBefore(month))
			f.wantOldImages(p, "old again after "+what, 2, "large", "small")
		}

		time.Sleep(24*time.Hour - time.Nanosecond)
		p.ReadNote("small", madeBefore(month))
		f.wantOldImages(p, "almost a day later", 2, "large", "small")
		time.Sleep(time.Nanosecond)
		f.wantOldImages(p, "a day later, without a new machine", 2, "large", "small")
		p.ReadNote("small", madeBefore(month))
		p.ReadNote("small", madeBefore(month))
		f.wantOldImages(p, "a day later", 3, "large", "small")
	})
}
