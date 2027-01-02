package github

import (
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jimeh/onejob/internal/jobs"
)

// listing lists repositories.
func (f *fakeGitHub) listing(repositories ...string) Config {
	cfg := f.config()
	cfg.Repositories = repositories
	return cfg
}

// wantSessions compares when sessions were opened or closed after the start and where,
// in any order.
func (f *fakeGitHub) wantSessions(want ...string) {
	f.t.Helper()
	var got []string
	for _, event := range f.allEvents() {
		if strings.Contains(event, "open session") || strings.Contains(event, "close session") {
			got = append(got, event)
		}
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		f.t.Errorf("sessions:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestUpdateRepositories(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFake(t)
		f.install(1, "octo/alpha", 1)
		f.install(2, "octo/beta", 2)
		f.install(3, "octo/gamma", 3)
		p := f.provider(f.listing("octo/alpha", "octo/beta"))
		defer f.run(p)()
		f.after(20 * time.Second)
		f.register(p, "octo/beta", "waiting")
		f.register(p, "octo/beta", "busy")
		f.setBusy("busy")
		f.after(30 * time.Second)
		f.update(p, f.listing("Octo/Alpha", "octo/gamma")) // Another spelling is no change.
		f.after(time.Minute)

		f.wantSessions("0s open session in id/1", "0s open session in id/2",
			"30s close session in id/2", "30s open session in id/3")
		if got := f.lastDemand(); !maps.Equal(got, map[string]string{
			"octo/alpha": "1", "octo/beta": "0", "octo/gamma": "3",
		}) {
			t.Errorf("demand = %v", got)
		}
		f.wantRemove(p, "octo/beta", "waiting", true, "")
		f.wantRemove(p, "octo/beta", "busy", false, "")
		f.wantNoRunner(p, "octo/beta")
		f.silent(func() { f.wantRemove(p, "octo/delta", "busy", false, "not configured") })
	})
}

func TestUpdateRunnerSets(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFake(t)
		p := f.provider(f.config())
		defer f.run(p)()
		f.after(30 * time.Second)
		f.register(p, "octo/alpha", "waiting")
		cfg := f.config()
		cfg.RunnerSets = map[string]RunnerSet{"large": {Image: "registry.example/runner:2"}}
		f.update(p, cfg)
		if got := p.SetupScript("large"); !strings.Contains(got, "registry.example/runner:2") {
			t.Errorf("the setup script does not have the new image:\n%s", got)
		}
		f.after(time.Minute)
		f.wantEvents([]string{"demand", "close"}, "0s demand octo/alpha small 0",
			"30s close session", "30s demand octo/alpha small 0", "30s demand octo/alpha large 0")
		f.wantRemove(p, "octo/alpha", "waiting", true, "")
		f.wantNoRunner(p, "octo/alpha")

		runner, err := p.NewRunner(t.Context(), jobs.Queue{RunnerSet: "large", Name: "octo/alpha"}, "new")
		if err != nil || !strings.Contains(runner.Script, "registry.example/runner:2") {
			t.Errorf("error = %v, and the script of the runner has the new image: %t", err, err == nil)
		}
		cfg.RunnerSets = map[string]RunnerSet{"large": {Image: "registry.example/runner:3"}}
		f.update(p, cfg)
		f.after(2 * time.Minute)
		f.wantEvents([]string{"close"}, "30s close session")
	})
}

