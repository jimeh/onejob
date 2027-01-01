package daemon

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/netip"
	"os"
	"path"
	"reflect"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jimeh/onejob/internal/access/ssh"
	"github.com/jimeh/onejob/internal/compute"
	"github.com/jimeh/onejob/internal/compute/vm"
	"github.com/jimeh/onejob/internal/compute/vm/krystal"
	"github.com/jimeh/onejob/internal/config"
	"github.com/jimeh/onejob/internal/jobs/github"
	"github.com/jimeh/onejob/internal/pool"
	"github.com/jimeh/onejob/internal/status"
)

// TestMain keeps the GitHub providers from the internet: nothing listens on that port.
func TestMain(m *testing.M) {
	_ = os.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")
	os.Exit(m.Run())
}

const canary = "canary"

var appKey = sync.OnceValue(func() string {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		panic(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{
		Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key),
	}))
})

// process is a running daemon with a config that a test can change.
type process struct {
	t       *testing.T
	daemon  *Daemon // only for after synctest.Wait
	logs    logs
	signals chan os.Signal
	stop    context.CancelFunc
	result  chan error

	config config.Config
	// before runs when the config is loaded, if it is set. Its error is that of load.
	before func() error
	loads  int

	mu   sync.Mutex
	sent []string // the token of each request to Krystal
}

// startProcess runs a daemon with one compute config and one jobs provider. Krystal has
// no machines and does not answer anything but lists of machines.
func startProcess(t *testing.T) *process {
	t.Helper()
	key, _ := newSSHKey(t)
	p := &process{
		t: t, signals: make(chan os.Signal, 1), result: make(chan error, 1),
		config: config.Config{
			SSH:     ssh.Config{Key: key, AllowedSources: []netip.Prefix{netip.MustParsePrefix("203.0.113.10/32")}},
			KeyFile: keyFile(t),
			Krystal: map[string]krystal.Config{"london": krystalConfig("london")},
			GitHub:  map[string]github.Config{"personal": gitHubConfig("octo/alpha")},
			Pool: pool.Config{
				Compute: map[string]pool.Compute{"london": {Max: 1}},
				Jobs:    map[string]pool.Jobs{"personal": poolJobs("london")},
			},
		},
	}
	usual := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = usual })
	http.DefaultTransport = roundTripper(p.answer)

	d, err := New(p.config, slog.New(slog.NewTextHandler(&p.logs, nil)))
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(t.Context())
	p.daemon, p.stop = d, stop
	go func() {
		p.result <- d.Run(ctx, p.signals, func() (config.Config, []string, error) {
			p.loads++
			if p.before != nil {
				if err := p.before(); err != nil {
					return config.Config{}, []string{"a made-up warning"}, err
				}
			}
			return p.config, nil, nil
		})
	}()
	synctest.Wait()
	t.Cleanup(func() {
		if strings.Contains(p.logs.String(), canary) || strings.Contains(p.logs.String(), "PRIVATE KEY") {
			t.Errorf("the log has a secret:\n%s", &p.logs)
		}
		state, err := json.Marshal(p.daemon.collect().status(""))
		if err != nil || strings.Contains(string(state), canary) || strings.Contains(string(state), "PRIVATE KEY") {
			t.Errorf("the status has a secret, or the error %v:\n%s", err, state)
		}
	})
	return p
}

func krystalConfig(name string) krystal.Config {
	return krystal.Config{
		Name: name, Token: canary, Organization: "org_example", DataCenter: "uk-lon-01", Network: "uk-lon-01-public",
		Variants: map[string]krystal.Variant{"small": {Package: "example-small", DiskTemplate: "ubuntu"}},
	}
}

func gitHubConfig(repositories ...string) github.Config {
	return github.Config{
		ClientID: "client", PrivateKey: appKey(), Repositories: repositories,
		RunnerSets: map[string]github.RunnerSet{"linux": {}},
	}
}

func poolJobs(compute string) pool.Jobs {
	return pool.Jobs{RunnerSets: map[string]pool.RunnerSet{
		"linux": {Targets: []pool.Target{{Compute: compute, Variant: "small"}}},
	}}
}

