package daemon

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jimeh/onejob/internal/config"
	"github.com/jimeh/onejob/internal/jobs"
	"github.com/jimeh/onejob/internal/pool"
)

func TestAlive(t *testing.T) {
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	synctest.Test(t, func(t *testing.T) {
		now := time.Now()
		for name, tt := range map[string]struct {
			ctx             context.Context
			started, turned time.Duration // ago, or -1 if that was never
			want            bool
		}{
			"first turn to come":    {t.Context(), turnLimit - 1, -1, true},
			"first turn hangs":      {t.Context(), turnLimit, -1, false},
			"last turn a while ago": {t.Context(), time.Hour, turnLimit - 1, true},
			"turn hangs":            {t.Context(), time.Hour, turnLimit, false},
			"onejob stops":          {canceled, time.Hour, time.Hour, true},
		} {
			turned := now.Add(-tt.turned)
			if tt.turned < 0 {
				turned = time.Time{}
			}
			if got := alive(tt.ctx, now.Add(-tt.started), turned); got != tt.want {
				t.Errorf("%s: alive = %v, want %v", name, got, tt.want)
			}
		}
	})
}

func ask(h http.Handler, method, path string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(method, path, nil))
	return w
}

// wantHealth checks both answers.
func wantHealth(t *testing.T, h http.Handler, when string, live, ready bool) {
	t.Helper()
	for path, want := range map[string]bool{"/livez": live, "/readyz": ready} {
		code, body := http.StatusOK, "ok\n"
		if !want {
			code, body = http.StatusServiceUnavailable, "fail\n"
		}
		if got := ask(h, http.MethodGet, path); got.Code != code || got.Body.String() != body {
			t.Errorf("%s: %s = %d %q, want %d %q", when, path, got.Code, got.Body, code, body)
		}
	}
}

// A goroutine that waits for a mutex stops the time of synctest, so this uses the real one.
func TestLiveWhilePoolHangs(t *testing.T) {
	d, _ := newTestDaemon(t, &fakeCompute{}, keyFile(t), nil)
	h := d.newHealth(t.Context(), time.Now())
	release, locked, ended := make(chan struct{}), make(chan struct{}), make(chan struct{})
	go func() {
		defer close(ended)
		_ = d.pool.Reconfigure(d.parts.pool, func() { // It holds the lock meanwhile.
			close(locked)
			<-release
		})
	}()
	<-locked
	if got := ask(h, http.MethodGet, "/livez").Code; got != http.StatusOK {
		t.Errorf("/livez = %d", got)
	}
	began := time.Now()
	if got := ask(h, http.MethodGet, "/readyz").Code; got != http.StatusServiceUnavailable {
		t.Errorf("/readyz = %d after %v", got, time.Since(began))
	}
	close(release)
	<-ended
}

// reporter is a jobs provider that tells whether it is connected.
type reporter struct {
	fakeJobs
	unreachable atomic.Pointer[time.Time]
}

func (r *reporter) Report() jobs.Report {
	if since := r.unreachable.Load(); since != nil {
		return jobs.Report{Unreachable: *since}
	}
	return jobs.Report{}
}