// Each config serves something else, and the runners from before can still be removed.
func TestUpdateWhatIsServed(t *testing.T) {
	prepare := func(t *testing.T) *fakeGitHub {
		f := newFake(t)
		f.installations["hexa"] = 13
		f.groups = map[string]int{"builders": 7}
		f.install(1, "octo/alpha", 1)
		f.install(2, "hexa/beta", 1)
		for _, home := range []string{"orgs/octo", "orgs/hexa", "orgs/1"} {
			f.addScaleSetIn(home, "small").assigned = 1
		}
		f.addScaleSetIn("orgs/octo", "small").group = 7
		f.scaleSets[len(f.scaleSets)-1].assigned = 1
		f.installations["1"] = 14
		return f
	}
	organization := func(name, group string) func(*fakeGitHub) Config {
		return func(f *fakeGitHub) Config {
			cfg := f.organizing(group)
			cfg.Organization = name
			return cfg
		}
	}
	discover := func(account string) func(*fakeGitHub) Config {
		return func(f *fakeGitHub) Config {
			cfg := f.discovering()
			cfg.Discover = account
			return cfg
		}
	}
	list := func(f *fakeGitHub) Config { return f.listing("octo/alpha") }
	for name, tt := range map[string]struct {
		from, to     func(*fakeGitHub) Config
		old, current string // queues
	}{
		"another organization":      {organization("octo", ""), organization("hexa", ""), "octo", "hexa"},
		"another group":             {organization("octo", ""), organization("octo", "builders"), "octo", "octo@builders"},
		"the default group":         {organization("octo", "builders"), organization("octo", ""), "octo@builders", "octo"},
		"from a list to discover":   {list, discover("octo"), "octo/alpha", "octo/alpha#1"},
		"from discover to a list":   {discover("octo"), list, "octo/alpha#1", "octo/alpha"},
		"discover another account":  {discover("octo"), discover("hexa"), "octo/alpha#1", "hexa/beta#2"},
		"from a list to everything": {list, organization("octo", ""), "octo/alpha", "octo"},
		// The organization has the ID of the repository as its name.
		"an account with a number": {discover("octo"), organization("1", ""), "octo/alpha#1", "1"},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := prepare(t)
				p := f.provider(tt.from(f))
				defer f.run(p)()
				f.after(20 * time.Second)
				f.register(p, tt.old, "waiting")
				f.register(p, tt.old, "busy")
				f.setBusy("busy")
				if got := f.lastDemand(); len(got) != 1 || got[tt.old] != "1" {
					t.Fatalf("demand = %v, want only that of %s", got, tt.old)
				}

				f.after(30 * time.Second)
				f.update(p, tt.to(f))
				f.after(40 * time.Second)
				if got := f.lastDemand(); !maps.Equal(got, map[string]string{tt.old: "0", tt.current: "1"}) {
					t.Errorf("demand = %v, want that of %s", got, tt.current)
				}
				f.wantRemove(p, tt.old, "waiting", true, "")
				f.wantRemove(p, tt.old, "busy", false, "")
				f.wantNoRunner(p, tt.old)
				f.register(p, tt.current, "new")
				f.wantRemove(p, tt.current, "new", true, "")
				f.silent(func() {
					// A job can write this on its machine.
					for _, forged := range []string{"octo/other", "octo/alpha#99", "", "#", "99", "octo@other"} {
						f.wantRemove(p, forged, "busy", false, "not")
					}
				})

				f.update(p, tt.from(f))
				f.after(50 * time.Second)
				if got := f.lastDemand(); !maps.Equal(got, map[string]string{tt.old: "1", tt.current: "0"}) {
					t.Errorf("demand = %v, want that of %s again", got, tt.old)
				}
			})
		})
	}
}

// A repository that nobody wants to serve must not be served until the next list.
func TestUpdateDiscoverPublic(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFake(t)
		f.install(1, "octo/alpha", 1)
		f.install(2, "octo/public", 1).visibility = "public"
		f.install(3, "octo/listed", 1).visibility = "public"
		cfg := f.discovering()
		cfg.DiscoverPublic = true
		p := f.provider(cfg)
		defer f.run(p)()
		f.after(30 * time.Second)
		cfg.DiscoverPublic = false
		cfg.Repositories = []string{"octo/listed"}
		f.edit(func() { f.installed[0].archived = true })
		f.update(p, cfg)
		f.after(40 * time.Second)
		cfg.Repositories = nil
		f.answer = func(request string, _ *http.Request) (*http.Response, error) {
			if request == "list repositories" {
				return response(http.StatusBadRequest, ""), nil
			}
			return nil, nil
		}
		f.update(p, cfg)
		f.after(41 * time.Second)
		f.wantEvents([]string{"list repositories"}, "0s list repositories page=1",
			"30s list repositories page=1", "40s list repositories page=1", "41s list repositories page=1")
		f.wantSessions("0s open session in id/1", "0s open session in id/2", "0s open session in id/3",
			"30s close session in id/1", "30s close session in id/2", "40s close session in id/3")
	})
}

// The list is about another account than the one that is configured when it ends.
func TestUpdateDiscardsList(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFake(t)
		f.installations["hexa"] = 13
		f.install(1, "octo/alpha", 1)
		f.install(2, "hexa/beta", 1)
		cfg := f.discovering()
		p := f.provider(cfg)
		lists := 0
		f.answer = func(request string, r *http.Request) (*http.Response, error) {
			if request != "list repositories" {
				return nil, nil
			}
			f.edit(func() { lists++ })
			if lists == 1 {
				cfg.Discover = "hexa"
				next, err := newProvider(cfg, &http.Client{Transport: f})
				if err != nil {
					t.Error(err)
				}
				p.Update(next)
				if r.Context().Err() == nil {
					t.Error("the request goes on")
				}
				// The answer comes anyway.
				return response(http.StatusOK, `{"total_count":1,"repositories":[{"id":1,"full_name":"octo/alpha",`+
					`"private":true,"archived":false,"disabled":false}]}`), nil
			}
			return nil, nil
		}
		defer f.run(p)()
		f.after(5 * time.Minute)
		f.wantSessions("0s open session in id/2")
		if strings.Contains(f.log.String(), "cannot get the repositories") {
			t.Errorf("the log has an error that the change caused:\n%s", &f.log)
		}
	})
}