func (p *process) answer(r *http.Request) (*http.Response, error) {
	p.mu.Lock()
	p.sent = append(p.sent, strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
	p.mu.Unlock()
	body, ok := map[string]string{
		"virtual_machines": `{"virtual_machines":[],"pagination":{"total_pages":0,"total":0}}`,
		"trash_objects":    `{"trash_objects":[],"pagination":{"total_pages":0,"total":0}}`,
	}[path.Base(r.URL.Path)]
	if !ok {
		<-r.Context().Done()
		return nil, r.Context().Err()
	}
	return &http.Response{
		StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body)),
	}, nil
}

// clone lets a test change the config without an effect on the one in use.
func (p *process) clone() *config.Config {
	c := &p.config
	c.Krystal, c.GitHub = maps.Clone(c.Krystal), maps.Clone(c.GitHub)
	c.Pool.Compute, c.Pool.Jobs = maps.Clone(c.Pool.Compute), maps.Clone(c.Pool.Jobs)
	return c
}

// reload sends the signal and returns what the log has of it.
func (p *process) reload() string {
	p.t.Helper()
	before := len(p.logs.String())
	p.signals <- syscall.SIGHUP
	synctest.Wait()
	return p.logs.String()[before:]
}

// requests returns the tokens of all requests to Krystal so far.
func (p *process) requests() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.sent)
}

// during returns what the log has of some time, and the tokens of the requests to Krystal.
func (p *process) during(d time.Duration) (log string, tokens []string) {
	before, sent := len(p.logs.String()), len(p.requests())
	time.Sleep(d)
	synctest.Wait()
	return p.logs.String()[before:], p.requests()[sent:]
}

func (p *process) end() {
	p.t.Helper()
	stopped := time.Now()
	p.stop()
	if err := <-p.result; err != nil || time.Since(stopped) != 0 {
		p.t.Errorf("error = %v after %v, want none and at once", err, time.Since(stopped))
	}
}

func wantText(t *testing.T, log string, count int, text string) {
	t.Helper()
	if got := strings.Count(log, text); got != count {
		t.Errorf("the log has %q %d times, want %d:\n%s", text, got, count, log)
	}
}

func (p *process) changeToken(name, token string) {
	c := p.clone()
	settings := c.Krystal[name]
	settings.Token = token
	c.Krystal[name] = settings
}

func TestReload(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := startProcess(t)
		defer p.end()
		p.during(5 * time.Second)

		sent := len(p.requests())
		log := p.reload()
		wantText(t, log, 1, "the config was read again, and nothing changed")
		if got := len(p.requests()) - sent; strings.Count(log, "\n") != 1 || got != 0 {
			t.Errorf("%d requests, want none, and only one line in the log:\n%s", got, log)
		}

		p.changeToken("london", "canary-2")
		c := p.clone()
		c.Krystal["paris"] = krystalConfig("paris")
		c.Pool.Compute["paris"] = pool.Compute{Max: 1}
		p.changeToken("paris", "canary-paris")
		c.GitHub["personal"] = gitHubConfig("octo/alpha", "octo/beta")
		c.GitHub["work"] = gitHubConfig("hexa/gamma")
		c.Pool.Jobs["work"] = poolJobs("paris")
		log = p.reload()
		wantText(t, log, 1, `msg="the new config is in use" changed="compute.london.krystal.token, `+
			`compute.paris (new), jobs.personal.github.repositories, jobs.work (new)"`)
		wantText(t, log, 0, "level=ERROR")

		log, tokens := p.during(2 * time.Minute)
		for _, part := range []string{"compute=paris", "queue=octo/beta", "jobs=work"} {
			if !strings.Contains(log, part) {
				t.Errorf("the log has no %s, so it did not start:\n%s", part, log)
			}
		}
		// The checks of the old driver have ended too.
		if slices.Contains(tokens, canary) || !slices.Contains(tokens, "canary-2") {
			t.Errorf("tokens of the requests = %q, want only new ones", tokens)
		}
	})
}

