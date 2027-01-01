package github

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jimeh/onejob/internal/jobs"
)

// install adds a private repository to the installation, with a scale set that has
// some jobs.
func (f *fakeGitHub) install(id int, name string, jobs int) *fakeRepository {
	r := &fakeRepository{id: id, name: name, visibility: "private"}
	f.addScaleSetIn(r.home(), "small").assigned = jobs
	f.mu.Lock()
	defer f.mu.Unlock()
	f.installed = append(f.installed, r)
	return r
}

func (f *fakeGitHub) uninstall(id int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.installed = slices.DeleteFunc(f.installed, func(r *fakeRepository) bool { return r.id == id })
}

// edit changes repositories while the provider may ask for them.
func (f *fakeGitHub) edit(change func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	change()
}

func (f *fakeGitHub) setBusy(runner string) {
	f.edit(func() {
		for i := range f.runners {
			if f.runners[i].Name == runner {
				f.runners[i].busy = true
			}
		}
	})
}

// discovering has no list of repositories.
func (f *fakeGitHub) discovering() Config {
	cfg := f.config()
	cfg.Repositories = nil
	cfg.Discover = "octo"
	cfg.DiscoverInterval = time.Minute
	return cfg
}

// after waits until some time after the start. Lists are requested once a minute,
// so tests change something half a minute later.
func (f *fakeGitHub) after(d time.Duration) {
	time.Sleep(d - time.Since(f.began))
	synctest.Wait()
}

func (f *fakeGitHub) allEvents() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.events)
}

// lastDemand has the last demand of each queue.
func (f *fakeGitHub) lastDemand() map[string]string {
	demand := map[string]string{}
	for _, event := range f.allEvents() {
		if parts := strings.Fields(event); parts[1] == "demand" {
			demand[parts[2]] = parts[4]
		}
	}
	return demand
}

func TestDiscover(t *testing.T) {
	for _, tt := range []struct {
		discover string
		public   bool
		listed   []string
		want     []string
	}{
		{"", true, []string{"octo/private", "octo/listed"}, []string{"octo/listed", "octo/private"}},
		{
			"octo", false, nil,
			[]string{"octo/internal#2", "octo/private#1"},
		},
		{
			"octo", false,
			[]string{"octo/listed", "octo/archived"},
			[]string{"octo/internal#2", "octo/listed#4", "octo/private#1"},
		},
		{
			"octo", true,
			[]string{"octo/archived"},
			[]string{"octo/internal#2", "octo/listed#4", "octo/private#1", "octo/public#3"},
		},
	} {
		t.Run(fmt.Sprintf("%q %t %v", tt.discover, tt.public, tt.listed), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newFake(t)
				f.install(1, "Octo/Private", 0)
				f.install(2, "octo/internal", 0).visibility = "internal"
				f.install(3, "octo/public", 0).visibility = "public"
				f.install(4, "octo/listed", 0).visibility = "public"
				f.install(5, "octo/archived", 0).archived = true
				f.install(6, "octo/disabled", 0).disabled = true
				cfg := f.config()
				cfg.Discover, cfg.DiscoverPublic, cfg.Repositories = tt.discover, tt.public, tt.listed
				stop := f.run(f.provider(cfg))
				f.after(100 * time.Second)
				var got []string
				for name := range f.lastDemand() {
					got = append(got, name)
				}
				slices.Sort(got)
				if !slices.Equal(got, tt.want) {
					t.Errorf("served = %q, want %q", got, tt.want)
				}
				if tt.discover == "" {
					f.wantEvents([]string{"list repositories"})
				} else {
					f.wantEvents([]string{"list repositories"}, "0s list repositories page=1", "1m30s list repositories page=1")
				}
				stop()
			})
		})
	}
}

func TestListedRepositoryIsMissing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFake(t)
		f.install(1, "octo/alpha", 0)
		cfg := f.discovering()
		cfg.Repositories = []string{"octo/alpha", "Octo/Missing"}
		defer f.run(f.provider(cfg))()
		wantWarnings := func(after time.Duration, want int) {
			t.Helper()
			f.after(after)
			if got := strings.Count(f.log.String(), "repository=octo/missing"); got != want {
				t.Errorf("after %s: %d messages about octo/missing, want %d:\n%s", after, got, want, &f.log)
			}
			if strings.Count(f.log.String(), "level=WARN") != strings.Count(f.log.String(), "has no access") {
				t.Errorf("unexpected warning:\n%s", &f.log)
			}
		}
		wantWarnings(0, 1)
		wantWarnings(5*time.Minute+30*time.Second, 1)
		f.install(2, "octo/missing", 0)
		wantWarnings(6*time.Minute+30*time.Second, 2) // It is served now.
		f.uninstall(2)
		wantWarnings(7*time.Minute+30*time.Second, 3)
		wantWarnings(10*time.Minute+30*time.Second, 4) // It is not served anymore.
	})
}