func TestReady(t *testing.T) {
	type world struct {
		one, two *fakeCompute
		ci       *reporter
		cfg      pool.Config
		change   func(change func(cfg *pool.Config))
	}
	broken := func(context.Context) error { return errors.New("no route") }
	hangs := func(ctx context.Context) error {
		<-ctx.Done()
		return ctx.Err()
	}
	setMax := func(name string, most int) func(*pool.Config) {
		return func(cfg *pool.Config) {
			c := cfg.Compute[name]
			c.Max = most
			cfg.Compute[name] = c
		}
	}
	withoutTwo := func(cfg *pool.Config) {
		set := cfg.Jobs["ci"].RunnerSets["set"]
		set.Targets = set.Targets[:1]
		cfg.Jobs["ci"].RunnerSets["set"] = set
	}
	// Each step says for how long /readyz is still fine after it, or that it stays fine.
	const (
		forever = -1
		limit   = 5
	)
	type step struct {
		do   func(w *world)
		fine int // minutes
	}
	for name, steps := range map[string][]step{
		"all works":            {{func(*world) {}, forever}},
		"fails from the start": {{func(w *world) { w.two.list.Store(&broken) }, limit}},
		"hangs from the start": {{func(w *world) { w.two.list.Store(&hangs) }, limit}},
		"paused from the start": {{func(w *world) {
			w.two.list.Store(&broken)
			setMax("two", 0)(&w.cfg)
		}, forever}},
		"fails for a while": {
			{func(*world) {}, forever},
			// The last list was right now.
			{func(w *world) { w.two.list.Store(&broken) }, limit},
			{func(w *world) { w.two.list.Store(nil) }, forever},
		},
		"pausing it ends the alert": {
			{func(w *world) { w.two.list.Store(&broken) }, limit},
			{func(w *world) { w.change(setMax("two", 0)) }, forever},
			{func(w *world) { w.change(setMax("two", 1)) }, limit}, // not at once
		},
		"not used anymore": {
			{func(w *world) { w.two.list.Store(&broken) }, limit},
			{func(w *world) { w.change(withoutTwo) }, forever},
		},
		"removed": {
			{func(w *world) { w.two.list.Store(&broken) }, limit},
			{func(w *world) {
				w.change(func(cfg *pool.Config) {
					withoutTwo(cfg)
					delete(cfg.Compute, "two")
				})
			}, forever},
		},
		"another change does not start the time again": {
			{func(w *world) { w.two.list.Store(&broken) }, limit},
			{func(w *world) { w.change(setMax("one", 2)) }, 0},
		},
		"no answer for jobs": {
			{func(w *world) { w.ci.unreachable.Store(new(time.Now())) }, limit},
			{func(w *world) { w.ci.unreachable.Store(nil) }, forever},
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := &world{one: &fakeCompute{}, two: &fakeCompute{}, ci: &reporter{fakeJobs: fakeJobs{run: untilCanceled}}}
				w.cfg = pool.Config{
					Compute: map[string]pool.Compute{"one": {Provider: w.one, Max: 1}, "two": {Provider: w.two, Max: 1}},
					Jobs: map[string]pool.Jobs{"ci": {Provider: w.ci, RunnerSets: map[string]pool.RunnerSet{
						"set": {Targets: []pool.Target{{Compute: "one", Variant: "small"}, {Compute: "two", Variant: "small"}}},
					}}},
				}
				steps[0].do(w)
				d, err := newDaemon(&parts{config: config.Config{KeyFile: keyFile(t)}, pool: w.cfg}, slog.New(slog.DiscardHandler))
				if err != nil {
					t.Fatal(err)
				}
				w.change = func(change func(*pool.Config)) {
					change(&w.cfg)
					if err := d.pool.Reconfigure(w.cfg, func() {}); err != nil {
						t.Fatal(err)
					}
				}
				h := d.newHealth(t.Context(), time.Now())
				ctx, cancel := context.WithCancel(t.Context())
				result := make(chan error, 1)
				go func() { result <- d.Run(ctx, nil, nil) }()
				synctest.Wait()

				for i, s := range steps {
					when := fmt.Sprintf("step %d", i)
					if i > 0 {
						s.do(w)
						time.Sleep(reuse) // for the next state, and for the next list
						synctest.Wait()
					}
					switch s.fine {
					case 0:
						wantHealth(t, h, when, true, false)
					case forever:
						time.Sleep(12 * time.Second)
						wantHealth(t, h, when+" soon", true, true)
						time.Sleep(time.Hour)
						synctest.Wait()
						wantHealth(t, h, when+" later", true, true)
					default:
						time.Sleep(time.Duration(s.fine)*time.Minute - 20*time.Second)
						wantHealth(t, h, when+" shortly before", true, true)
						time.Sleep(20 * time.Second)
						wantHealth(t, h, when+" after the limit", true, false)
					}
				}
				cancel()
				if err := <-result; err != nil {
					t.Error(err)
				}
			})
		})
	}
}

// Calls that take long, a reload and a stop are no reason to start onejob again.
func TestLiveDuringLongCalls(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		c := &fakeCompute{create: func(context.Context) { <-release }}
		c.list.Store(new(func(context.Context) error { time.Sleep(55 * time.Second); return nil }))
		d, _ := newTestDaemon(t, c, keyFile(t), map[string]func(context.Context, jobs.Pool) error{"ci": oneJob})
		ctx, cancel := context.WithCancel(t.Context())
		h := d.newHealth(ctx, time.Now())
		result := make(chan error, 1)
		go func() { result <- d.Run(ctx, nil, nil) }()
		check := func(when string) {
			t.Helper()
			for range 300 {
				time.Sleep(time.Second)
				if got := ask(h, http.MethodGet, "/livez").Code; got != http.StatusOK {
					t.Fatalf("%s: /livez = %d", when, got)
				}
			}
		}
		check("during the creation")
		if since := time.Since(d.pool.LastTurn()); since > 10*time.Second {
			t.Errorf("the last turn was %v ago", since)
		}
		if err := d.pool.Reconfigure(d.parts.pool, func() {}); err != nil {
			t.Fatal(err)
		}
		check("after a reload")
		cancel()
		check("while it stops")
		close(release)
		if err := <-result; err != nil {
			t.Error(err)
		}
	})
}