// The config in use goes on, and nothing of the other one is left.
func TestReloadRefused(t *testing.T) {
	otherKey, _ := newSSHKey(t)
	for name, tt := range map[string]struct {
		change func(p *process, c *config.Config)
		want   []string // the problems
	}{
		"cannot load it": {func(p *process, _ *config.Config) {
			p.before = func() error { return errors.Join(errors.New("problem-1"), errors.New("problem-2")) }
		}, []string{"problem-1", "problem-2"}},
		"a part finds problems": {func(_ *process, c *config.Config) {
			c.GitHub["personal"] = gitHubConfig("no-owner")
			c.Krystal["paris"] = krystal.Config{}
		}, []string{`compute config \"paris\"`, `jobs provider \"personal\"`}},
		"the pool finds a problem": {func(_ *process, c *config.Config) {
			c.Pool.MaxIdle = 13 * time.Hour
		}, []string{"max idle"}},
		"another organization": {func(_ *process, c *config.Config) {
			settings := c.Krystal["london"]
			settings.Organization = "org_other"
			c.Krystal["london"] = settings
		}, []string{`from the organization \"org_example\" to the organization \"org_other\"`}},
		"another SSH key": {func(_ *process, c *config.Config) { c.SSH.Key = otherKey }, []string{"restart"}},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := startProcess(t)
				defer p.end()
				usual := p.config
				p.changeToken("london", "canary-2") // Not even this may be used.
				c := p.clone()
				c.KeyFile = keyFile(t)
				c.GitHub["work"] = gitHubConfig("hexa/gamma")
				c.Pool.Jobs["work"] = poolJobs("london")
				tt.change(p, c)

				log := p.reload()
				wantText(t, log, len(tt.want), `level=ERROR msg="the new config is not used, and the old one stays in use"`)
				for _, problem := range tt.want {
					wantText(t, log, 1, problem)
				}
				if p.before != nil {
					wantText(t, log, 1, `level=WARN msg="a made-up warning"`)
				}
				wantText(t, log, 0, "the new config is in use")
				if !free(t, c.KeyFile) || free(t, usual.KeyFile) {
					t.Error("the key file of the new config is locked, or that of the old one is not anymore")
				}
				log, tokens := p.during(time.Minute)
				wantText(t, log, 0, "jobs=work")
				if slices.Contains(tokens, "canary-2") || !slices.Contains(tokens, canary) {
					t.Errorf("tokens of the requests = %q, want only the old one", tokens)
				}
				p.config, p.before = usual, nil
				wantText(t, p.reload(), 1, "nothing changed")
			})
		})
	}
}

// free reports whether another process could lock the file.
func free(t *testing.T, name string) bool {
	t.Helper()
	f, err := os.Open(name)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	return syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) == nil
}

func TestReloadLock(t *testing.T) {
	const held, cannot = "another onejob process", "cannot lock"
	link := func(t *testing.T, from, to string) {
		t.Helper()
		if err := os.Link(from, to); err != nil {
			t.Fatal(err)
		}
	}
	for name, tt := range map[string]struct {
		// prepare changes the files and returns the name of the key file in the new config.
		prepare  func(t *testing.T, file string) string
		want     string // in the log
		old, new bool   // whether another process could lock the file afterwards
	}{
		"the same file": {func(_ *testing.T, file string) string { return file }, "nothing changed", false, false},
		"the same file under another name": {func(t *testing.T, file string) string {
			link(t, file, file+".new")
			return file + ".new"
		}, "changed=ssh.key_file", false, false},
		"another file": {func(t *testing.T, _ string) string { return keyFile(t) }, "changed=ssh.key_file", true, false},
		// An editor or a tool that deploys it can do this.
		"another file under the same name": {func(t *testing.T, file string) string {
			if err := os.Rename(keyFile(t), file); err != nil {
				t.Fatal(err)
			}
			return file
		}, "nothing changed", true, false},
		"a file that another process has": {func(t *testing.T, _ string) string {
			file := keyFile(t)
			f, err := os.Open(file)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = f.Close() })
			if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
				t.Fatal(err)
			}
			return file
		}, held, false, false},
		"a file that cannot be locked": {
			func(_ *testing.T, file string) string { return file + ".gone" },
			"changed=ssh.key_file", true, true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := startProcess(t)
				defer p.end()
				old := p.config.KeyFile + ".old" // stays the name of the first file
				link(t, p.config.KeyFile, old)
				p.config.KeyFile = tt.prepare(t, p.config.KeyFile)
				log := p.reload()
				wantText(t, log, 1, tt.want)
				if tt.old != free(t, old) {
					t.Errorf("the old file is free: %v, want %v", !tt.old, tt.old)
				}
				if strings.HasSuffix(p.config.KeyFile, ".gone") {
					wantText(t, log, 1, cannot)
				} else if tt.new != free(t, p.config.KeyFile) {
					t.Errorf("the new file is free: %v, want %v", !tt.new, tt.new)
				}
				wantText(t, p.reload(), 1, map[bool]string{false: "nothing changed", true: held}[tt.want == held])
			})
		})
	}
}