func TestPagesOfRepositories(t *testing.T) {
	for n, pages := range map[int][]string{
		100: {"0s list repositories page=1"},
		101: {"0s list repositories page=1", "0s list repositories page=2"},
	} {
		t.Run(strconv.Itoa(n), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newFake(t)
				for id := 1; id <= n; id++ {
					f.install(id, "octo/r"+strconv.Itoa(id), 0)
				}
				stop := f.run(f.provider(f.discovering()))
				f.after(0)
				f.wantEvents([]string{"list repositories"}, pages...)
				f.after(5 * time.Minute)
				if got := len(f.lastDemand()); got != n {
					t.Errorf("%d repositories are served, want %d", got, n)
				}
				stop()
			})
		})
	}
}

// The warning comes once, and again after there were fewer.
func TestManyRepositories(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFake(t)
		cfg := f.discovering()
		cfg.RunnerSets["large"] = RunnerSet{}
		for id := 1; id <= 30; id++ {
			f.install(id, "octo/r"+strconv.Itoa(id), 0)
		}
		defer f.run(f.provider(cfg))()
		wantWarnings := func(after time.Duration, want int) {
			t.Helper()
			f.after(after)
			if got := strings.Count(f.log.String(), "not well suited"); got != want {
				t.Errorf("after %s: %d warnings, want %d", after, got, want)
			}
		}
		wantWarnings(30*time.Second, 0)
		f.install(31, "octo/r31", 0)
		wantWarnings(3*time.Minute+30*time.Second, 1)
		f.uninstall(31)
		wantWarnings(6*time.Minute+30*time.Second, 1)
		f.install(31, "octo/r31", 0)
		wantWarnings(8*time.Minute+30*time.Second, 2)
	})
}

func TestRepositoriesChange(t *testing.T) {
	const second = time.Second
	type change struct {
		at time.Duration
		do func(f *fakeGitHub, alpha *fakeRepository)
	}
	archive := func(yes bool) func(*fakeGitHub, *fakeRepository) {
		return func(_ *fakeGitHub, alpha *fakeRepository) { alpha.archived = yes }
	}
	remove := func(f *fakeGitHub, _ *fakeRepository) {
		f.installed = slices.DeleteFunc(f.installed, func(r *fakeRepository) bool { return r.id == 1 })
	}
	restore := func(f *fakeGitHub, alpha *fakeRepository) { f.installed = append(f.installed, alpha) }
	rename := func(name string) func(*fakeGitHub, *fakeRepository) {
		return func(_ *fakeGitHub, alpha *fakeRepository) { alpha.name = name }
	}
	other := func(name string) func(*fakeGitHub, *fakeRepository) {
		return func(f *fakeGitHub, _ *fakeRepository) {
			f.installed = append(f.installed, &fakeRepository{id: 3, name: name, visibility: "private"})
		}
	}
	for name, tt := range map[string]struct {
		changes []change
		want    []string // after the session of octo/alpha at the start
	}{
		"added": {
			[]change{{30 * second, other("octo/new")}},
			[]string{"1m0s open session in id/3", "1m0s demand octo/new#3 small 3"},
		},
		"removed": {
			[]change{{30 * second, remove}},
			[]string{"2m0s close session in id/1", "2m0s demand octo/alpha#1 small 0"},
		},
		"missing once": {[]change{{30 * second, remove}, {90 * second, restore}}, nil},
		"missing, there and missing again": {
			[]change{{30 * second, remove}, {90 * second, restore}, {150 * second, remove}},
			[]string{"4m0s close session in id/1", "4m0s demand octo/alpha#1 small 0"},
		},
		"removed and back": {
			[]change{{30 * second, remove}, {150 * second, restore}},
			[]string{
				"2m0s close session in id/1", "2m0s demand octo/alpha#1 small 0",
				"3m0s open session in id/1", "3m0s demand octo/alpha#1 small 1",
			},
		},
		"public and back": {
			[]change{
				{30 * second, func(_ *fakeGitHub, alpha *fakeRepository) { alpha.visibility = "public" }},
				{90 * second, func(_ *fakeGitHub, alpha *fakeRepository) { alpha.visibility = "private" }},
			},
			[]string{
				"1m0s close session in id/1", "1m0s demand octo/alpha#1 small 0",
				"2m0s open session in id/1", "2m0s demand octo/alpha#1 small 1",
			},
		},
		"archived and back": {
			[]change{{30 * second, archive(true)}, {90 * second, archive(false)}},
			[]string{
				"1m0s close session in id/1", "1m0s demand octo/alpha#1 small 0",
				"2m0s open session in id/1", "2m0s demand octo/alpha#1 small 1",
			},
		},
		"renamed": {
			[]change{{30 * second, rename("octo/gamma")}},
			[]string{
				"1m0s close session in id/1", "1m0s demand octo/alpha#1 small 0",
				"1m0s open session in id/1", "1m0s demand octo/gamma#1 small 1",
			},
		},
		"another spelling": {[]change{{30 * second, rename("OCTO/Alpha")}}, nil},
		// Nothing is lost while the name leads to two of them.
		"name taken": {
			[]change{{30 * second, func(f *fakeGitHub, alpha *fakeRepository) {
				remove(f, alpha)
				other("octo/alpha")(f, alpha)
			}}},
			[]string{
				"1m0s open session in id/3", "1m0s demand octo/alpha#3 small 3",
				"2m0s close session in id/1", "2m0s demand octo/alpha#1 small 0",
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newFake(t)
				alpha := f.install(1, "octo/alpha", 1)
				f.install(2, "octo/beta", 2)
				f.addScaleSetIn("id/3", "small").assigned = 3
				stop := f.run(f.provider(f.discovering()))
				for _, c := range tt.changes {
					f.after(c.at)
					f.edit(func() { c.do(f, alpha) })
				}
				f.after(6*time.Minute + 30*second)
				f.wantEvents(
					[]string{"session in id/1", "session in id/3", "demand octo/alpha", "demand octo/gamma", "demand octo/new"},
					append([]string{"0s open session in id/1", "0s demand octo/alpha#1 small 1"}, tt.want...)...)
				// The other queue never notices.
				f.wantEvents([]string{"session in id/2", "demand octo/beta"},
					"0s open session in id/2", "0s demand octo/beta#2 small 2")

				before := f.lastDemand()
				stop()
				if after := f.lastDemand(); fmt.Sprint(after) != fmt.Sprint(before) {
					t.Errorf("demand after the end = %v, want %v", after, before)
				}
				for _, s := range f.scaleSets {
					if s.session != "" {
						t.Errorf("the session in %s is still open", s.repository)
					}
				}
			})
		})
	}
}

