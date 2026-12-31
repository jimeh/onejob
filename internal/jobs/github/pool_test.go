package github

import (
	"context"
	"log/slog"
	"slices"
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
	github *fakeGitHub // has the events

	mu       sync.Mutex
	machines []compute.Machine
	queues   map[string]string // by the ID of the machine
}

func (f *fakeMachines) CreateTimeout() time.Duration { return 0 }

func (f *fakeMachines) Create(_ context.Context, r compute.CreateRequest) (compute.Machine, error) {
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
				machines, err := pool.New(pool.Config{
					Compute: map[string]pool.Compute{
						"one": {Provider: &fakeMachines{github: f, queues: map[string]string{}}, Max: 5},
					},
					Jobs: map[string]pool.Jobs{"github": {
						Provider: provider,
						RunnerSets: map[string]pool.RunnerSet{
							"small": {Targets: []pool.Target{{Compute: "one", Variant: "small"}}},
						},
					}},
					Logger: slog.New(slog.NewTextHandler(&f.log, nil)),
				})
				if err != nil {
					t.Fatal(err)
				}
				ctx, cancel := context.WithCancel(t.Context())
				var running sync.WaitGroup
				running.Go(func() { machines.Run(ctx) })
				running.Go(func() { _ = provider.Run(ctx, machines.For("github")) })
				defer running.Wait()
				defer cancel()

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