func TestReloadSignals(t *testing.T) {
	t.Run("several during a reload lead to one more", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			p := startProcess(t)
			defer p.end()
			p.before = func() error { time.Sleep(time.Second); return nil }
			p.reload()
			for range 3 {
				select { // as package signal does
				case p.signals <- syscall.SIGHUP:
				default:
				}
			}
			p.during(time.Minute)
			if p.loads != 2 {
				t.Errorf("the config was loaded %d times, want 2", p.loads)
			}
		})
	})

	t.Run("onejob stops during a reload", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			p := startProcess(t)
			p.before = func() error { p.stop(); return nil }
			p.changeToken("london", "canary-2")
			p.clone().KeyFile = keyFile(t)
			p.signals <- syscall.SIGHUP
			if err := <-p.result; err != nil {
				t.Error(err)
			}
			wantText(t, p.logs.String(), 0, "the new config")
			wantText(t, p.logs.String(), 1, "onejob has stopped")
		})
	})

	// A select can choose either if the signal is there when ctx ends.
	t.Run("onejob stops before a reload", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			p := startProcess(t)
			d := &Daemon{}
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			d.reload(ctx, func() (config.Config, []string, error) {
				t.Error("the config was loaded")
				return config.Config{}, nil, errors.New("made-up")
			})
			p.end()
		})
	})
}

func TestReloadRemoves(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := startProcess(t)
		c := p.clone()
		c.Krystal["paris"] = krystalConfig("paris")
		c.Pool.Compute["paris"] = pool.Compute{Max: 1}
		both := p.config
		p.reload()

		c = p.clone()
		delete(c.Krystal, "london")
		delete(c.Pool.Compute, "london")
		delete(c.GitHub, "personal")
		delete(c.Pool.Jobs, "personal")
		without := p.config
		log := p.reload()
		wantText(t, log, 1, `changed="compute.london (removed), jobs.personal (removed)"`)
		wantText(t, log, 1, `level=WARN msg="a compute config was removed`)
		log, _ = p.during(5 * time.Minute)
		wantText(t, log, 0, "jobs=personal")
		wantText(t, log, 0, "compute=london") // Nothing prepares it anymore.

		p.config = both
		wantText(t, p.reload(), 1, `changed="compute.london (new), jobs.personal (new)"`)
		log, _ = p.during(5 * time.Minute)
		for _, name := range []string{"jobs=personal", "compute=london"} {
			if !strings.Contains(log, name) {
				t.Errorf("the log has no %s, so it is not back:\n%s", name, log)
			}
		}
		wantText(t, log, 0, "Run was called before")

		p.config = without
		p.reload()
		before := len(p.logs.String())
		p.end()
		log = p.logs.String()[before:]
		wantText(t, log, 1, `level=WARN msg="a compute config that was removed may still have machines`)
		wantText(t, log, 1, "compute=london")
	})
}