func TestRepositoriesSwapNames(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFake(t)
		alpha, beta := f.install(1, "octo/alpha", 1), f.install(2, "octo/beta", 2)
		defer f.run(f.provider(f.discovering()))()
		f.after(30 * time.Second)
		f.edit(func() { alpha.name, beta.name = beta.name, alpha.name })
		f.after(90 * time.Second)
		f.wantDemand("map[octo/alpha#1:0 octo/alpha#2:2 octo/beta#1:1 octo/beta#2:0]")
	})
}

// This happens if a name moves while the pages are read.
func TestTwoRepositoriesWithOneName(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFake(t)
		renamed := f.install(1, "octo/alpha", 1)
		f.install(2, "octo/alpha", 2)
		defer f.run(f.provider(f.discovering()))()
		// GitHub has the first one under this name, and refuses the client of the other.
		f.after(30 * time.Second)
		f.wantDemand("map[octo/alpha#1:1]")
		f.edit(func() { renamed.name = "octo/old" })
		f.after(90 * time.Second)
		f.wantDemand("map[octo/alpha#1:0 octo/alpha#2:2 octo/old#1:1]")
	})
}

func (f *fakeGitHub) wantDemand(want string) {
	f.t.Helper()
	if got := fmt.Sprint(f.lastDemand()); got != want {
		f.t.Errorf("demand = %s, want %s", got, want)
	}
}

