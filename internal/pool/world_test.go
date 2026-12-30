package pool

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jimeh/onejob/internal/access"
	"github.com/jimeh/onejob/internal/compute"
	"github.com/jimeh/onejob/internal/jobs"
)

const (
	bootTime = 30 * time.Second
	secret   = "secret-script"
	setup    = "setup script"
)

var errFake = errors.New("fake failure")

// vm is a machine in the fake world.
type vm struct {
	compute.Machine
	readyAt time.Time
	queue   string // the marker on the machine
	runner  bool   // the runner can still take a job
	job     bool
	removed bool // RemoveRunner told the pool that the runner is gone
	hidden  bool // List does not return the machine
	forged  bool // the job wrote another queue into the marker
	old     bool // the running pool did not create the machine
}

// world is a compute service, a CI system and the machines themselves. It fails
// the test when the pool breaks a rule.
type world struct {
	t   *testing.T
	cfg Config

	mu     sync.Mutex
	vms    []*vm
	coming int // machines whose Create has not returned
	nextID int
	calls  []call
	// before and after run around the effect of a call. They can delay it or make
	// it fail.
	before, after map[string]hook
}

type call struct {
	op, name, queue string
	at              time.Time
}

type hook func(ctx context.Context, c call) error

// testPool is a running pool.
type testPool struct {
	*Pool
	stop func()        // cancels the context and waits for Run
	logs *bytes.Buffer // read it only while the pool waits
}

func newWorld(t *testing.T, cfg Config) *world {
	return &world{t: t, cfg: cfg, before: map[string]hook{}, after: map[string]hook{}}
}

// start runs a pool with the configuration of the world. Demands are reported
// before it runs, as name and number.
func (w *world) start(demands ...any) testPool {
	w.t.Helper()
	var logs bytes.Buffer
	cfg := w.cfg
	cfg.Logger = slog.New(slog.NewTextHandler(&logs, nil))
	p, err := New(cfg, w, w, w)
	if err != nil {
		w.t.Fatal(err)
	}
	w.cfg = p.cfg // with the defaults
	for i := 0; i < len(demands); i += 2 {
		p.SetDemand(demands[i].(string), demands[i+1].(int)) //nolint:errcheck // a wrong type should panic
	}

	w.mu.Lock()
	for _, v := range w.vms {
		v.old = true
	}
	w.mu.Unlock()

	ctx, cancel := context.WithCancel(w.t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		p.Run(ctx)
	}()
	stop := func() {
		cancel()
		<-done
	}
	w.t.Cleanup(func() {
		stop()
		if strings.Contains(logs.String(), secret) {
			w.t.Error("the script of a runner was logged")
		}
	})
	return testPool{p, stop, &logs}
}