// Idle machines only work with the access provider that prepared them, a driver must know
// what the one before it did, and two jobs providers of one name would report different
// demands.
func TestReloadKeeps(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := startProcess(t)
		defer p.end()
		parts := func() *parts { return p.daemon.parts }
		first := parts()
		driver, provider := first.compute["london"].driver, first.jobs["personal"].provider
		// replaced checks that a driver does nothing that could disturb another one.
		replaced := func(old *krystal.Driver) bool {
			ctx, cancel := context.WithTimeout(t.Context(), old.CreateTimeout())
			defer cancel()
			_, err := old.Create(ctx, vm.CreateRequest{
				Name:    compute.NewName(compute.ConfigTag("london"), compute.SetTag("personal", "linux")),
				Variant: "small", UserData: "invented",
			})
			return strings.Contains(err.Error(), "replaced")
		}

		c := p.clone()
		c.Pool.Compute["london"] = pool.Compute{Max: 2}
		c.Pool.MaxIdle = time.Hour
		c.SSH.Port = ssh.DefaultPort // as before, but now it is there
		c.GitHub["personal"] = gitHubConfig("octo/beta")
		p.reload()
		if now := parts(); now == first || now.compute["london"].driver != driver || now.access != first.access {
			t.Error("the driver or the access provider changed without a reason")
		}

		p.changeToken("london", "canary-2")
		p.reload()
		second := parts().compute["london"].driver
		if second == driver || !replaced(driver) || parts().access != first.access {
			t.Error("the new token needs a new driver that succeeds the old one, and nothing else")
		}

		both := p.config
		c = p.clone()
		c.Krystal, c.GitHub = nil, nil
		c.Pool.Compute, c.Pool.Jobs = nil, nil
		p.reload()
		if replaced(second) {
			t.Error("a driver was replaced although its config is gone")
		}
		p.config = both
		p.reload()
		if !replaced(second) || parts().compute["london"].driver == second {
			t.Error("the driver does not succeed the one from before the removal")
		}
		if parts().jobs["personal"].provider != provider {
			t.Error("there are two jobs providers of the same name")
		}

		third := parts().compute["london"].driver
		p.clone().SSH.AllowedSources = []netip.Prefix{netip.MustParsePrefix("198.51.100.7/32")}
		p.reload()
		if !replaced(third) || parts().access == first.access {
			t.Error("the machines do not get the new allowed sources")
		}
	})
}

func TestReloadOrderOfSources(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := startProcess(t)
		defer p.end()
		one, two := netip.MustParsePrefix("203.0.113.10/32"), netip.MustParsePrefix("198.51.100.7/32")
		p.clone().SSH.AllowedSources = []netip.Prefix{one, two}
		p.reload()
		before := p.daemon.parts

		p.clone().SSH.AllowedSources = []netip.Prefix{two, one, two}
		p.config.Pool.MaxIdle = time.Hour
		p.reload()
		now := p.daemon.parts
		if now == before {
			t.Fatal("the config is not in use")
		}
		if now.compute["london"].driver != before.compute["london"].driver || now.access != before.access {
			t.Error("the driver or the access provider was replaced")
		}
		// The pool replaces machines if this differs.
		if got, want := now.pool.Compute["london"].Variants, before.pool.Compute["london"].Variants; !maps.Equal(got, want) {
			t.Errorf("new machines are like %q now, want %q", got, want)
		}
	})
}

func TestStatusOfReload(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := startProcess(t)
		check := func(when string, want status.Reload) {
			t.Helper()
			if got := p.daemon.collect().status("").Reload; !reflect.DeepEqual(got, want) {
				t.Errorf("%s: %+v, want %+v", when, got, want)
			}
		}
		check("at the start", status.Reload{})

		time.Sleep(time.Minute)
		refused := wire(time.Now())
		p.before = func() error { return errors.New("problem-1\nproblem-2") }
		p.reload()
		check("refused", status.Reload{RefusedAt: refused, Problems: []status.Text{"problem-1", "problem-2"}})

		time.Sleep(time.Minute)
		unchanged := wire(time.Now())
		p.before = nil
		p.reload()
		check("the same as in use", status.Reload{LastSuccessAt: unchanged})

		time.Sleep(time.Minute)
		refused = wire(time.Now())
		usual := p.config
		p.clone().Pool.MaxIdle = 13 * time.Hour
		p.reload()
		check("refused by the pool", status.Reload{
			LastSuccessAt: unchanged, RefusedAt: refused,
			Problems: []status.Text{"pool: max idle (13h0m0s) must be shorter than max lifetime (12h0m0s)"},
		})

		time.Sleep(time.Minute)
		applied := wire(time.Now())
		p.config = usual
		c := p.clone()
		c.Krystal["paris"] = krystalConfig("paris")
		c.Pool.Compute["paris"] = pool.Compute{}
		p.reload()
		check("applied", status.Reload{LastSuccessAt: applied})
		got := p.daemon.collect().status("").Compute
		if len(got) != 2 || got[1].Name != "paris" || !got[1].Paused {
			t.Errorf("compute configs = %+v, want also the new one", got)
		}

		time.Sleep(time.Minute)
		delete(p.clone().Krystal, "paris")
		delete(p.config.Pool.Compute, "paris")
		p.before = func() error { p.stop(); return nil }
		p.reload()
		p.end()
		check("onejob stopped meanwhile", status.Reload{LastSuccessAt: applied})
	})
}