// fixed is a handler with the same answers all the time.
func fixed(live, ready bool) health {
	return health{live: func() bool { return live }, ready: func(context.Context) bool { return ready }}
}

func localhost(port uint16) netip.AddrPort {
	return netip.AddrPortFrom(netip.AddrFrom4([4]byte{127, 0, 0, 1}), port)
}

// startHealth serves a handler on a free port.
func startHealth(t *testing.T, h http.Handler) string {
	t.Helper()
	l, err := listenTCP(localhost(0))
	if err != nil {
		t.Fatal(err)
	}
	d := &Daemon{log: slog.New(slog.DiscardHandler)}
	s := d.startServer("the test", func() (net.Listener, error) { return l, nil }, h)
	t.Cleanup(s.stop)
	return l.Addr().String()
}

// exchange sends some bytes and returns the whole answer, which ends because the server
// keeps no connection.
func exchange(t *testing.T, address, request string) string {
	t.Helper()
	c, err := net.Dial("tcp", address)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	_ = c.SetDeadline(time.Now().Add(20 * time.Second))
	_, _ = io.WriteString(c, request) // The server can close it early.
	answer, _ := io.ReadAll(c)
	return string(answer)
}

func TestHealthRequests(t *testing.T) {
	address := startHealth(t, fixed(true, false))
	get := func(line, more string) string { return line + " HTTP/1.1\r\nHost: canary\r\n" + more + "\r\n" }
	for request, want := range map[string]struct {
		code  string
		body  string
		allow bool
	}{
		get("GET /livez", ""):                                {"200 OK", "ok\n", false},
		get("GET /livez?a=b", ""):                            {"200 OK", "ok\n", false},
		get("HEAD /livez", ""):                               {"200 OK", "", false},
		get("GET /readyz", ""):                               {"503 Service Unavailable", "fail\n", false},
		get("HEAD /readyz", ""):                              {"503 Service Unavailable", "", false},
		get("POST /livez", "Content-Length: 1000000000\r\n"): {"405 Method Not Allowed", "only GET and HEAD\n", true},
		get("OPTIONS /readyz", ""):                           {"405 Method Not Allowed", "only GET and HEAD\n", true},
		get("OPTIONS *", ""):                                 {"404 Not Found", "not found\n", false},
		get("GET /", ""):                                     {"404 Not Found", "not found\n", false},
		get("GET /livez/", ""):                               {"404 Not Found", "not found\n", false},
		get("GET //livez", ""):                               {"404 Not Found", "not found\n", false},
		get("GET /status", ""):                               {"404 Not Found", "not found\n", false},
		get("GET /livez", "X: "+strings.Repeat("x", 16<<10)+"\r\n"): {"431 Request Header Fields Too Large", "", false},
	} {
		line, _, _ := strings.Cut(request, "\r\n")
		t.Run(line, func(t *testing.T) {
			answer := exchange(t, address, request)
			head, body, _ := strings.Cut(answer, "\r\n\r\n")
			if !strings.HasPrefix(head, "HTTP/1.1 "+want.code+"\r\n") {
				t.Errorf("answer = %q, want %s", answer, want.code)
			}
			if strings.HasPrefix(want.code, "431") {
				return // Go writes the rest of this one.
			}
			if body != want.body {
				t.Errorf("answer = %q, want the body %q", answer, want.body)
			}
			for _, header := range []string{
				"Content-Type: text/plain; charset=utf-8", "Cache-Control: no-store",
				"X-Content-Type-Options: nosniff", "Connection: close",
			} {
				if !strings.Contains(head, "\r\n"+header) {
					t.Errorf("the answer has no %q: %q", header, head)
				}
			}
			if strings.Contains(head, "\r\nAllow: GET, HEAD") != want.allow || strings.Contains(answer, "canary") {
				t.Errorf("answer = %q", answer)
			}
		})
	}
}