// In each of these answers, octo/alpha is missing, but they do not prove that it
// is gone.
func TestDoubtfulListKeepsRepositories(t *testing.T) {
	const beta = `{"id":2,"full_name":"octo/beta","private":true,"archived":false,"disabled":false}`
	page := func(total int, entries ...string) string {
		return fmt.Sprintf(`{"total_count":%d,"repositories":[%s]}`, total, strings.Join(entries, ","))
	}
	// These are not served, so that they do not matter otherwise.
	var archived []*fakeRepository
	for id := 1001; id <= 1101; id++ {
		archived = append(archived, &fakeRepository{id: id, name: "octo/r" + strconv.Itoa(id), archived: true})
	}
	for name, tt := range map[string]struct {
		status  int
		pages   []string
		warning string
	}{
		"server error":          {500, []string{page(1, beta)}, "HTTP 500"},
		"not found":             {404, []string{page(1, beta)}, "HTTP 404"},
		"not JSON":              {200, []string{"<html>"}, "unexpected answer"},
		"cut off":               {200, []string{strings.TrimSuffix(page(1, beta), "}")}, "unexpected answer"},
		"empty object":          {200, []string{"{}"}, "unexpected answer"},
		"null":                  {200, []string{"null"}, "unexpected answer"},
		"no number":             {200, []string{`{"repositories":[]}`}, "unexpected answer"},
		"no repositories":       {200, []string{`{"total_count":0}`}, "unexpected answer"},
		"repositories are null": {200, []string{`{"total_count":0,"repositories":null}`}, "unexpected answer"},
		"second page fails":     {200, []string{encode(t, page100(101, archived[:100]...)), "{}"}, "unexpected answer"},

		"fewer than counted": {200, []string{page(2, beta)}, "not complete"},
		"more than counted":  {200, []string{page(0, beta)}, "not complete"},
		"one twice":          {200, []string{page(2, beta, beta)}, "not complete"},
		"number changes": {200, []string{
			encode(t, page100(101, archived[:100]...)), encode(t, page100(102, archived[100:]...)),
		}, "not complete"},
		"entry is null":    {200, []string{page(1, beta, "null")}, "not complete"},
		"no ID":            {200, []string{page(1, beta, `{"full_name":"octo/x","private":true,"archived":false,"disabled":false}`)}, "not complete"},
		"ID is 0":          {200, []string{page(1, beta, `{"id":0,"full_name":"octo/x","private":true,"archived":false,"disabled":false}`)}, "not complete"},
		"no name":          {200, []string{page(1, beta, `{"id":3,"private":true,"archived":false,"disabled":false}`)}, "not complete"},
		"bad name":         {200, []string{page(1, beta, `{"id":3,"full_name":"octo/../x","private":true,"archived":false,"disabled":false}`)}, "not complete"},
		"no visibility":    {200, []string{page(1, beta, `{"id":3,"full_name":"octo/x","archived":false,"disabled":false}`)}, "not complete"},
		"archived or not":  {200, []string{page(1, beta, `{"id":3,"full_name":"octo/x","private":true,"disabled":false}`)}, "not complete"},
		"disabled or not":  {200, []string{page(1, beta, `{"id":3,"full_name":"octo/x","private":true,"archived":false}`)}, "not complete"},
		"flag is not bool": {200, []string{page(1, strings.Replace(beta, "true", `"yes"`, 1))}, "unexpected answer"},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newFake(t)
				f.install(1, "octo/alpha", 1)
				f.install(2, "octo/beta", 2)
				f.answer = func(request string, r *http.Request) (*http.Response, error) {
					if request != "list repositories" || time.Since(f.began) < 30*time.Second {
						return nil, nil
					}
					page, _ := strconv.Atoi(r.FormValue("page"))
					return response(tt.status, tt.pages[page-1]), nil
				}
				stop := f.run(f.provider(f.discovering()))
				f.after(10*time.Minute + 30*time.Second)
				f.wantEvents([]string{"session", "demand octo/alpha", "octo/x"},
					f.eventsWith("0s open session in id/1", "0s demand octo/alpha#1 small 1", "0s open session in id/2")...)
				if !strings.Contains(f.log.String(), tt.warning) {
					t.Errorf("no warning with %q:\n%s", tt.warning, &f.log)
				}
				if got := strings.Count(f.log.String(), "not complete"); got > 1 {
					t.Errorf("%d warnings that the list is not complete, want one", got)
				}
				stop()
			})
		})
	}
}

// eventsWith returns those of some events that happened, in their order.
func (f *fakeGitHub) eventsWith(events ...string) []string {
	var got []string
	for _, event := range f.allEvents() {
		if slices.Contains(events, event) {
			got = append(got, event)
		}
	}
	if len(got) != len(events) {
		f.t.Errorf("events = %q, want all of %q", got, events)
	}
	return got
}

