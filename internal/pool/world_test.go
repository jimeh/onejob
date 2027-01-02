package pool

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/base32"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jimeh/onejob/internal/compute"
	"github.com/jimeh/onejob/internal/jobs"
)

const (
	bootTime = 30 * time.Second
	secret   = "secret-script"
)

var errFake = errors.New("fake failure")

// single returns a configuration with one compute config and one runner set.
func single(minIdle, limit int) Config {
	return Config{
		Compute: map[string]Compute{"one": {Max: limit}},
		Jobs:    ci(map[string]RunnerSet{"set": {Min: minIdle, Targets: on("one")}}),
	}
}

// ci returns the configuration of the jobs provider that most tests use.
func ci(sets map[string]RunnerSet) map[string]Jobs {
	return map[string]Jobs{"ci": {RunnerSets: sets}}
}

// on returns targets, each written as the name of a compute config and a variant.
// Without a variant, it is "small".
func on(names ...string) []Target {
	var targets []Target
	for _, name := range names {
		service, variant, _ := strings.Cut(name, "/")
		targets = append(targets, Target{service, cmp.Or(variant, "small")})
	}
	return targets
}

// The tests write a queue as "provider/set:name", such as "ci/set:a". The first
// two parts can be left out if they are "ci" and "set".
func parse(label string) (provider string, id jobs.Queue) {
	provider, rest, ok := strings.Cut(label, "/")
	if !ok {
		provider, rest = "ci", label
	}
	set, name, ok := strings.Cut(rest, ":")
	if !ok {
		set, name = "set", rest
	}
	return provider, jobs.Queue{RunnerSet: set, Name: name}
}

// format returns the shortest form that parse accepts.
func format(provider string, id jobs.Queue) string {
	label := id.Name
	if id.RunnerSet != "set" {
		label = id.RunnerSet + ":" + label
	}
	if provider != "ci" {
		label = provider + "/" + label
	}
	return label
}

// vm is a machine in the fake world.
type vm struct {
	compute.Machine
	label   string // what the test calls it
	service string // the compute config
	variant string
	// description is what the config said about the variant.
	description string
	set         string // what its setup script is for, such as "ci/set"
	setup       string // the version of that script
	readyAt     time.Time
	queue       string // the queue of its runner, as the tests write it
	record      string // the name of the queue that is recorded on the machine
	runner      bool   // the runner can still take a job
	job         bool
	jobEnds     time.Time // set by work
	removed     bool      // RemoveRunner told the pool that the runner is gone
	hidden      bool      // List does not return the machine
	old         bool      // the running pool did not create the machine
}

// world is some compute services, some CI systems and the machines themselves. It
// fails the test when the pool breaks a rule.
type world struct {
	t *testing.T
	// cfg is the config that the pool has. The lock guards it once the pool runs.
	cfg Config
	// createTimeout is what the compute providers ask for.
	createTimeout time.Duration
	// boot is how long a new machine needs until it is ready, and takes is how long
	// calls need before they have an effect.
	boot  time.Duration
	takes map[string]time.Duration

	mu     sync.Mutex
	vms    []*vm
	coming []*vm // machines whose Create has not returned
	nextID map[string]int
	calls  []call
	// reason is why no machine is ready, if it is set.
	reason string
	// setups has the version of the setup script of a runner set, such as of "ci/set".
	// The runner that a provider prepares has the same one.
	setups map[string]string
	// note is what the setup script of every machine leaves, and notes has what the jobs
	// providers got, each after its runner set. They are no NoteReader if unread is set.
	note   string
	notes  []string
	unread bool
	// commit runs while the pool takes over a config, if it is set.
	commit func()
	// versions has the version of the provider of each compute config.
	versions map[string]int
	// before and after run around the effect of a call. They can delay it or make
	// it fail.
	before, after map[string]hook
}

type call struct {
	op, name string
	queue    string // as the tests write it
	service  string // of the machine or the List
	set      string // of the machine
	variant  string
	version  int // of the provider, for Create and List
	at       time.Time
}

type hook func(ctx context.Context, c call) error

// testPool is a running pool.
type testPool struct {
	*Pool
	stop func() // cancels the context and waits for Run
	logs *logs
}

// logs is what a pool logged. A test can read it at any time.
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