func TestConnectionLimits(t *testing.T) {
	// fill opens as many connections as there can be. Each sends a part of a request. Then
	// it checks that another one is closed.
	fill := func(t *testing.T) (address string, began time.Time, all []net.Conn) {
		t.Helper()
		address = startHealth(t, fixed(true, true))
		dial := func() net.Conn {
			t.Helper()
			c, err := net.Dial("tcp", address)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = c.Close() })
			_ = c.SetDeadline(time.Now().Add(20 * time.Second))
			return c
		}
		began = time.Now()
		for range maxConnections {
			c := dial()
			if _, err := io.WriteString(c, "GET /livez HTTP/1.1\r\n"); err != nil {
				t.Fatal(err)
			}
			all = append(all, c)
		}
		if _, err := bufio.NewReader(dial()).ReadByte(); err == nil || time.Since(began) > 4*time.Second {
			t.Errorf("one connection too many: error = %v after %v, want that it is closed at once", err, time.Since(began))
		}
		return address, began, all
	}

	t.Run("the others are served", func(t *testing.T) {
		t.Parallel()
		_, began, all := fill(t)
		for i, c := range all {
			_, _ = io.WriteString(c, "Host: a\r\n\r\n") // The answer shows whether that worked.
			if answer, err := io.ReadAll(c); err != nil || !strings.HasPrefix(string(answer), "HTTP/1.1 200") {
				t.Fatalf("connection %d: %q after %v, error = %v", i, answer, time.Since(began), err)
			}
		}
	})

	t.Run("slow ones do not hold their places forever", func(t *testing.T) {
		t.Parallel()
		address, began, all := fill(t)
		for _, c := range all {
			if _, err := io.Copy(io.Discard, c); err != nil {
				t.Fatalf("a slow connection is still open after %v: %v", time.Since(began), err)
			}
		}
		if answer := exchange(t, address, "GET /livez HTTP/1.1\r\nHost: a\r\n\r\n"); !strings.HasPrefix(answer, "HTTP/1.1 200") {
			t.Errorf("after the slow ones: %q", answer)
		}
	})
}

// Go would also listen on IPv6, which nobody asked for.
func TestListenIPv4Only(t *testing.T) {
	l, err := listenTCP(netip.MustParseAddrPort("0.0.0.0:0"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	_, port, _ := net.SplitHostPort(l.Addr().String())
	if c, err := net.Dial("tcp4", "127.0.0.1:"+port); err != nil {
		t.Error(err)
	} else {
		_ = c.Close()
	}
	if c, err := net.Dial("tcp6", "[::1]:"+port); err == nil {
		_ = c.Close()
		t.Error("it also listens on IPv6")
	}
}

// eventually waits until a condition is true that another goroutine causes.
func eventually(t *testing.T, what string, condition func() bool) {
	t.Helper()
	for end := time.Now().Add(20 * time.Second); !condition(); time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("%s did not happen", what)
		}
	}
}

func TestHealthAddress(t *testing.T) {
	d, l := newTestDaemon(t, &fakeCompute{}, keyFile(t), nil)
	d.listenDelay = time.Millisecond
	var attempts atomic.Int32
	d.listenTCP = func(a netip.AddrPort) (net.Listener, error) { // before a server uses it
		attempts.Add(1)
		return listenTCP(a)
	}
	h := healthCheck{daemon: d, handler: fixed(true, true)}
	defer h.stop()
	use := func(address netip.AddrPort) {
		d.parts.config.HealthAddress = address
		h.update()
	}
	problem := func() string { return d.collect().health }
	works := func(address netip.AddrPort) bool {
		c, err := net.Dial("tcp4", address.String())
		if err != nil {
			return false
		}
		_ = c.Close()
		return true
	}

	use(netip.AddrPort{})
	if d.shown.get().health != nil {
		t.Error("there is a server without an address")
	}

	// Another program has the port.
	other, err := listenTCP(localhost(0))
	if err != nil {
		t.Fatal(err)
	}
	address := netip.MustParseAddrPort(other.Addr().String())
	use(address)
	if got := problem(); !strings.Contains(got, "address already in use") {
		t.Errorf("problem = %q", got)
	}
	use(netip.AddrPort{})
	before := attempts.Load() // The server has stopped.
	use(address)
	eventually(t, "another attempt", func() bool { return attempts.Load() > before+2 })
	if got := strings.Count(l.String(), "level=ERROR"); got != 2 { // once for each server
		t.Errorf("%d errors, want 2:\n%s", got, l)
	}
	_ = other.Close()
	eventually(t, "listening", func() bool { return problem() == "" })
	if !works(address) {
		t.Error("nobody listens")
	}

	count := attempts.Load()
	use(address)
	if got := attempts.Load(); got != count || !works(address) {
		t.Errorf("%d more attempts for the same address", got-count)
	}

	// Both cannot be there at the same time.
	use(netip.AddrPortFrom(netip.IPv4Unspecified(), address.Port()))
	if got := problem(); got != "" || attempts.Load() != count+1 || !works(address) {
		t.Errorf("problem = %q after %d more attempts", got, attempts.Load()-count)
	}

	use(netip.AddrPort{})
	if works(address) || problem() != "" {
		t.Error("it still listens")
	}
}
