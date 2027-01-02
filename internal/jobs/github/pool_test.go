package github

import (
	"context"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jimeh/onejob/internal/compute"
	"github.com/jimeh/onejob/internal/jobs"
	"github.com/jimeh/onejob/internal/pool"
)

// fakeMachines are ready as soon as they are created.
type fakeMachines struct {
	github *fakeGitHub   // has the events
	slow   time.Duration // how long it takes to create a machine

	mu       sync.Mutex
	machines []compute.Machine
	queues   map[string]string // by the ID of the machine
}

func (f *fakeMachines) CreateTimeout() time.Duration { return 0 }

func (f *fakeMachines) Create(_ context.Context, r compute.CreateRequest) (compute.Machine, error) {
	time.Sleep(f.slow)
	f.mu.Lock()
	defer f.mu.Unlock()
	m := compute.Machine{ID: r.Name, Name: r.Name, State: compute.StateRunning, CreatedAt: time.Now()}
	f.machines = append(f.machines, m)
	return m, nil
}

func (f *fakeMachines) List(context.Context) ([]compute.Machine, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.machines), nil
}

func (f *fakeMachines) Delete(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.machines = slices.DeleteFunc(f.machines, func(m compute.Machine) bool { return m.ID == id })
	f.github.record("delete machine of " + f.queues[id])
	return nil
}

func (f *fakeMachines) Check(_ context.Context, m compute.Machine) (compute.Status, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return compute.Status{Ready: true, Queue: f.queues[m.ID]}, nil
}

func (f *fakeMachines) Start(_ context.Context, m compute.Machine, queue string, _ jobs.Runner) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.queues[m.ID] = queue
	f.github.record("start machine of " + queue)
	return nil
}

// runPool runs a real pool with the provider until stop is called.
func (f *fakeGitHub) runPool(provider *Provider, machines *fakeMachines) (stop func()) {
	_, stop = f.runPoolWith(provider, f.poolConfig(provider, machines))
	return stop
}

func (f *fakeGitHub) poolConfig(provider *Provider, machines *fakeMachines) pool.Config {
	return pool.Config{
		Compute: map[string]pool.Compute{"one": {Provider: machines, Max: 5}},
		Jobs: map[string]pool.Jobs{"github": {
			Provider: provider,
			RunnerSets: map[string]pool.RunnerSet{
				"small": {Targets: []pool.Target{{Compute: "one", Variant: "small"}}},
			},
		}},
		Logger: slog.New(slog.NewTextHandler(&f.log, nil)),
	}
}

func (f *fakeGitHub) runPoolWith(provider *Provider, cfg pool.Config) (p *pool.Pool, stop func()) {
	f.t.Helper()
	p, err := pool.New(cfg)
	if err != nil {
		f.t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(f.t.Context())
	var running sync.WaitGroup
	running.Go(func() { p.Run(ctx) })
	running.Go(func() { _ = provider.Run(ctx, p.For("github")) })
	return p, func() {
		cancel()
		running.Wait()
	}
}

// The pool only knows the name of a queue. If two repositories had the same one,
// it would count the machine of the old one for the job of the new one.
func TestPoolWhenNameIsReused(t *testing.T) {
	const minute = time.Minute
	rename := func(_ *fakeGitHub, alpha *fakeRepository) { alpha.name = "octo/old" }
	remove := func(f *fakeGitHub, _ *fakeRepository) { f.installed = nil }
	for name, tt := range map[string]struct {
		change func(f *fakeGitHub, alpha *fakeRepository)
		busy   bool
		// deleted is when the machine of the old one goes, or 0 if it stays.
		deleted time.Duration
	}{
		// It goes one minute after the demand of its queue fell. A repository that is
		// not in the list counts as gone after the second one.
		"renamed, waiting": {change: rename, deleted: 2 * minute},
		"renamed, busy":    {change: rename, busy: true},
		"removed, waiting": {change: remove, deleted: 3 * minute},
		"removed, busy":    {change: remove, busy: true},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newFake(t)
				alpha := f.install(1, "octo/alpha", 1)
				provider := f.provider(f.discovering())
				defer f.runPool(provider, &fakeMachines{github: f, queues: map[string]string{}})()

				f.after(30 * time.Second)
				f.edit(func() {
					f.runners[0].busy = tt.busy
					if !tt.busy {
						f.scaleSets[0].assigned = 0 // Its job was canceled.
					}
					tt.change(f, alpha)
				})
				f.install(2, "octo/alpha", 1)
				f.after(10 * minute)
				want := []string{"0s start machine of octo/alpha#1", "1m0s start machine of octo/alpha#2"}
				if tt.deleted > 0 {
					want = append(want, tt.deleted.String()+" delete machine of octo/alpha#1")
				}
				f.wantEvents([]string{"machine of octo/alpha"}, want...)
			})
		})
	}
}