// What an incomplete list has is still true.
func TestIncompleteList(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFake(t)
		alpha := f.install(1, "octo/alpha", 1)
		beta := f.install(2, "octo/beta", 2)
		gamma := &fakeRepository{id: 3, name: "octo/gamma", visibility: "private", archived: true}
		f.answer = func(request string, _ *http.Request) (*http.Response, error) {
			if request != "list repositories" {
				return nil, nil
			}
			total, found := 0, []*fakeRepository(nil)
			switch int(time.Since(f.began).Minutes()) {
			case 1, 3, 4:
				total, found = 1, []*fakeRepository{beta} // Complete.
			case 2:
				total, found = 9, []*fakeRepository{alpha, beta, gamma}
			default:
				return nil, nil
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			body, err := json.Marshal(page100(total, found...))
			return response(http.StatusOK, string(body)), err
		}
		f.edit(func() { f.installed = append(f.installed, gamma) })
		defer f.run(f.provider(f.discovering()))()
		f.after(30 * time.Second)
		f.edit(func() { gamma.archived = false })
		f.after(4*time.Minute + 30*time.Second)
		// The list after 2 minutes had both, so the first one without them is at 3.
		f.wantEvents([]string{"session in id/1"}, "0s open session in id/1", "4m0s close session in id/1")
		f.wantEvents([]string{"session in id/3"}, "2m0s open session in id/3", "4m0s close session in id/3")
	})
}

const testRunner = "onejob-1"

// small returns a queue of the runner set in the default configuration.
func small(name string) jobs.Queue { return jobs.Queue{RunnerSet: "small", Name: name} }

// wantRemove asks to remove a runner. An error has to be about want.
func (f *fakeGitHub) wantRemove(p *Provider, queue, name string, removed bool, want string) {
	f.t.Helper()
	got, err := p.RemoveRunner(f.t.Context(), small(queue), name)
	if got != removed || (err == nil) != (want == "") || err != nil && !strings.Contains(err.Error(), want) {
		f.t.Errorf("%s, %s: RemoveRunner = %t, %v, want %t and an error with %q", queue, name, got, err, removed, want)
	}
}

func (f *fakeGitHub) register(p *Provider, queue, name string) {
	f.t.Helper()
	if _, err := p.NewRunner(f.t.Context(), small(queue), name); err != nil {
		f.t.Errorf("%s, %s: NewRunner = %v", queue, name, err)
	}
}

// wantNoRunner checks that a queue gets no runner, without a request.
func (f *fakeGitHub) wantNoRunner(p *Provider, queue string) {
	f.t.Helper()
	f.silent(func() {
		if _, err := p.NewRunner(f.t.Context(), small(queue), "new"); err == nil {
			f.t.Errorf("%s: there is a new runner", queue)
		}
	})
}

// silent checks that a call sends no request.
func (f *fakeGitHub) silent(call func()) {
	f.t.Helper()
	synctest.Wait()
	before := len(f.allEvents())
	call()
	if got := f.allEvents()[before:]; len(got) > 0 {
		f.t.Errorf("requests = %q, want none", got)
	}
}

// After a restart, the pool can ask about runners before the repositories are
// known. The name of the queue can be forged.
func TestRemoveRunnerBeforeTheFirstList(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFake(t)
		f.install(1, "octo/alpha", 0)
		f.addRunnerIn("id/1", testRunner, f.scaleSets[0].id, false)
		f.addRunnerIn("id/1", "other", f.scaleSets[0].id, false)
		f.answer = func(request string, _ *http.Request) (*http.Response, error) {
			if request == "list repositories" {
				time.Sleep(10 * time.Second)
			}
			return nil, nil
		}
		forged := []string{
			"octo/alpha#0", "octo/alpha#01", "octo/alpha#+1", "octo/alpha#1x", "octo/alpha# 1",
			"octo/alpha#", "octo/alpha#1#", "octo/alpha", "octo/alpha#999", "1", "",
		}
		p := f.provider(f.discovering())
		wantUnknown := func() {
			t.Helper()
			f.wantNoRunner(p, "octo/alpha#1")
			f.silent(func() {
				for _, queue := range append(forged, "octo/alpha#1") {
					f.wantRemove(p, queue, testRunner, false, "not known yet")
				}
			})
		}
		wantUnknown()
		defer f.run(p)()
		f.after(5 * time.Second)
		wantUnknown()
		f.after(11 * time.Second)
		for _, queue := range append(forged, "anything#1") {
			f.wantNoRunner(p, queue)
		}
		f.silent(func() {
			for _, queue := range forged {
				f.wantRemove(p, queue, testRunner, false, "not configured")
			}
			if _, err := p.RemoveRunner(t.Context(), jobs.Queue{RunnerSet: "other", Name: "octo/alpha#1"}, testRunner); err == nil {
				t.Error("there is no error for an unknown runner set")
			}
		})
		f.wantRemove(p, "octo/alpha#1", testRunner, true, "")
		// Only the ID counts.
		f.wantRemove(p, "anything#1", "other", true, "")
	})
}