// add puts a machine into the world that existed before the pool started.
func (w *world) add(name string, change func(*vm)) {
	v := &vm{old: true, Machine: compute.Machine{
		ID:        "id-" + name,
		Name:      name,
		State:     compute.StateRunning,
		CreatedAt: time.Now().Add(-time.Hour),
		Address:   netip.MustParseAddr("192.0.2.1"),
	}}
	if change != nil {
		change(v)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.vms = append(w.vms, v)
}

func withRunner(queue string, job bool) func(*vm) {
	return func(v *vm) { v.queue, v.runner, v.job = queue, true, job }
}

// begin records a call and runs the hook that comes before its effect.
func (w *world) begin(ctx context.Context, op, name, queue string) (call, error) {
	c := call{op: op, name: name, queue: queue, at: time.Now()}
	w.mu.Lock()
	w.calls = append(w.calls, c)
	h := w.before[op]
	w.mu.Unlock()
	if h == nil {
		return c, nil
	}
	return c, h(ctx, c)
}

func (w *world) end(ctx context.Context, c call) error {
	w.mu.Lock()
	h := w.after[c.op]
	w.mu.Unlock()
	if h == nil {
		return nil
	}
	return h(ctx, c)
}

func (w *world) find(match func(*vm) bool) *vm {
	if i := slices.IndexFunc(w.vms, match); i >= 0 {
		return w.vms[i]
	}
	return nil
}

func (w *world) named(name string) *vm {
	return w.find(func(v *vm) bool { return v.Name == name })
}

func (w *world) Create(ctx context.Context, req compute.CreateRequest) (compute.Machine, error) {
	w.mu.Lock()
	w.coming++
	if n := len(w.vms) + w.coming; n > w.cfg.Max {
		w.t.Errorf("%d machines, but the maximum is %d", n, w.cfg.Max)
	}
	if want := userData(req.Name, setup); req.UserData != want {
		w.t.Errorf("user data = %q, want %q", req.UserData, want)
	}
	w.mu.Unlock()

	c, err := w.begin(ctx, "Create", req.Name, "")
	w.mu.Lock()
	w.coming--
	if err != nil {
		w.mu.Unlock()
		return compute.Machine{}, err
	}
	w.nextID++
	v := &vm{
		Machine: compute.Machine{
			ID:        fmt.Sprint(w.nextID),
			Name:      req.Name,
			State:     compute.StatePending,
			CreatedAt: time.Now(),
		},
		readyAt: time.Now().Add(bootTime),
	}
	w.vms = append(w.vms, v)
	got := v.Machine
	w.mu.Unlock()
	return got, w.end(ctx, c)
}

func (w *world) List(ctx context.Context) ([]compute.Machine, error) {
	c, err := w.begin(ctx, "List", "", "")
	if err != nil {
		return nil, err
	}
	w.mu.Lock()
	var list []compute.Machine
	for _, v := range w.vms {
		if v.State == compute.StatePending && !time.Now().Before(v.readyAt) {
			v.State = compute.StateRunning
			v.Address = netip.MustParseAddr("192.0.2.1")
		}
		if !v.hidden {
			list = append(list, v.Machine)
		}
	}
	w.mu.Unlock()
	return list, w.end(ctx, c)
}

func (w *world) Delete(ctx context.Context, id string) error {
	w.mu.Lock()
	v := w.find(func(v *vm) bool { return v.ID == id })
	if v == nil {
		w.calls = append(w.calls, call{op: "Delete", at: time.Now()})
		w.mu.Unlock()
		return nil // An earlier Delete worked, but the pool was told that it failed.
	}
	mayWork := v.queue != "" && !v.removed && v.State != compute.StateStopped
	if mayWork && time.Since(v.CreatedAt) < w.cfg.MaxLifetime {
		w.t.Errorf("Delete of machine %s, whose runner may have a job", v.Name)
	}
	w.mu.Unlock()

	c, err := w.begin(ctx, "Delete", v.Name, v.queue)
	if err != nil {
		return err
	}
	w.mu.Lock()
	w.vms = slices.DeleteFunc(w.vms, func(other *vm) bool { return other == v })
	w.mu.Unlock()
	return w.end(ctx, c)
}

func userData(name, setup string) string { return name + " with " + setup }

func (w *world) SetupScript() string { return setup }

func (w *world) UserData(name, setup string) (string, error) {
	c, err := w.begin(w.t.Context(), "UserData", name, "")
	if err != nil {
		return "", err
	}
	return userData(name, setup), w.end(w.t.Context(), c)
}

// Run is not called by the pool. The tests report the demand themselves.
func (w *world) Run(context.Context, jobs.Pool) error { return nil }

// wantNew fails the test if the running pool did not create the machine.
func (w *world) wantNew(op, name string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if v := w.named(name); v != nil && v.old {
		w.t.Errorf("%s for machine %s, which the running pool did not create", op, name)
	}
}

func (w *world) NewRunner(ctx context.Context, queue, name string) (jobs.Runner, error) {
	w.wantNew("NewRunner", name)
	c, err := w.begin(ctx, "NewRunner", name, queue)
	if err != nil {
		return jobs.Runner{}, err
	}
	return jobs.Runner{Script: secret + queue + name}, w.end(ctx, c)
}

func (w *world) RemoveRunner(ctx context.Context, queue, name string) (bool, error) {
	c, err := w.begin(ctx, "RemoveRunner", name, queue)
	if err != nil {
		return false, err
	}
	w.mu.Lock()
	v := w.named(name)
	if v != nil && v.queue != "" && v.queue != queue {
		w.t.Errorf("RemoveRunner(%q, %q), but its queue is %q", queue, name, v.queue)
	}
	// The queue of a forged marker has no runner of that name.
	known := v != nil && !v.forged
	hasJob := known && v.job
	if known && !hasJob {
		v.runner = false
	}
	w.mu.Unlock()

	if err := w.end(ctx, c); err != nil {
		return false, err
	}
	if v != nil && !hasJob {
		w.mu.Lock()
		v.removed = true
		w.mu.Unlock()
	}
	return !hasJob, nil
}

func (w *world) Check(ctx context.Context, m compute.Machine) (access.Status, error) {
	c, err := w.begin(ctx, "Check", m.Name, "")
	if err != nil {
		return access.Status{}, err
	}
	w.mu.Lock()
	var status access.Status
	if v := w.named(m.Name); v != nil && !time.Now().Before(v.readyAt) {
		status = access.Status{Ready: true, Queue: v.queue}
	}
	w.mu.Unlock()
	return status, w.end(ctx, c)
}

func (w *world) Start(ctx context.Context, m compute.Machine, queue string, r jobs.Runner) error {
	w.wantNew("Start", m.Name)
	c, err := w.begin(ctx, "Start", m.Name, queue)
	if err != nil {
		return err
	}
	w.mu.Lock()
	if want := secret + queue + m.Name; r.Script != want {
		w.t.Errorf("Start got the script of another runner on machine %s", m.Name)
	}
	v := w.named(m.Name)
	if v == nil || v.State != compute.StateRunning {
		w.mu.Unlock()
		return errFake
	}
	if v.queue != "" {
		w.t.Errorf("second Start on machine %s", v.Name)
	}
	v.queue, v.runner = queue, true
	busy := 0
	for _, v := range w.vms {
		if (v.runner || v.job) && v.State != compute.StateStopped {
			busy++
		}
	}
	if busy > w.cfg.Max {
		w.t.Errorf("%d machines have a runner, but the maximum is %d", busy, w.cfg.Max)
	}
	w.mu.Unlock()
	return w.end(ctx, c)
}

// setBefore and setAfter replace a hook. Without one, the call succeeds.
func (w *world) setBefore(op string, h hook) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.before[op] = h
}