func newWorld(t *testing.T, cfg Config) *world {
	return &world{
		t: t, cfg: cfg, boot: bootTime, nextID: map[string]int{},
		before: map[string]hook{}, after: map[string]hook{},
		setups: map[string]string{}, versions: map[string]int{},
	}
}

// reconfigure changes a copy of the config of the world and gives it to the pool.
func (w *world) reconfigure(p testPool, change func(cfg *Config)) error {
	synctest.Wait() // Calls that have just begun must meet the config that they are for.
	w.mu.Lock()
	cfg := w.cfg
	w.mu.Unlock()
	cfg.Compute, cfg.Jobs = maps.Clone(cfg.Compute), maps.Clone(cfg.Jobs)
	for name, j := range cfg.Jobs {
		cfg.Jobs[name] = Jobs{RunnerSets: maps.Clone(j.RunnerSets)}
	}
	change(&cfg)
	cfg = w.providers(cfg)
	return p.Reconfigure(cfg, func() {
		w.mu.Lock()
		defer w.mu.Unlock()
		w.cfg = cfg
		if w.commit != nil {
			w.commit()
		}
	})
}

// mustReconfigure is reconfigure with a config that the pool must accept.
func (w *world) mustReconfigure(p testPool, change func(cfg *Config)) {
	w.t.Helper()
	if err := w.reconfigure(p, change); err != nil {
		w.t.Fatal(err)
	}
}

// setup changes the setup script of a runner set. The pool reads it with the next config.
func (w *world) setup(set, version string) {
	synctest.Wait() // See reconfigure.
	w.mu.Lock()
	defer w.mu.Unlock()
	w.setups[set] = version
}

// has reports whether the config has the target of a machine, as it was when the machine
// was created. The lock must be held.
func (w *world) has(v *vm) bool {
	provider, set, _ := strings.Cut(v.set, "/")
	return slices.Contains(w.cfg.Jobs[provider].RunnerSets[set].Targets, Target{v.service, v.variant}) &&
		w.cfg.Compute[v.service].Variants[v.variant] == v.description && w.setups[v.set] == v.setup
}

// realistic makes the machines about as slow as real ones.
func (w *world) realistic() {
	w.boot = 3 * time.Minute
	w.takes = map[string]time.Duration{"Create": 5 * time.Second, "Delete": 5 * time.Second}
}

// providers returns the configuration with the fake providers.
func (w *world) providers(cfg Config) Config {
	cfg.Compute, cfg.Jobs = maps.Clone(cfg.Compute), maps.Clone(cfg.Jobs)
	for name, c := range cfg.Compute {
		c.Provider = fakeCompute{w, name, w.versions[name]}
		cfg.Compute[name] = c
	}
	for name, j := range cfg.Jobs {
		j.Provider = fakeJobs{w, name}
		if w.unread {
			j.Provider = struct{ jobs.Provider }{j.Provider}
		}
		cfg.Jobs[name] = j
	}
	return cfg
}

func (p testPool) SetDemand(queue string, demand int) {
	provider, id := parse(queue)
	p.For(provider).SetDemand(id, demand)
}

func (p testPool) Capacity(queue string) int {
	provider, id := parse(queue)
	return p.For(provider).Capacity(id)
}

// start runs a pool with the configuration of the world. Demands are reported
// before it runs, as name and number.
func (w *world) start(demands ...any) testPool {
	w.t.Helper()
	var logs logs
	cfg := w.providers(w.cfg)
	cfg.Logger = slog.New(slog.NewTextHandler(&logs, nil))
	pool, err := New(cfg)
	if err != nil {
		w.t.Fatal(err)
	}
	w.cfg = pool.cfg // with the defaults
	p := testPool{Pool: pool, logs: &logs}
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
	p.stop = func() {
		cancel()
		<-done
	}
	w.t.Cleanup(func() {
		p.stop()
		if strings.Contains(logs.String(), secret) {
			w.t.Error("the script of a runner was logged")
		}
		if state, err := json.Marshal(p.Status()); err != nil || strings.Contains(string(state), secret) {
			w.t.Errorf("the status has the script of a runner, or the error %v", err)
		}
	})
	return p
}

