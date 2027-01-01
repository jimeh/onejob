package daemon

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jimeh/onejob/internal/access/ssh"
	"github.com/jimeh/onejob/internal/compute"
	"github.com/jimeh/onejob/internal/compute/vm/krystal"
	"github.com/jimeh/onejob/internal/config"
	"github.com/jimeh/onejob/internal/jobs"
	"github.com/jimeh/onejob/internal/jobs/github"
	"github.com/jimeh/onejob/internal/pool"
)

// fakeCompute has no machines.
type fakeCompute struct {
	compute.Provider
	calls  atomic.Int32
	create func(ctx context.Context) // if it is set
}

func (f *fakeCompute) CreateTimeout() time.Duration { return 0 }

func (f *fakeCompute) List(context.Context) ([]compute.Machine, error) {
	f.calls.Add(1)
	return nil, nil
}

func (f *fakeCompute) Create(ctx context.Context, r compute.CreateRequest) (compute.Machine, error) {
	f.calls.Add(1)
	f.create(ctx)
	return compute.Machine{ID: r.Name, Name: r.Name, State: compute.StatePending, CreatedAt: time.Now()}, nil
}

// fakeJobs calls run and never prepares a runner.
type fakeJobs struct {
	jobs.Provider
	run func(ctx context.Context, p jobs.Pool) error
}

func (f fakeJobs) Run(ctx context.Context, p jobs.Pool) error { return f.run(ctx, p) }
func (f fakeJobs) SetupScript(string) string                  { return "" }

func untilCanceled(ctx context.Context, _ jobs.Pool) error {
	<-ctx.Done()
	return ctx.Err()
}

// oneJob reports a single job.
func oneJob(ctx context.Context, p jobs.Pool) error {
	p.SetDemand(jobs.Queue{RunnerSet: "set", Name: "a"}, 1)
	return untilCanceled(ctx, p)
}

type logs struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *logs) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *logs) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

func keyFile(t *testing.T) string {
	t.Helper()
	file := filepath.Join(t.TempDir(), "key")
	if err := os.WriteFile(file, nil, 0o400); err != nil { // Reading must be enough for the lock.
		t.Fatal(err)
	}
	return file
}

func newTestDaemon(
	t *testing.T, c *fakeCompute, keyFile string, runs map[string]func(context.Context, jobs.Pool) error,
) (*Daemon, *logs) {
	t.Helper()
	var l logs
	cfg := pool.Config{
		Compute: map[string]pool.Compute{"one": {Provider: c, Max: 1}},
		Jobs:    map[string]pool.Jobs{},
		Logger:  slog.New(slog.NewTextHandler(&l, nil)),
	}
	for name, run := range runs {
		cfg.Jobs[name] = pool.Jobs{
			Provider: fakeJobs{run: run},
			RunnerSets: map[string]pool.RunnerSet{
				"set": {Targets: []pool.Target{{Compute: "one", Variant: "small"}}},
			},
		}
	}
	d, err := newDaemon(cfg, keyFile)
	if err != nil {
		t.Fatal(err)
	}
	return d, &l
}

func TestProviderEnds(t *testing.T) {
	for name, result := range map[string]error{"without an error": nil, "with an error": errors.New("made-up")} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var stopped atomic.Bool
				d, l := newTestDaemon(t, &fakeCompute{}, keyFile(t), map[string]func(context.Context, jobs.Pool) error{
					"ends": func(context.Context, jobs.Pool) error {
						time.Sleep(time.Minute)
						return result
					},
					"goes on": func(ctx context.Context, p jobs.Pool) error {
						err := untilCanceled(ctx, p)
						time.Sleep(time.Second)
						stopped.Store(true)
						return err
					},
				})
				start := time.Now()
				if err := d.Run(t.Context()); !errors.Is(err, errEnded) {
					t.Errorf("error = %v, want %v", err, errEnded)
				}
				if got := time.Since(start); got != time.Minute+time.Second || !stopped.Load() {
					t.Errorf("ended after %s, the other provider has stopped: %v", got, stopped.Load())
				}
				if got := strings.Count(l.String(), "level=ERROR"); got != 1 || !strings.Contains(l.String(), "jobs=ends") {
					t.Errorf("%d errors, want one that names the provider:\n%s", got, l)
				}
			})
		})
	}
}