// The runners of a repository that is not served anymore still hold machines.
func TestRemoveRunnerNotServed(t *testing.T) {
	for name, change := range map[string]func(f *fakeGitHub, r *fakeRepository){
		"archived": func(_ *fakeGitHub, r *fakeRepository) { r.archived = true },
		"public":   func(_ *fakeGitHub, r *fakeRepository) { r.visibility = "public" },
		"gone": func(f *fakeGitHub, _ *fakeRepository) {
			// The client of the queue still has its token.
			f.installed = f.installed[1:]
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newFake(t)
				alpha := f.install(1, "octo/alpha", 0)
				f.install(2, "octo/beta", 0)
				f.addRunnerIn("id/1", "waiting", f.scaleSets[0].id, false)
				f.addRunnerIn("id/1", "busy", f.scaleSets[0].id, true)
				p := f.provider(f.discovering())
				defer f.run(p)()
				f.after(30 * time.Second)
				f.edit(func() { change(f, alpha) })
				f.after(150 * time.Second)
				if got := f.lastDemand()["octo/alpha#1"]; got != "0" ||
					!strings.Contains(f.log.String(), `msg="not serving a repository anymore" repository=octo/alpha`) {
					t.Fatalf("octo/alpha is still served, its demand is %s", got)
				}
				f.wantRemove(p, "octo/alpha#1", "waiting", true, "")
				f.wantRemove(p, "octo/alpha#1", "busy", false, "")
				f.wantNoRunner(p, "octo/alpha#1")
			})
		})
	}
}

// If another repository were asked about a runner, it would not know it. That looks
// like proof that it is gone, and the pool would delete a machine with a job.
func TestRunnersOfRenamedRepository(t *testing.T) {
	for name, tt := range map[string]struct{ reused, restart bool }{
		"renamed":                     {},
		"renamed, restart":            {restart: true},
		"renamed and reused":          {reused: true},
		"renamed and reused, restart": {reused: true, restart: true},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newFake(t)
				alpha := f.install(1, "octo/alpha", 0)
				p := f.provider(f.discovering())
				stop := f.run(p)
				f.after(30 * time.Second)
				f.register(p, "octo/alpha#1", "waiting")
				f.register(p, "octo/alpha#1", "busy")
				f.setBusy("busy")
				f.edit(func() { alpha.name = "Octo/Beta" })
				var other *fakeRepository
				if tt.reused {
					other = f.install(2, "octo/alpha", 0)
				}
				f.after(90 * time.Second)
				if tt.restart {
					stop()
					p = f.provider(f.discovering())
					stop = f.run(p)
					synctest.Wait()
				}
				defer func() { stop() }()

				f.wantRemove(p, "octo/alpha#1", "waiting", true, "")
				// Asking again must not change the answer.
				for range 2 {
					f.wantRemove(p, "octo/alpha#1", "busy", false, "")
				}
				f.wantNoRunner(p, "octo/alpha#1")
				f.register(p, "octo/beta#1", "new")
				if tt.reused {
					f.register(p, "octo/alpha#2", "newer")
					f.wantRemove(p, "octo/alpha#2", "newer", true, "")
				}

				// And back to the first name.
				f.edit(func() {
					alpha.name = "octo/alpha"
					if tt.reused {
						other.name = "octo/gamma"
					}
				})
				f.after(170 * time.Second)
				f.wantRemove(p, "octo/alpha#1", "busy", false, "")
				f.wantRemove(p, "octo/beta#1", "new", true, "")
				f.wantNoRunner(p, "octo/beta#1")
				f.register(p, "octo/alpha#1", "newest")
			})
		})
	}
}

// The client of the queue needs a new token and only knows the old name.
func TestNameMovesBeforeTheNextList(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFake(t)
		alpha := f.install(1, "octo/alpha", 0)
		p := f.provider(f.discovering())
		defer f.run(p)()
		f.after(30 * time.Second)
		f.register(p, "octo/alpha#1", "busy")
		f.setBusy("busy")

		f.after(time.Hour + 30*time.Second)
		f.edit(func() { alpha.name = "octo/old" })
		f.install(2, "octo/alpha", 0)
		if _, err := p.NewRunner(t.Context(), small("octo/alpha#1"), "new"); err == nil ||
			!strings.Contains(err.Error(), "HTTP 404") {
			t.Errorf("NewRunner: error = %v, want one with the status 404", err)
		}
		f.wantRemove(p, "octo/alpha#1", "busy", false, "HTTP 404")
		if len(f.runners) != 1 {
			t.Errorf("runners = %+v, want only the busy one", f.runners)
		}

		f.after(time.Hour + 90*time.Second)
		f.wantRemove(p, "octo/alpha#1", "busy", false, "")
	})
}