// The App can have several keys at GitHub for a while, and then the old one is deleted.
func TestUpdateKey(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFake(t)
		f.install(1, "octo/alpha", 1)
		f.install(2, "octo/beta", 1)
		f.keys = map[string]string{"client": testKey()}
		p := f.provider(f.listing("octo/alpha", "octo/beta"))
		defer f.run(p)()
		f.after(20 * time.Second)
		f.register(p, "octo/beta", "waiting")
		f.update(p, f.listing("octo/alpha")) // The other one is not served anymore.
		f.after(30 * time.Second)

		cfg := f.listing("octo/alpha")
		cfg.PrivateKey = newKey()
		f.edit(func() { f.keys["client"] = newKey() })
		f.update(p, cfg)
		f.after(2 * time.Hour) // The tokens from before are not valid anymore.
		f.register(p, "octo/alpha", "new")
		f.wantRemove(p, "octo/beta", "waiting", true, "")
		f.wantSessions("0s open session in id/1", "0s open session in id/2", "20s close session in id/2")
	})
}

func TestUpdateKeyAfterRefusal(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFake(t)
		var repositories, want []string
		for id := 1; id <= 12; id++ {
			name := "octo/r" + strconv.Itoa(id)
			f.install(id, name, 1)
			repositories = append(repositories, name)
		}
		f.keys = map[string]string{"client": newKey()}
		p := f.provider(f.listing(repositories...))
		defer f.run(p)()
		f.after(20*time.Minute + 30*time.Second) // The next attempts are 12 minutes away.
		f.wantSessions()
		f.wantRemove(p, "octo/r1", "any", false, "HTTP 401")
		f.silent(func() { f.wantRemove(p, "octo/r1", "any", false, "HTTP 401") })

		cfg := f.listing(repositories...)
		cfg.PrivateKey = newKey()
		f.update(p, cfg)
		f.wantRemove(p, "octo/r1", "any", true, "")
		f.after(21 * time.Minute)
		for _, event := range f.allEvents() {
			if when, _, ok := strings.Cut(event, " open session"); ok {
				want = append(want, when)
			}
		}
		if got := slices.Concat(slices.Repeat([]string{"20m30s"}, 10), []string{"20m33s", "20m36s"}); !slices.Equal(got, want) {
			t.Errorf("sessions opened after %q, want %q", want, got)
		}
	})
}

// The answer to a request with the old key says nothing about the new one.
func TestUpdateKeyDuringRemoveRunner(t *testing.T) {
	refused := func() *http.Response { return response(http.StatusForbidden, "") }
	limited := func() *http.Response { return response(http.StatusForbidden, "", "Retry-After", "600") }
	for name, tt := range map[string]struct {
		old func() *http.Response // the answer to the old key, or nil if that works
		// new is the answer to the new key before the other one comes, or nil if nobody asks.
		new func() *http.Response
	}{
		"the old one is refused":      {old: refused},
		"the old one is limited":      {old: limited},
		"only the new one is limited": {new: limited},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newFake(t)
				f.addScaleSet("small")
				f.answer = func(request string, r *http.Request) (*http.Response, error) {
					switch {
					case request != "get runner":
					case strings.Contains(r.URL.RawQuery, "old"):
						time.Sleep(10 * time.Second)
						if tt.old != nil {
							return tt.old(), nil
						}
					case tt.new != nil:
						return tt.new(), nil
					}
					return nil, nil
				}
				p := f.provider(f.config())
				var old sync.WaitGroup
				old.Go(func() {
					removed, err := p.RemoveRunner(t.Context(), testQueue, "old")
					if want := tt.old == nil; removed != want || (err == nil) != want {
						t.Errorf("with the old key: RemoveRunner = %t, %v, want %t", removed, err, want)
					}
				})
				cfg := f.config()
				cfg.PrivateKey = newKey()
				f.update(p, cfg)
				if tt.new != nil {
					f.wantRemove(p, testQueue.Name, "new", false, "rate limit")
				}
				old.Wait()
				if tt.new == nil {
					f.wantRemove(p, testQueue.Name, "new", true, "")
					return
				}
				time.Sleep(5 * time.Minute)
				f.silent(func() { f.wantRemove(p, testQueue.Name, "new", false, "rate limit") })
			})
		})
	}
}