// add puts a machine into the world that existed before the pool started. The
// name is only what the test calls it, unless change sets another one.
func (w *world) add(label string, change func(*vm)) {
	v := &vm{old: true, label: label, service: "one", set: "ci/set", Machine: compute.Machine{
		ID:        "id-" + label,
		State:     compute.StateRunning,
		CreatedAt: time.Now().Add(-time.Hour),
	}}
	if change != nil {
		change(v)
	}
	if v.Name == "" {
		sum := sha256.Sum256([]byte(label))
		random := strings.ToLower(base32.StdEncoding.EncodeToString(sum[:])[:12])
		v.Name = "onejob-" + compute.ConfigTag(v.service) + "-" + setTag(v.set) + "-" + random
	}
	v.Handle = handle(v)
	w.mu.Lock()
	defer w.mu.Unlock()
	w.vms = append(w.vms, v)
}

func setTag(set string) string {
	provider, name, _ := strings.Cut(set, "/")
	return compute.SetTag(provider, name)
}

// handle is what a provider needs to reach the machine.
func handle(v *vm) string { return v.service + "/" + v.Name }

func withRunner(queue string, job bool) func(*vm) {
	return func(v *vm) {
		provider, id := parse(queue)
		v.set = provider + "/" + id.RunnerSet
		v.queue, v.record, v.runner, v.job = queue, id.Name, true, job
	}
}

// onService puts a machine on another compute service than "one".
func onService(service string, change func(*vm)) func(*vm) {
	return func(v *vm) {
		change(v)
		v.service = service
	}
}

