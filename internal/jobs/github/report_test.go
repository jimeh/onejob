package github

import (
	"fmt"
	"net/http"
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
			!strings.Contains(got.Problems[0], "cannot get the repositories from GitHub") {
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