// A new delay starts at one second, so that another problem is noticed soon.
func TestUpdateToAnotherWrongKey(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFake(t)
		f.keys = map[string]string{"client": "none"}
		p := f.provider(f.config())
		defer f.run(p)()
		f.after(20 * time.Minute)
		before := len(f.allEvents())
		cfg := f.config()
		cfg.PrivateKey = newKey()
		f.update(p, cfg)
		f.after(20*time.Minute + 10*time.Second)
		var got []string
		for _, event := range f.allEvents()[before:] {
			when, _, _ := strings.Cut(event, " ")
			got = append(got, when)
		}
		if want := []string{"20m0s", "20m1s", "20m3s", "20m7s"}; !slices.Equal(got, want) {
			t.Errorf("attempts after %q, want %q", got, want)
		}
	})
}

func TestUpdateClientID(t *testing.T) {
	const n = 120 // The last one has its turn after 5.5 minutes.
	for name, works := range map[string]bool{"works": true, "is refused": false} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newFake(t)
				var repositories []string
				for id := 1; id <= n; id++ {
					repositories = append(repositories, "octo/r"+strconv.Itoa(id))
					f.install(id, repositories[id-1], 1)
				}
				f.install(n+1, "octo/old", 1)
				f.keys = map[string]string{"client": testKey()}
				p := f.provider(f.listing(append(repositories, "octo/old")...))
				defer f.run(p)()
				f.after(10 * time.Minute)
				f.register(p, "octo/old", "waiting")
				before := len(f.allEvents())

				cfg := f.listing(repositories...)
				cfg.ClientID = "other"
				if works {
					f.edit(func() { f.keys["other"] = testKey() })
				}
				f.update(p, cfg)
				f.after(11 * time.Minute)
				// The new App may not be installed there.
				f.wantRemove(p, "octo/old", "waiting", true, "")
				f.after(20 * time.Minute)

				opened, closed := map[string]int{}, 0
				demand := map[string][]string{} // by queue
				for _, event := range f.allEvents()[before:] {
					when, what, _ := strings.Cut(event, " ")
					switch parts := strings.Fields(what); {
					case strings.HasPrefix(what, "open session"):
						opened[when]++
					case strings.HasPrefix(what, "close session"):
						closed++
					case parts[0] == "demand":
						demand[parts[1]] = append(demand[parts[1]], parts[3]+" "+when)
					}
				}
				if closed != n+1 {
					t.Errorf("%d sessions were closed, want all", closed)
				}
				if got := demand["octo/old"]; !slices.Equal(got, []string{"0 10m0s"}) {
					t.Errorf("demand of the repository that was removed = %q", got)
				}
				delete(demand, "octo/old")
				if len(demand) != n {
					t.Errorf("%d queues reported a demand, want %d", len(demand), n)
				}
				if !works {
					for queue, got := range demand {
						if !slices.Equal(got, []string{"0 15m0s"}) {
							t.Errorf("demand of %s = %q, want 0 after 5 minutes", queue, got)
						}
					}
					return
				}
				if opened["10m0s"] != 10 || opened["10m3s"] != 1 || len(opened) != n-9 {
					t.Errorf("sessions opened = %v, want the normal pace", opened)
				}
				lost := 0
				for queue, got := range demand {
					if strings.HasPrefix(got[0], "0 ") {
						lost++ // It waited for its turn for 5 minutes or more.
					}
					if !strings.HasPrefix(got[len(got)-1], "1 ") {
						t.Errorf("demand of %s = %q, want 1 at last", queue, got)
					}
				}
				if lost != 11 {
					t.Errorf("%d queues lost their demand for a while, want the last 11", lost)
				}
			})
		})
	}
}

func TestUpdateDuringSlowStart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFake(t)
		var repositories []string
		for id := 1; id <= 30; id++ {
			repositories = append(repositories, "octo/r"+strconv.Itoa(id))
			f.install(id, repositories[id-1], 1)
		}
		p := f.provider(f.listing(repositories...))
		defer f.run(p)()
		f.after(10 * time.Second)
		opened := f.lastDemand()
		if len(opened) != 13 {
			t.Fatalf("%d queues have a session, want 13", len(opened))
		}
		// One that still waits for its turn is removed.
		waits := slices.IndexFunc(repositories, func(name string) bool { return opened[name] == "" })
		repositories = slices.Delete(repositories, waits, waits+1)
		f.install(31, "octo/new", 1)
		f.update(p, f.listing(append(repositories, "octo/new")...))
		f.after(2 * time.Minute)

		sessions := 0
		for _, event := range f.allEvents() {
			if strings.Contains(event, "open session") {
				sessions++
			}
			if strings.Contains(event, "close session") {
				t.Errorf("a session was closed: %s", event)
			}
		}
		if sessions != 30 {
			t.Errorf("%d sessions, want 30", sessions)
		}
		f.eventsWith("1m3s open session in id/31", "1m3s demand octo/new small 1")
	})
}