// The pool asks about each machine every 10 seconds for hours.
func TestRequestsForGoneRepository(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFake(t)
		f.install(1, "octo/alpha", 0)
		p := f.provider(f.discovering())
		defer f.run(p)()
		f.after(30 * time.Second)
		f.uninstall(1)
		f.install(2, "octo/alpha", 0)
		f.after(time.Hour + 5*time.Second)
		for range 20 {
			for _, name := range []string{"a", "b"} {
				f.wantRemove(p, "octo/alpha#1", name, false, "cannot look up the runner")
			}
			time.Sleep(10 * time.Second)
		}
		f.wantEvents([]string{"token for id/1", "get runner"},
			"0s token for id/1",
			"1h0m5s token for id/1", "1h1m5s token for id/1", "1h2m5s token for id/1", "1h3m5s token for id/1",
		)
	})
}

// GitHub limits the requests per minute, and each queue needs some to start.
func TestStartsArePaced(t *testing.T) {
	for _, discover := range []string{"", "octo"} {
		t.Run(strconv.Quote(discover), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newFake(t)
				cfg := f.config()
				cfg.Discover, cfg.Repositories = discover, nil
				cfg.RunnerSets["large"] = RunnerSet{}
				for id := range 20 {
					name := "octo/r" + strconv.Itoa(id+1)
					cfg.Repositories = append(cfg.Repositories, name)
					f.install(id+1, name, 0)
				}
				failed := false
				f.answer = func(request string, _ *http.Request) (*http.Response, error) {
					f.mu.Lock()
					defer f.mu.Unlock()
					if request == "poll" && !failed {
						failed = true
						return response(http.StatusBadRequest, ""), nil
					}
					return nil, nil
				}
				stop := f.run(f.provider(cfg))
				f.after(2 * time.Minute)
				var got []string
				for _, event := range f.allEvents() {
					if when, what, _ := strings.Cut(event, " "); strings.HasPrefix(what, "open session") {
						got = append(got, when)
					}
				}
				want := slices.Repeat([]string{"0s"}, 10)
				want = append(want, "1s") // The one that failed does not wait for its turn.
				for i := range 30 {
					want = append(want, (time.Duration(i+1) * 3 * time.Second).String())
				}
				if !slices.Equal(got, want) {
					t.Errorf("sessions opened after %q, want %q", got, want)
				}
				stop()
			})
		})
	}
}

func TestRetryList(t *testing.T) {
	for name, tt := range map[string]struct {
		request string
		status  int
		body    string
		headers []string
		want    time.Duration // until the next attempt
	}{
		"429":                      {"list repositories", 429, "", []string{"Retry-After", "120"}, 2 * time.Minute},
		"429 for the token":        {"get token", 429, "", []string{"Retry-After", "120"}, 2 * time.Minute},
		"429 without a time":       {"list repositories", 429, "", nil, time.Minute},
		"403 with a time":          {"list repositories", 403, "", []string{"Retry-After", "90"}, 90 * time.Second},
		"403 at the primary limit": {"list repositories", 403, "", []string{"X-RateLimit-Remaining", "0", "X-RateLimit-Reset", "reset"}, 5 * time.Minute},
		"403 at the second limit":  {"list repositories", 403, `{"message":"You have exceeded a Secondary Rate limit."}`, nil, time.Minute},
		"very long":                {"list repositories", 429, "", []string{"Retry-After", "86400"}, time.Hour},
		"time is not valid":        {"list repositories", 429, "", []string{"Retry-After", "-5"}, time.Minute},
		"other 403":                {"list repositories", 403, `{"message":"no"}`, []string{"X-RateLimit-Remaining", "7", "X-RateLimit-Reset", "reset"}, time.Second},
		"401 for the token":        {"get token", 401, "", nil, time.Second},
		"502":                      {"list repositories", 502, "", nil, time.Second},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newFake(t)
				f.install(1, "octo/alpha", 0)
				headers := slices.Clone(tt.headers)
				if i := slices.Index(headers, "reset"); i >= 0 {
					headers[i] = strconv.FormatInt(f.began.Add(5*time.Minute).Unix(), 10)
				}
				f.answer = func(request string, _ *http.Request) (*http.Response, error) {
					if request == tt.request && time.Since(f.began) == 0 {
						return response(tt.status, tt.body, headers...), nil
					}
					return nil, nil
				}
				stop := f.run(f.provider(f.discovering()))
				f.after(tt.want + time.Second/2)
				f.wantEvents([]string{"demand"}, tt.want.String()+" demand octo/alpha#1 small 0")
				// Nobody can change something about a limit or a server error.
				advice := tt.want == time.Second && tt.status < 500
				if strings.Contains(f.log.String(), "check the client ID and the private key") != advice {
					t.Errorf("the log has the wrong advice:\n%s", &f.log)
				}
				stop()
			})
		})
	}
}