// Ending in the middle of a call could leave a machine that nobody knows.
func TestStopWaitsForCalls(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		var ended atomic.Bool
		c := &fakeCompute{create: func(ctx context.Context) {
			select {
			case <-release:
				ended.Store(true)
			case <-ctx.Done():
				t.Error("the creation was canceled")
			}
		}}
		d, l := newTestDaemon(t, c, keyFile(t), map[string]func(context.Context, jobs.Pool) error{"ci": oneJob})
		ctx, cancel := context.WithCancel(t.Context())
		result := make(chan error, 1)
		go func() { result <- d.Run(ctx) }()
		synctest.Wait()
		if got := c.calls.Load(); got != 2 {
			t.Fatalf("%d calls, want List and Create", got)
		}

		cancel()
		time.Sleep(30 * time.Second)
		synctest.Wait()
		select {
		case err := <-result:
			t.Fatalf("Run ended before the creation, error = %v", err)
		default:
		}
		if !strings.Contains(l.String(), "stopping") {
			t.Errorf("the log does not say that onejob stops:\n%s", l)
		}
		close(release)
		if err := <-result; err != nil || !ended.Load() {
			t.Errorf("error = %v, the creation has ended: %v", err, ended.Load())
		}
	})
}

func TestLock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		runs := map[string]func(context.Context, jobs.Pool) error{"ci": untilCanceled}
		key := keyFile(t)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		first, _ := newTestDaemon(t, &fakeCompute{}, key, runs)
		result := make(chan error, 1)
		go func() { result <- first.Run(ctx) }()
		synctest.Wait()

		c := &fakeCompute{}
		second, _ := newTestDaemon(t, c, key, runs)
		short, cancelShort := context.WithTimeout(t.Context(), time.Minute)
		defer cancelShort()
		if err := second.Run(short); err == nil || !strings.Contains(err.Error(), "another onejob process") {
			t.Errorf("error = %v, want one about another process", err)
		}
		if got := c.calls.Load(); got != 0 {
			t.Errorf("the second one made %d calls, want none", got)
		}

		cancel()
		if err := <-result; err != nil {
			t.Error(err)
		}
		third, _ := newTestDaemon(t, &fakeCompute{}, key, runs)
		if err := third.Run(ctx); err != nil {
			t.Errorf("after the first one has ended: %v", err)
		}
	})
}

// The lock is only a guard, so a file system without locks must not stop onejob.
func TestCannotLock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d, l := newTestDaemon(t, &fakeCompute{}, filepath.Join(t.TempDir(), "gone"), nil)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if err := d.Run(ctx); err != nil || !strings.Contains(l.String(), "level=WARN") {
			t.Errorf("error = %v, want only a warning:\n%s", err, l)
		}
	})
}

// Each problem names the part of the config that it is about.
func TestNewShowsAllProblems(t *testing.T) {
	_, err := New(config.Config{
		SSH:     ssh.Config{Key: "canary", AllowedSources: []netip.Prefix{netip.MustParsePrefix("192.0.2.1/32")}},
		Krystal: map[string]krystal.Config{"london": {}, "paris": {}},
		GitHub:  map[string]github.Config{"personal": {}},
	}, slog.New(slog.DiscardHandler))
	if err == nil {
		t.Fatal("no error")
	}
	lines := strings.Split(err.Error(), "\n")
	want := []string{"ssh: the key", `compute config "london"`, `compute config "paris"`, `jobs provider "personal"`}
	if len(lines) != len(want) || strings.Contains(err.Error(), "canary") {
		t.Fatalf("error = %v, want one line for each of %q", err, want)
	}
	for i, line := range lines {
		if !strings.HasPrefix(line, want[i]) {
			t.Errorf("line %d = %s, want %s", i, line, want[i])
		}
	}
}