// After a restart, the pool knows nothing about the runner on a machine until GitHub
// answers. This cannot be a server error: the library then sleeps with a lock, and a
// call that waits for a lock does not count as blocked.
func TestPoolWhenLookupFailsAfterRestart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFake(t)
		set := f.addScaleSetIn(organizationHome, "small")
		set.assigned = 1
		machines := &fakeMachines{github: f, queues: map[string]string{}}
		stop := f.runPool(f.provider(f.organizing("")), machines)
		f.after(30 * time.Second)
		f.edit(func() { f.runners[0].busy = true })
		stop()

		f.setInstallation(0)
		defer f.runPool(f.provider(f.organizing("")), machines)()
		f.after(20 * time.Minute)
		if got := strings.Count(f.log.String(), "cannot look up the runner: HTTP 404"); got == 0 {
			t.Errorf("the pool never asked about the runner:\n%s", &f.log)
		}
		f.setInstallation(12)
		f.after(40 * time.Minute)
		f.wantEvents([]string{"machine of"}, "0s start machine of octo")

		f.edit(func() { f.runners = nil }) // Its job is done.
		f.send(set, 0, "")
		f.after(45 * time.Minute)
		f.wantEvents([]string{"delete machine"}, "41m0s delete machine of octo")
	})
}

// The pool asks about each machine every 10 seconds, and the log has one warning for each
// machine and cause.
func TestPoolWarnsOnceForEachCause(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFake(t)
		f.addScaleSetIn(organizationHome, "small").assigned = 2
		machines := &fakeMachines{github: f, queues: map[string]string{}}
		stop := f.runPool(f.provider(f.organizing("")), machines)
		f.after(30 * time.Second)
		f.edit(func() {
			for i := range f.runners {
				f.runners[i].busy = true
			}
		})
		stop()
		if len(machines.machines) != 2 {
			t.Fatalf("machines = %+v, want two", machines.machines)
		}

		f.setInstallation(0)
		provider := f.provider(f.organizing(""))
		p, stop := f.runPoolWith(provider, f.poolConfig(provider, machines))
		defer stop()
		attempts := 0
		want := func(when string, n int, cause string) {
			t.Helper()
			synctest.Wait()
			for _, m := range p.Status().Machines {
				if !strings.Contains(m.Failure, cause) {
					t.Errorf("%s: the status says %q, want %q", when, m.Failure, cause)
				}
				got := 0
				for line := range strings.Lines(f.log.String()) {
					if strings.Contains(line, "cannot remove runner") && strings.Contains(line, "machine="+m.Name) {
						got++
					}
				}
				if got != n {
					t.Errorf("%s: %d warnings for %s, want %d", when, got, m.Name, n)
				}
			}
		}
		f.after(time.Hour)
		want("while GitHub refuses", 1, "cannot look up the runner: HTTP 404")

		f.edit(func() {
			f.installations["octo"] = 12
			f.answer = func(request string, _ *http.Request) (*http.Response, error) {
				if request != "get runner" {
					return nil, nil
				}
				f.mu.Lock()
				defer f.mu.Unlock()
				attempts++
				return response(http.StatusForbidden, "", "Retry-After", strconv.Itoa(60+attempts)), nil
			}
		})
		f.after(2 * time.Hour)
		want("while GitHub limits the rate", 2, "cannot look up the runner: rate limit")
		if attempts < 20 {
			t.Errorf("%d attempts while GitHub limits the rate, want about one each minute", attempts)
		}
	})
}