func TestRetire(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFake(t)
		f.install(1, "octo/alpha", 1)
		p := f.provider(f.discovering())
		defer f.run(p)()
		f.after(20 * time.Second)
		f.register(p, "octo/alpha#1", "busy")
		f.setBusy("busy")
		p.Retire()
		f.after(10 * time.Minute)
		f.wantEvents([]string{"list repositories"}, "0s list repositories page=1")
		f.wantSessions("0s open session in id/1", "20s close session in id/1")
		f.wantRemove(p, "octo/alpha#1", "busy", false, "")
		f.wantNoRunner(p, "octo/alpha#1")

		// What was known 10 minutes ago does not count.
		f.edit(func() { f.installed[0].visibility = "public" })
		f.install(2, "octo/beta", 1)
		f.update(p, f.discovering())
		f.after(11 * time.Minute)
		f.wantSessions("0s open session in id/1", "20s close session in id/1", "10m0s open session in id/2")
	})
}

func TestUpdateBeforeRun(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFake(t)
		p := f.provider(f.listing("octo/alpha"))
		f.update(p, f.listing("octo/beta"))
		defer f.run(p)()
		f.after(time.Second)
		f.wantDemand("map[octo/beta:0]")
	})
}

// GitHub does not repeat the demand while a session stays open, so the pool must not
// forget it if both changes come before the provider notices the first one.
func TestPoolWhenProviderIsBack(t *testing.T) {
	for name, noticed := range map[string]bool{"at once": false, "later": true} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newFake(t)
				f.addScaleSet("small").assigned = 1
				provider := f.provider(f.config())
				cfg := f.poolConfig(provider, &fakeMachines{
					github: f, slow: 30 * time.Second, queues: map[string]string{},
				})
				p, stop := f.runPoolWith(provider, cfg)
				defer stop()
				f.after(10 * time.Second)
				without := cfg
				without.Jobs = nil
				next := f.provider(f.config())
				retire := func() {}
				want := []string{"0s open session"}
				if noticed {
					retire = provider.Retire
					want = append(want, "10s close session", "10s open session")
				}
				if err := p.Reconfigure(without, retire); err != nil {
					t.Fatal(err)
				}
				if noticed {
					synctest.Wait()
				}
				if err := p.Reconfigure(cfg, func() { provider.Update(next) }); err != nil {
					t.Fatal(err)
				}
				f.after(5 * time.Minute)
				f.wantEvents([]string{"session", "machine of"}, append(want,
					"30s delete machine of ", "40s start machine of octo/alpha")...)
			})
		})
	}
}

func TestUpdateOldImage(t *testing.T) {
	for name, tt := range map[string]struct {
		change func(p *Provider, cfg *Config)
		keeps  bool
	}{
		"something else":     {func(_ *Provider, cfg *Config) { cfg.PrivateKey = newKey() }, true},
		"another image":      {func(_ *Provider, cfg *Config) { cfg.RunnerSets = map[string]RunnerSet{"small": {Image: "other"}} }, false},
		"runner set removed": {func(_ *Provider, cfg *Config) { cfg.RunnerSets = map[string]RunnerSet{"large": {}} }, false},
		"provider removed":   {func(p *Provider, _ *Config) { p.Retire() }, false},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				time.Sleep(27 * 365 * 24 * time.Hour) // See TestOldImage.
				f := newFake(t)
				p := f.provider(f.config())
				p.ReadNote("small", madeBefore(month))
				f.wantOldImages(p, "before", 1, "small")

				cfg := f.config()
				tt.change(p, &cfg)
				if len(p.images) > 0 { // It is not retired.
					p.Update(f.provider(cfg))
				}
				if tt.keeps {
					f.wantOldImages(p, "after", 1, "small")
				} else {
					f.wantOldImages(p, "after", 1)
				}

				p.Update(f.provider(f.config()))
				p.ReadNote("small", madeBefore(month))
				if tt.keeps {
					f.wantOldImages(p, "still old", 1, "small")
				} else {
					f.wantOldImages(p, "it is news again", 2, "small")
				}
			})
		})
	}
}