// begin records a call and runs the hook that comes before its effect.
func (w *world) begin(ctx context.Context, c call) (call, error) {
	op := c.op
	c.at = time.Now()
	w.mu.Lock()
	w.calls = append(w.calls, c)
	h := w.before[op]
	w.mu.Unlock()
	time.Sleep(w.takes[op])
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

// named returns the machine that has a name, or that a test calls that.
func (w *world) named(name string) *vm {
	return w.find(func(v *vm) bool { return v.Name == name || v.label == name })
}

// callFor returns a call for a machine.
func (w *world) callFor(op, name string) call {
	w.mu.Lock()
	defer w.mu.Unlock()
	if v := w.named(name); v != nil {
		return call{op: op, name: v.label, queue: v.queue, service: v.service, set: v.set}
	}
	return call{op: op, name: name}
}

// limits returns the maximum of the compute config and of the runner set of a machine.
// The lock must be held.
func (w *world) limits(v *vm) (onService, inSet int) {
	provider, set, _ := strings.Cut(v.set, "/")
	return w.cfg.Compute[v.service].Max, w.cfg.Jobs[provider].RunnerSets[set].Max
}

// checkLimits checks some machines, of which the last one is new, against the limits that
// it had when its call began. A maximum that was lowered only counts for what comes after
// that. The lock must be held.
func (w *world) checkLimits(what string, last *vm, machines []*vm, serviceLimit, setLimit int) {
	onService, inSet := 0, 0
	for _, v := range machines {
		if v.service == last.service {
			onService++
		}
		if v.set == last.set {
			inSet++
		}
	}
	if onService > serviceLimit {
		w.t.Errorf("%d machines %s on %q, but the maximum is %d", onService, what, last.service, serviceLimit)
	}
	if setLimit > 0 && inSet > setLimit {
		w.t.Errorf("%d machines %s in %s, but the maximum is %d", inSet, what, last.set, setLimit)
	}
}

// fakeCompute is one compute service of the world. Another version is another provider
// for the same machines.
type fakeCompute struct {
	*world
	service string
	version int
}

func (w fakeCompute) CreateTimeout() time.Duration { return w.createTimeout }

func (w fakeCompute) Create(ctx context.Context, req compute.CreateRequest) (compute.Machine, error) {
	v := &vm{label: req.Name, service: w.service, variant: req.Variant, Machine: compute.Machine{
		Name:  req.Name,
		State: compute.StatePending,
	}}
	script, _ := strings.CutPrefix(req.SetupScript, "setup of ")
	v.set, v.setup, _ = strings.Cut(script, " ")
	config, tag, _ := compute.ParseName(req.Name)
	if config != compute.ConfigTag(w.service) || tag != setTag(v.set) {
		w.t.Errorf("machine %q on %q got the setup script of %q", req.Name, w.service, v.set)
	}

	w.mu.Lock()
	v.description = w.cfg.Compute[w.service].Variants[req.Variant]
	if !w.has(v) {
		w.t.Errorf("a machine of %s has the setup script %q and the target %s/%s",
			v.set, v.setup, v.service, v.variant)
	}
	w.coming = append(w.coming, v)
	serviceLimit, setLimit := w.limits(v)
	w.checkLimits("exist", v, slices.Concat(w.vms, w.coming), serviceLimit, setLimit)
	w.mu.Unlock()

	c, err := w.begin(ctx, call{
		op: "Create", name: req.Name, service: w.service, set: v.set, variant: req.Variant, version: w.version,
	})
	w.mu.Lock()
	w.coming = slices.DeleteFunc(w.coming, func(other *vm) bool { return other == v })
	if err != nil {
		w.mu.Unlock()
		return compute.Machine{}, err
	}
	// Another service gives out the same IDs.
	w.nextID[w.service]++
	v.ID = fmt.Sprint(w.nextID[w.service])
	v.CreatedAt = time.Now()
	v.readyAt = v.CreatedAt.Add(w.boot)
	w.vms = append(w.vms, v)
	got := v.Machine
	w.mu.Unlock()
	return got, w.end(ctx, c)
}

func (w fakeCompute) List(ctx context.Context) ([]compute.Machine, error) {
	c, err := w.begin(ctx, call{op: "List", service: w.service, version: w.version})
	if err != nil {
		return nil, err
	}
	w.mu.Lock()
	var list []compute.Machine
	for _, v := range w.vms {
		if v.service != w.service {
			continue
		}
		if v.State == compute.StatePending && !time.Now().Before(v.readyAt) {
			v.State = compute.StateRunning
			v.Handle = handle(v)
		}
		if !v.hidden {
			list = append(list, v.Machine)
		}
	}
	w.mu.Unlock()
	return list, w.end(ctx, c)
}

func (w fakeCompute) Delete(ctx context.Context, id string) error {
	w.mu.Lock()
	v := w.find(func(v *vm) bool { return v.service == w.service && v.ID == id })
	if v == nil {
		w.calls = append(w.calls, call{op: "Delete", service: w.service, at: time.Now()})
		w.mu.Unlock()
		return nil // An earlier Delete worked, but the pool was told that it failed.
	}
	// A job that removed the record only loses its own machine.
	mayWork := v.record != "" && !v.removed && v.State != compute.StateStopped
	if mayWork && time.Since(v.CreatedAt) < w.cfg.MaxLifetime {
		w.t.Errorf("Delete of machine %s, whose runner may have a job", v.label)
	}
	w.mu.Unlock()

	c, err := w.begin(ctx, w.callFor("Delete", v.Name))
	if err != nil {
		return err
	}
	w.mu.Lock()
	w.vms = slices.DeleteFunc(w.vms, func(other *vm) bool { return other == v })
	w.mu.Unlock()
	return w.end(ctx, c)
}

// reach returns the machine that a provider was asked to look at.
func (w fakeCompute) reach(op string, m compute.Machine) *vm {
	v := w.named(m.Name)
	if v != nil && (v.service != w.service || m.Handle != handle(v)) {
		w.t.Errorf("%s on %q for machine %s with handle %v", op, w.service, v.label, m.Handle)
	}
	return v
}

func (w fakeCompute) Check(ctx context.Context, m compute.Machine) (compute.Status, error) {
	c, err := w.begin(ctx, w.callFor("Check", m.Name))
	if err != nil {
		return compute.Status{}, err
	}
	w.mu.Lock()
	status := compute.Status{Reason: w.reason}
	if v := w.reach("Check", m); v != nil && w.reason == "" && !time.Now().Before(v.readyAt) {
		status = compute.Status{Ready: true, Queue: v.record}
		if v.record == "" {
			status.Note = w.note
		}
	}
	w.mu.Unlock()
	return status, w.end(ctx, c)
}

func (w fakeCompute) Start(ctx context.Context, m compute.Machine, queue string, r jobs.Runner) error {
	w.wantNew("Start", m.Name)
	c := w.callFor("Start", m.Name)
	label, forMachine := strings.CutPrefix(r.Script, secret+m.Name)
	label, setup, _ := strings.Cut(label, "\n")
	provider, id := parse(label)
	if !forMachine || id.Name != queue {
		w.t.Errorf("Start got the script of another runner on machine %s", m.Name)
	}
	c.queue = label
	var serviceLimit, setLimit int
	w.mu.Lock()
	if v := w.named(m.Name); v != nil {
		if !w.has(v) || v.setup != setup {
			w.t.Errorf("Start of a runner for %q on machine %s with the setup %q, which the config may not have anymore",
				setup, m.Name, v.setup)
		}
		serviceLimit, setLimit = w.limits(v)
	}
	w.mu.Unlock()
	c, err := w.begin(ctx, c)
	if err != nil {
		return err
	}
	w.mu.Lock()
	v := w.reach("Start", m)
	if v == nil || v.State != compute.StateRunning {
		w.mu.Unlock()
		return errFake
	}
	if v.record != "" {
		w.t.Errorf("second Start on machine %s", v.label)
	}
	if set := provider + "/" + id.RunnerSet; v.set != set {
		w.t.Errorf("machine %s of %s got a runner of %s", v.label, v.set, set)
	}
	v.queue, v.record, v.runner = label, queue, true
	var busy []*vm
	for _, v := range w.vms {
		if (v.runner || v.job) && v.State != compute.StateStopped {
			busy = append(busy, v)
		}
	}
	w.checkLimits("have a runner", v, busy, serviceLimit, setLimit)
	w.mu.Unlock()
	return w.end(ctx, c)
}

// fakeJobs is one CI system of the world.
type fakeJobs struct {
	*world
	provider string
}

func (w fakeJobs) SetupScript(runnerSet string) string {
	w.mu.Lock()
	defer w.mu.Unlock()
	set := w.provider + "/" + runnerSet
	return "setup of " + set + " " + w.setups[set]
}

func (w fakeJobs) ReadNote(runnerSet, note string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.notes = append(w.notes, w.provider+"/"+runnerSet+" "+note)
}

// Run is not called by the pool. The tests report the demand themselves.
func (w fakeJobs) Run(context.Context, jobs.Pool) error { return nil }

// wantNew fails the test if the running pool did not create the machine.
func (w *world) wantNew(op, name string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if v := w.named(name); v != nil && v.old {
		w.t.Errorf("%s for machine %s, which the running pool did not create", op, v.label)
	}
}

// begin checks that a call for a runner goes to the right provider.
func (w fakeJobs) begin(ctx context.Context, op string, id jobs.Queue, name string) (call, error) {
	c := w.callFor(op, name)
	c.queue = format(w.provider, id)
	if set := w.provider + "/" + id.RunnerSet; c.set != "" && c.set != set {
		w.t.Errorf("%s of %s for machine %s of %s", op, set, c.name, c.set)
	}
	return w.world.begin(ctx, c)
}

func (w fakeJobs) NewRunner(ctx context.Context, id jobs.Queue, name string) (jobs.Runner, error) {
	w.wantNew("NewRunner", name)
	c, err := w.begin(ctx, "NewRunner", id, name)
	if err != nil {
		return jobs.Runner{}, err
	}
	err = w.end(ctx, c)
	w.mu.Lock()
	defer w.mu.Unlock()
	return jobs.Runner{Script: secret + name + c.queue + "\n" + w.setups[w.provider+"/"+id.RunnerSet]}, err
}

func (w fakeJobs) RemoveRunner(ctx context.Context, id jobs.Queue, name string) (bool, error) {
	c, err := w.begin(ctx, "RemoveRunner", id, name)
	if err != nil {
		return false, err
	}
	w.mu.Lock()
	v := w.named(name)
	if v != nil && v.record != "" && v.record != id.Name {
		w.t.Errorf("RemoveRunner(%q, %q), but the record is %q", c.queue, c.name, v.record)
	}
	// The queue of a forged record has no runner of that name.
	known := v != nil && v.queue == c.queue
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

func (w *world) setReason(reason string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.reason = reason
}

func (w *world) setHidden(name string, hidden bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.named(name).hidden = hidden
}

func fail(context.Context, call) error { return errFake }

// refuse makes Create fail with the certainty that there is no machine.
func refuse(context.Context, call) error {
	return fmt.Errorf("%w: %w", compute.ErrNotCreated, errFake)
}

// hang waits until the call times out.
func hang(ctx context.Context, _ call) error {
	<-ctx.Done()
	return ctx.Err()
}

// only limits a hook to the calls that match.
func only(match func(c call) bool, h hook) hook {
	return func(ctx context.Context, c call) error {
		if !match(c) {
			return nil
		}
		return h(ctx, c)
	}
}

// atService matches the calls for some compute services.
func atService(names ...string) func(call) bool {
	return func(c call) bool { return slices.Contains(names, c.service) }
}

// ofSet matches the calls for some runner sets.
func ofSet(names ...string) func(call) bool {
	return func(c call) bool { return slices.Contains(names, c.set) }
}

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

// work lets time go by in which every runner that waits gets a job, which takes a
// minute. The demand stays the same, as if there always were another job.
func (w *world) work(d time.Duration) { w.workWith(d, time.Minute) }

// workWith is like work with jobs that take longer.
func (w *world) workWith(d, job time.Duration) {
	for end := time.Now().Add(d); time.Now().Before(end); {
		w.mu.Lock()
		for _, v := range w.vms {
			switch {
			case v.job && !time.Now().Before(v.jobEnds):
				v.job, v.runner = false, false
				v.State = compute.StateStopped
			case v.runner && !v.job:
				v.job = true
				v.jobEnds = time.Now().Add(job)
			}
		}
		w.mu.Unlock()
		pass(time.Minute)
	}
}

// count returns how often an operation was called.
func (w *world) count(op string) int {
	return len(w.queuesOf(op))
}

// countIn returns how often an operation was called for the machines of a runner
// set.
func (w *world) countIn(set, op string) int {
	w.mu.Lock()
	defer w.mu.Unlock()
	n := 0
	for _, c := range w.calls {
		if c.op == op && c.set == set {
			n++
		}
	}
	return n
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

// servicesOf returns the compute service of every call of an operation, in order.
func (w *world) servicesOf(op string) []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	services := []string{}
	for _, c := range w.calls {
		if c.op == op {
			services = append(services, c.service)
		}
	}
	return services
}

// want checks which machines exist. Each is described by its queue, or by "-" if
// it was never given to one.
func (w *world) want(when string, queues ...string) {
	w.t.Helper()
	w.wantMachines(when, func(*vm) bool { return true }, queues)
}

// wantAt is like want for one compute service.
func (w *world) wantAt(when, service string, queues ...string) {
	w.t.Helper()
	w.wantMachines(when+", on "+service, func(v *vm) bool { return v.service == service }, queues)
}

func (w *world) wantMachines(when string, match func(*vm) bool, queues []string) {
	w.t.Helper()
	w.mu.Lock()
	defer w.mu.Unlock()
	got := []string{}
	for _, v := range w.vms {
		if match(v) {
			got = append(got, cmp.Or(v.queue, "-"))
		}
	}
	slices.Sort(got)
	slices.Sort(queues)
	if !slices.Equal(got, queues) {
		w.t.Errorf("%s: machines = %q, want %q", when, got, queues)
	}
}

// wantCreated checks on which compute services machines were created, in order.
func (w *world) wantCreated(when string, services ...string) {
	w.t.Helper()
	if got := w.servicesOf("Create"); !slices.Equal(got, services) {
		w.t.Errorf("%s: created on %q, want %q", when, got, services)
	}
}

// wantNotes checks what the jobs providers got since the last call.
func (w *world) wantNotes(when string, notes ...string) {
	w.t.Helper()
	w.mu.Lock()
	defer w.mu.Unlock()
	if !slices.Equal(w.notes, notes) {
		w.t.Errorf("%s: notes = %q, want %q", when, w.notes, notes)
	}
	w.notes = nil
}

func (w *world) setNote(note string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.note = note
}

func (w *world) wantCalls(when, op string, want int) {
	w.t.Helper()
	if got := w.count(op); got != want {
		w.t.Errorf("%s: %d calls of %s, want %d", when, got, op, want)
	}
}

// wantAtMost checks how often an operation was called for the machines of a runner
// set, where the exact number does not matter.
func (w *world) wantAtMost(when, set, op string, limit int) {
	w.t.Helper()
	if got := w.countIn(set, op); got > limit {
		w.t.Errorf("%s: %d calls of %s for %s, want at most %d", when, got, op, set, limit)
	}
}

// wantLogged checks how many lines of the log have all of the parts.
func (p testPool) wantLogged(t *testing.T, when string, want int, parts ...string) {
	t.Helper()
	got := 0
	for line := range strings.Lines(p.logs.String()) {
		if !slices.ContainsFunc(parts, func(part string) bool { return !strings.Contains(line, part) }) {
			got++
		}
	}
	if got != want {
		t.Errorf("%s: %d lines with %q, want %d", when, got, parts, want)
	}
}

// pass lets time go by, until everything that happens by then is done.
func pass(d time.Duration) {
	time.Sleep(d)
	synctest.Wait()
}