func (w *world) setAfter(op string, h hook) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.after[op] = h
}

func (w *world) setHidden(name string, hidden bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.named(name).hidden = hidden
}

func fail(context.Context, call) error { return errFake }

// hold returns a hook that waits until release is called.
func hold() (h hook, release func()) {
	gate := make(chan struct{})
	return func(ctx context.Context, _ call) error {
		select {
		case <-gate:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}, sync.OnceFunc(func() { close(gate) })
}

// takeJob gives a job to a runner of the queue.
func (w *world) takeJob(queue string) *vm {
	w.t.Helper()
	w.mu.Lock()
	defer w.mu.Unlock()
	v := w.find(func(v *vm) bool { return v.queue == queue && v.runner && !v.job })
	if v == nil {
		w.t.Fatalf("queue %q has no runner that waits for a job", queue)
	}
	v.job = true
	return v
}

// finish ends the job of a machine, which then powers off.
func (w *world) finish(v *vm) {
	w.mu.Lock()
	defer w.mu.Unlock()
	v.job, v.runner = false, false
	v.State = compute.StateStopped
}

// count returns how often an operation was called.
func (w *world) count(op string) int {
	return len(w.queuesOf(op))
}

// lastCall returns the last call of an operation.
func (w *world) lastCall(op string) call {
	w.mu.Lock()
	defer w.mu.Unlock()
	var last call
	for _, c := range w.calls {
		if c.op == op {
			last = c
		}
	}
	return last
}

// namesOf returns the machine of every call of an operation, in order.
func (w *world) namesOf(op string) []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	names := []string{}
	for _, c := range w.calls {
		if c.op == op {
			names = append(names, c.name)
		}
	}
	return names
}

// queuesOf returns the queue of every call of an operation, in order.
func (w *world) queuesOf(op string) []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	queues := []string{}
	for _, c := range w.calls {
		if c.op == op {
			queues = append(queues, c.queue)
		}
	}
	return queues
}

// want checks which machines exist. Each is described by its queue, or by "-" if
// it was never given to one.
func (w *world) want(when string, queues ...string) {
	w.t.Helper()
	w.mu.Lock()
	defer w.mu.Unlock()
	got := []string{}
	for _, v := range w.vms {
		got = append(got, cmp.Or(v.queue, "-"))
	}
	slices.Sort(got)
	slices.Sort(queues)
	if !slices.Equal(got, queues) {
		w.t.Errorf("%s: machines = %q, want %q", when, got, queues)
	}
}

func (w *world) wantCalls(when, op string, want int) {
	w.t.Helper()
	if got := w.count(op); got != want {
		w.t.Errorf("%s: %d calls of %s, want %d", when, got, op, want)
	}
}

// pass lets time go by, until everything that happens by then is done.
func pass(d time.Duration) {
	time.Sleep(d)
	synctest.Wait()
}