// The delay does not grow beyond one minute, unlike that of a refused queue, and
// starts over after a success.
func TestListKeepsFailing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFake(t)
		f.install(1, "octo/alpha", 0)
		f.answer = func(request string, _ *http.Request) (*http.Response, error) {
			since := time.Since(f.began)
			if request == "list repositories" && since != 183*time.Second && since < 5*time.Minute {
				return response(http.StatusNotFound, ""), nil
			}
			return nil, nil
		}
		defer f.run(f.provider(f.discovering()))()
		f.after(4*time.Minute + 10*time.Second)
		var want []string
		for _, at := range []string{"0s", "1s", "3s", "7s", "15s", "31s", "1m3s", "2m3s", "3m3s", "4m3s", "4m4s", "4m6s", "4m10s"} {
			want = append(want, at+" list repositories page=1")
		}
		f.wantEvents([]string{"list repositories"}, want...)
	})
}

func TestListHidesCredentials(t *testing.T) {
	// The fake looks for credentials in the whole log.
	malformed := `{"id":x` + strings.Repeat(" ", 4096) + `,"token":"` + canary + `"}`
	for name, tt := range map[string]struct {
		request string
		status  int
		body    string
		want    string
	}{
		"malformed lookup": {"get installation", http.StatusOK, malformed, "cannot get a token to list the repositories: HTTP 404"},
		"malformed token":  {"get token", http.StatusCreated, malformed, "cannot get a token to list the repositories: unexpected answer"},
		"no token":         {"get token", http.StatusCreated, `{"other":"` + canary + `"}`, "cannot get a token to list the repositories: unexpected answer"},
		"malformed page":   {"list repositories", http.StatusOK, malformed, "cannot list the repositories: unexpected answer"},
		"refused token":    {"get token", http.StatusUnauthorized, malformed, "cannot get a token to list the repositories: HTTP 401, check the client ID and the private key"},
		"refused page":     {"list repositories", http.StatusForbidden, malformed, "cannot list the repositories: HTTP 403"},
		"bad repository": {
			"list repositories", http.StatusOK,
			`{"total_count":1,"repositories":[{"id":1,"full_name":"octo/` + canary + `?","private":true,"archived":false,"disabled":false}]}`,
			"not complete",
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newFake(t)
				f.install(1, "octo/alpha", 0)
				f.answer = func(request string, _ *http.Request) (*http.Response, error) {
					if request == tt.request {
						return response(tt.status, tt.body), nil
					}
					return nil, nil
				}
				stop := f.run(f.provider(f.discovering()))
				f.after(0)
				stop()
				if !strings.Contains(f.log.String(), tt.want) {
					t.Errorf("log has no %q:\n%s", tt.want, &f.log)
				}
			})
		})
	}
}

func TestStopWhileDiscovering(t *testing.T) {
	for name, hang := range map[string]string{
		"token hangs":              "get token",
		"list hangs":               "list repositories",
		"workers wait for a start": "",
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newFake(t)
				for id := range 40 {
					f.install(id+1, "octo/r"+strconv.Itoa(id+1), 0)
				}
				f.answer = func(request string, r *http.Request) (*http.Response, error) {
					if request == hang {
						<-r.Context().Done()
						return nil, r.Context().Err()
					}
					return nil, nil
				}
				stop := f.run(f.provider(f.discovering()))
				f.after(5 * time.Second)
				stop()
				if got := time.Since(f.began); got != 5*time.Second {
					t.Errorf("Run returned %s after it was told to", got-5*time.Second)
				}
			})
		})
	}
}

// The pool deletes machines when a demand falls, so it must not do that when onejob
// stops.
func TestStopWhileSessionCloses(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFake(t)
		alpha := f.install(1, "octo/alpha", 1)
		f.answer = func(request string, r *http.Request) (*http.Response, error) {
			if request == "close session" {
				<-r.Context().Done()
				return nil, r.Context().Err()
			}
			return nil, nil
		}
		stop := f.run(f.provider(f.discovering()))
		f.after(30 * time.Second)
		f.edit(func() { alpha.archived = true })
		f.after(62 * time.Second)
		stop()
		f.wantEvents([]string{"demand", "close session"},
			"0s demand octo/alpha#1 small 1", "1m0s close session in id/1")
		if got := time.Since(f.began); got != time.Minute+closeTimeout {
			t.Errorf("Run returned after %s, want %s", got, time.Minute+closeTimeout)
		}
	})
}
