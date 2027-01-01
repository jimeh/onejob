package github

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/jimeh/onejob/internal/jobs"
)

// canary is a part of every credential, so that a test can look for it.
const canary = "canary"

// testKey is the key that most tests use, and newKey is the one that replaces it.
var testKey, newKey = sync.OnceValue(makeKey), sync.OnceValue(makeKey)

func makeKey() string {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		panic(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{
		Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key),
	}))
}

// fakeGitHub answers the requests of the library without a network. It is also
// the pool, so that events has the order of everything that happened.
type fakeGitHub struct {
	t   *testing.T
	mux *http.ServeMux
	// names has the name of a request by the pattern of its route.
	names map[string]string
	began time.Time
	log   logBuffer

	mu     sync.Mutex
	events []string
	// answer replaces the answer of the fake, unless it returns nil and no error.
	// It is called without the lock.
	answer func(request string, r *http.Request) (*http.Response, error)
	// installations has the ID of the installation on each account.
	installations map[string]int
	// groups has the IDs of the runner groups of the organization besides the default
	// one. Public repositories can use publicGroup.
	groups      map[string]int
	publicGroup int
	// installed are the repositories of the installation. If there is none, every
	// name works, and is also the home of what is in the repository.
	installed []*fakeRepository
	scaleSets []*fakeScaleSet
	runners   []fakeRunner
	lastID    int
	capacity  int
	// discovers is true if the provider asks for the repositories.
	discovers bool
	// organized is true if the provider serves an organization.
	organized bool
	// mixed is true if an update changed one of these, so that questions about runners can
	// be about something else.
	mixed bool
	// keys has the key that each App must use, by client ID. Without it, every key works.
	keys map[string]string
	// changed is closed when there is a new message.
	changed chan struct{}
}

// logBuffer can be read while the provider goes on.
type logBuffer struct {
	mu   sync.Mutex
	text bytes.Buffer
}

func (b *logBuffer) Write(line []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.text.Write(line)
}

func (b *logBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.text.String()
}

type fakeRepository struct {
	id   int
	name string
	// listed has the names that the provider saw in a list, in lower case.
	listed     []string
	visibility string
	archived   bool
	disabled   bool
}

// home is where the scale sets and runners of a repository are. It stays the same
// when the name of the repository changes.
func (r *fakeRepository) home() string { return "id/" + strconv.Itoa(r.id) }

type fakeScaleSet struct {
	id               int
	repository, name string
	group            int
	settings         string
	assigned         int // the demand that a new session reports, or -1 for none
	session          string
	messages         []fakeMessage
}

type fakeMessage struct {
	MessageID   int             `json:"messageId"`
	MessageType string          `json:"messageType"`
	Body        string          `json:"body"`
	Statistics  *map[string]int `json:"statistics"`
}

type fakeRunner struct {
	ID         int    `json:"id"`
	Name       string `json:"name"`
	ScaleSet   int    `json:"runnerScaleSetId"`
	repository string
	busy       bool
}

func newFake(t *testing.T) *fakeGitHub {
	t.Helper()
	f := &fakeGitHub{
		t: t, mux: http.NewServeMux(), names: map[string]string{},
		began: time.Now(), changed: make(chan struct{}),
		installations: map[string]int{"octo": 12},
	}
	const (
		service   = "service.example/{owner}/{name}/_apis/"
		scaleSets = service + "runtime/runnerscalesets"
		agents    = service + "distributedtask/pools/0/agents"
		queue     = "queue.example/{owner}/{name}/{set}"
	)
	for _, route := range []struct {
		name, pattern string
		handler       http.HandlerFunc
	}{
		{"get installation", "GET api.github.com/repos/{account}/{name}/installation", f.getInstallation},
		{"get installation", "GET api.github.com/repositories/{id}/installation", f.getInstallation},
		{"get installation", "GET api.github.com/users/{account}/installation", f.getInstallation},
		{"get installation", "GET api.github.com/orgs/{account}/installation", f.getInstallation},
		{"get token", "POST api.github.com/app/installations/{installation}/access_tokens", f.getToken},
		{"list repositories", "GET api.github.com/installation/repositories", f.listRepositories},
		{"get registration", "POST api.github.com/repos/{owner}/{name}/actions/runners/registration-token", f.getRegistration},
		{"get registration", "POST api.github.com/orgs/{name}/actions/runners/registration-token", f.getRegistration},
		{"check group", "GET api.github.com/orgs/{account}/actions/runner-groups/{group}", f.checkGroup},
		{"get connection", "POST api.github.com/actions/runner-registration", f.getConnection},
		{"get group", "GET " + service + "runtime/runnergroups/{$}", f.getGroup},
		{"get scale set", "GET " + scaleSets, f.getScaleSet},
		{"create scale set", "POST " + scaleSets, f.createScaleSet},
		{"open session", "POST " + scaleSets + "/{set}/sessions", f.openSession},
		{"close session", "DELETE " + scaleSets + "/{set}/sessions/{session}", f.closeSession},
		{"acquire", "POST " + scaleSets + "/{set}/acquirejobs", f.acquire},
		{"register runner", "POST " + scaleSets + "/{set}/generatejitconfig", f.registerRunner},
		{"get runner", "GET " + agents, f.getRunner},
		{"remove runner", "DELETE " + agents + "/{runner}", f.removeRunner},
		{"poll", "GET " + queue, f.poll},
		{"acknowledge", "DELETE " + queue + "/{message}", f.acknowledge},
	} {
		f.names[route.pattern] = route.name
		f.mux.HandleFunc(route.pattern, route.handler)
	}
	t.Cleanup(func() {
		if strings.Contains(f.log.String(), canary) {
			t.Errorf("the log has a credential:\n%s", &f.log)
		}
	})
	return f
}

// config has one repository and one runner set.
func (f *fakeGitHub) config() Config {
	return Config{
		ClientID:     "client",
		PrivateKey:   testKey(),
		Repositories: []string{"octo/alpha"},
		RunnerSets:   map[string]RunnerSet{"small": {}},
		Logger:       slog.New(slog.NewTextHandler(&f.log, nil)),
	}
}

func (f *fakeGitHub) provider(cfg Config) *Provider {
	f.t.Helper()
	f.discovers, f.organized = cfg.Discover != "", cfg.Organization != ""
	p, err := newProvider(cfg, &http.Client{Transport: f})
	if err != nil {
		f.t.Fatal(err)
	}
	return p
}

// update gives the provider another config.
func (f *fakeGitHub) update(p *Provider, cfg Config) {
	f.t.Helper()
	synctest.Wait() // Requests for the old config must not meet the new one.
	discovers, organized := f.discovers, f.organized
	next := f.provider(cfg)
	if f.discovers != discovers || f.organized != organized {
		f.mixed = true
	}
	p.Update(next)
}

// run calls Run until stop is called.
func (f *fakeGitHub) run(p *Provider) (stop func()) {
	ctx, cancel := context.WithCancel(f.t.Context())
	result := make(chan error, 1)
	go func() { result <- p.Run(ctx, f) }()
	return func() {
		f.t.Helper()
		cancel()
		if err := <-result; !errors.Is(err, context.Canceled) {
			f.t.Errorf("Run: error = %v, want %v", err, context.Canceled)
		}
	}
}

// addScaleSet creates the scale set of the default configuration.
func (f *fakeGitHub) addScaleSet(name string) *fakeScaleSet {
	return f.addScaleSetIn("octo/alpha", name)
}

func (f *fakeGitHub) addScaleSetIn(home, name string) *fakeScaleSet {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastID++
	s := &fakeScaleSet{id: f.lastID, repository: home, name: name, group: defaultGroup}
	f.scaleSets = append(f.scaleSets, s)
	return s
}

func (f *fakeGitHub) addRunner(name string, scaleSet int, busy bool) {
	f.addRunnerIn("octo/alpha", name, scaleSet, busy)
}

func (f *fakeGitHub) addRunnerIn(home, name string, scaleSet int, busy bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastID++
	f.runners = append(f.runners, fakeRunner{f.lastID, name, scaleSet, home, busy})
}

// send adds a message to a scale set. A demand of -1 leaves out the statistics.
func (f *fakeGitHub) send(s *fakeScaleSet, demand int, body string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastID++
	s.messages = append(s.messages, fakeMessage{
		f.lastID, "RunnerScaleSetJobMessages", body, statistics(demand),
	})
	close(f.changed)
	f.changed = make(chan struct{})
}

func statistics(demand int) *map[string]int {
	if demand < 0 {
		return nil
	}
	// The other numbers must not be mistaken for the demand.
	return &map[string]int{"totalAssignedJobs": demand, "totalRunningJobs": 70, "totalAvailableJobs": 80}
}

func (f *fakeGitHub) SetDemand(q jobs.Queue, n int) {
	f.record(fmt.Sprintf("demand %s %s %d", q.Name, q.RunnerSet, n))
}

func (f *fakeGitHub) Capacity(jobs.Queue) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.capacity
}

func (f *fakeGitHub) record(event string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.events = append(f.events, time.Since(f.began).String()+" "+event)
}

// wantEvents compares the events that contain one of the words.
func (f *fakeGitHub) wantEvents(words []string, want ...string) {
	f.t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	var got []string
	for _, event := range f.events {
		if slices.ContainsFunc(words, func(word string) bool { return strings.Contains(event, word) }) {
			got = append(got, event)
		}
	}
	if !slices.Equal(got, want) {
		f.t.Errorf("events:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// RoundTrip implements http.RoundTripper.
func (f *fakeGitHub) RoundTrip(r *http.Request) (*http.Response, error) {
	if err := r.Context().Err(); err != nil {
		return nil, err
	}
	in := r.Clone(r.Context())
	in.Host = r.URL.Host
	if in.Body == nil {
		in.Body = http.NoBody
	}
	defer in.Body.Close() //nolint:errcheck // it is in memory

	_, pattern := f.mux.Handler(in)
	name := f.names[pattern]
	if name == "" {
		f.t.Errorf("unexpected request %s %s", r.Method, r.URL)
	}
	event := name
	f.mu.Lock()
	installed := f.installed != nil
	f.mu.Unlock()
	switch {
	case name == "get installation":
		event += " " + strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/"), "/installation")
	case name == "poll":
		event += " capacity=" + r.Header.Get("X-ScaleSetMaxCapacity")
	case name == "list repositories":
		event += " page=" + r.FormValue("page")
	case installed && name == "get registration":
		event += " " + strings.Join(strings.Split(r.URL.Path, "/")[2:4], "/")
	case installed && r.URL.Host == "service.example":
		event += " in " + strings.Join(strings.Split(r.URL.Path, "/")[1:3], "/")
	}
	f.record(event)
	if name == "get installation" {
		f.wantJWT(r) // This is here because most tests replace the answer.
	}
	if f.answer != nil {
		if response, err := f.answer(name, r); response != nil || err != nil {
			return response, err
		}
	}
	out := httptest.NewRecorder()
	f.mux.ServeHTTP(out, in)
	if err := r.Context().Err(); err != nil {
		return nil, err
	}
	return out.Result(), nil
}

// response is an answer for fakeGitHub.answer. Headers are pairs.
func response(status int, body string, headers ...string) *http.Response {
	w := httptest.NewRecorder()
	for i := 0; i < len(headers); i += 2 {
		w.Header().Set(headers[i], headers[i+1])
	}
	w.WriteHeader(status)
	_, _ = io.WriteString(w, body)
	return w.Result()
}

func exception(name string) string {
	return `{"typeName":"GitHub.DistributedTask.WebApi.` + name + `, GitHub","message":"` + canary + `"}`
}

func reply(w http.ResponseWriter, status int, value any) {
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func list[T any](found []T) map[string]any {
	return map[string]any{"count": len(found), "value": found}
}

// repositoryOf returns the home of the organization if there is no owner.
func repositoryOf(r *http.Request) string {
	owner := r.PathValue("owner")
	if owner == "" {
		owner = "orgs"
	}
	return strings.ToLower(owner + "/" + r.PathValue("name"))
}

const (
	// metadataToken is a token that can only read metadata.
	metadataToken = canary + "-metadata"
	// groupToken is a token that can only read what belongs to self-hosted runners.
	groupToken = canary + "-runners"
	// organizationHome is where the scale sets and runners of the organization are.
	organizationHome = "orgs/octo"
)

func (f *fakeGitHub) wantJWT(r *http.Request) {
	if jwt := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "); strings.Count(jwt, ".") != 2 {
		f.t.Errorf("the request %s has no JWT", r.URL.Path)
	}
}

// refusesKey reports whether the request has a JWT with another key than the one of its
// App, after an answer that says so.
func (f *fakeGitHub) refusesKey(w http.ResponseWriter, r *http.Request) bool {
	f.mu.Lock()
	keys := maps.Clone(f.keys)
	f.mu.Unlock()
	if keys == nil {
		return false
	}
	_, err := jwt.Parse(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "), func(t *jwt.Token) (any, error) {
		client, err := t.Claims.GetIssuer()
		if err != nil {
			return nil, err
		}
		key, err := jwt.ParseRSAPrivateKeyFromPEM([]byte(keys[client]))
		if err != nil {
			return nil, err
		}
		return &key.PublicKey, nil
	})
	if err != nil {
		reply(w, http.StatusUnauthorized, map[string]string{"message": canary})
	}
	return err != nil
}

// setInstallation changes the installation on octo. Without an ID there is none.
func (f *fakeGitHub) setInstallation(id int) {
	f.edit(func() { f.installations["octo"] = id })
}

func (f *fakeGitHub) getInstallation(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("User-Agent") != "onejob" || r.Header.Get("Accept") != "application/vnd.github+json" {
		f.t.Errorf("headers of the lookup = %v", r.Header)
	}
	if f.refusesKey(w, r) {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	id := f.installations[strings.ToLower(r.PathValue("account"))]
	if id == 0 {
		reply(w, http.StatusNotFound, map[string]string{"message": canary})
		return
	}
	// The configuration can have another spelling.
	reply(w, http.StatusOK, installation(id, strings.ToUpper(r.PathValue("account"))))
}

func installation(id int, login string) map[string]any {
	return map[string]any{"id": id, "account": map[string]string{"login": login}}
}

// getToken returns a token for the whole installation or for one repository, whose
// home is then a part of it.
func (f *fakeGitHub) getToken(w http.ResponseWriter, r *http.Request) {
	f.wantJWT(r)
	if f.refusesKey(w, r) {
		return
	}
	account := ""
	f.edit(func() {
		for name, id := range f.installations {
			if id > 0 && strconv.Itoa(id) == r.PathValue("installation") {
				account = name
			}
		}
	})
	if account == "" {
		reply(w, http.StatusNotFound, map[string]string{"message": canary})
		return
	}
	body, _ := io.ReadAll(r.Body)
	if r.ContentLength != int64(len(body)) {
		f.t.Errorf("Content-Length = %d, want %d", r.ContentLength, len(body))
	}
	token := canary + "-" + account
	switch {
	case f.organized && string(body) == `{"permissions":{"organization_self_hosted_runners":"read"}}`:
		token = groupToken
	case f.discovers && string(body) == `{"permissions":{"metadata":"read"}}`:
		token = metadataToken + "-" + account
	case f.mixed && len(body) == 0:
	case f.discovers || f.mixed:
		var id int
		if _, err := fmt.Sscanf(string(body), `{"repository_ids":[%d]}`, &id); err != nil ||
			string(body) != fmt.Sprintf(`{"repository_ids":[%d]}`, id) {
			f.t.Errorf("request for a token = %q, want one for a single repository", body)
		}
		home := (&fakeRepository{id: id}).home()
		f.record("token for " + home)
		if f.installedAs(func(r *fakeRepository) bool { return r.id == id }) == nil {
			reply(w, http.StatusUnprocessableEntity, map[string]string{"message": canary})
			return
		}
		token = canary + "-" + home
	case len(body) > 0:
		f.t.Errorf("request for a token = %q, want nothing", body)
	}
	reply(w, http.StatusCreated, map[string]string{"token": token})
}

func (f *fakeGitHub) listRepositories(w http.ResponseWriter, r *http.Request) {
	account, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "+metadataToken+"-")
	if !ok {
		f.t.Error("the token for the repositories can do more than read metadata")
	}
	if got := r.FormValue("per_page"); got != "100" {
		f.t.Errorf("per_page = %s, want 100", got)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	var installed []*fakeRepository
	for _, r := range f.installed {
		if owner, _, _ := strings.Cut(r.name, "/"); strings.EqualFold(owner, account) {
			installed = append(installed, r)
		}
	}
	page, _ := strconv.Atoi(r.FormValue("page"))
	from := min(100*(page-1), len(installed))
	reply(w, http.StatusOK, page100(len(installed), installed[from:min(from+100, len(installed))]...))
}

// page100 is one page of the list of repositories.
func page100(total int, repositories ...*fakeRepository) map[string]any {
	entries := []map[string]any{}
	for _, r := range repositories {
		r.listed = append(r.listed, strings.ToLower(r.name))
		entries = append(entries, map[string]any{
			"id": r.id, "full_name": r.name, "private": r.visibility != "public",
			"visibility": r.visibility, "archived": r.archived, "disabled": r.disabled,
		})
	}
	return map[string]any{"total_count": total, "repositories": entries}
}

// installedAs returns nil if no repository of the installation matches.
func (f *fakeGitHub) installedAs(match func(*fakeRepository) bool) *fakeRepository {
	f.mu.Lock()
	defer f.mu.Unlock()
	if i := slices.IndexFunc(f.installed, match); i >= 0 {
		return f.installed[i]
	}
	return nil
}

// homeOf returns nothing if no repository has the name now.
func (f *fakeGitHub) homeOf(name string) string {
	if !strings.Contains(name, "/") {
		return "orgs/" + name
	}
	f.mu.Lock()
	everyName := f.installed == nil || strings.HasPrefix(name, "orgs/")
	f.mu.Unlock()
	if everyName {
		return name
	}
	r := f.installedAs(func(r *fakeRepository) bool { return strings.EqualFold(r.name, name) })
	if r == nil {
		return ""
	}
	return r.home()
}

func (f *fakeGitHub) getRegistration(w http.ResponseWriter, r *http.Request) {
	home := f.homeOf(repositoryOf(r))
	_, own, _ := strings.Cut(r.Header.Get("Authorization"), canary+"-")
	owner, _, _ := strings.Cut(repositoryOf(r), "/")
	allowed := home != "" && (own == owner || "orgs/"+own == home)
	if f.discovers && !f.mixed || strings.HasPrefix(own, "id/") {
		allowed = own == home
		// The name can belong to another repository now, but the provider must have
		// seen it as the name of this one.
		if f.installedAs(func(of *fakeRepository) bool {
			return of.home() == own && slices.Contains(of.listed, repositoryOf(r))
		}) == nil {
			f.t.Errorf("a client for %s has a token for %s", repositoryOf(r), own)
		}
	}
	if !allowed {
		reply(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
		return
	}
	reply(w, http.StatusCreated, map[string]string{"token": canary})
}

func (f *fakeGitHub) getConnection(w http.ResponseWriter, r *http.Request) {
	var body struct{ URL string }
	_ = json.NewDecoder(r.Body).Decode(&body)
	repository := f.homeOf(strings.TrimPrefix(body.URL, "https://github.com/"))
	encode := base64.RawURLEncoding.EncodeToString
	token := encode([]byte(`{"alg":"HS256"}`)) + "." +
		encode(fmt.Appendf(nil, `{"exp":%d}`, time.Now().Add(time.Hour).Unix())) + "." + canary
	reply(w, http.StatusOK, map[string]string{"url": "https://service.example/" + repository, "token": token})
}

func (f *fakeGitHub) getGroup(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	found := []map[string]any{}
	if id := f.groups[r.FormValue("groupName")]; id != 0 {
		found = append(found, map[string]any{"id": id, "name": r.FormValue("groupName")})
	}
	reply(w, http.StatusOK, list(found))
}

func (f *fakeGitHub) checkGroup(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer "+groupToken {
		f.t.Error("the token for the runner group can do more than read it")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	reply(w, http.StatusOK, map[string]any{
		"allows_public_repositories": strconv.Itoa(f.publicGroup) == r.PathValue("group"),
	})
}

func (f *fakeGitHub) getScaleSet(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	found := []map[string]any{}
	for _, s := range f.scaleSets {
		if s.repository == repositoryOf(r) && s.name == r.FormValue("name") && r.FormValue("runnerGroupId") == strconv.Itoa(s.group) {
			found = append(found, map[string]any{"id": s.id, "name": s.name})
		}
	}
	reply(w, http.StatusOK, list(found))
}

func (f *fakeGitHub) createScaleSet(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name          string
		RunnerGroupID int
		RunnerSetting json.RawMessage
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastID++
	f.scaleSets = append(f.scaleSets, &fakeScaleSet{
		id: f.lastID, repository: repositoryOf(r), name: body.Name, group: body.RunnerGroupID,
		settings: fmt.Sprintf("group %d, %s", body.RunnerGroupID, body.RunnerSetting),
	})
	reply(w, http.StatusOK, map[string]any{"id": f.lastID, "name": body.Name})
}

// scaleSet needs the lock. It returns nil if there is none, after an answer.
func (f *fakeGitHub) scaleSet(w http.ResponseWriter, r *http.Request) *fakeScaleSet {
	for _, s := range f.scaleSets {
		if strconv.Itoa(s.id) == r.PathValue("set") && s.repository == repositoryOf(r) {
			return s
		}
	}
	w.WriteHeader(http.StatusNotFound)
	return nil
}

func (f *fakeGitHub) openSession(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s := f.scaleSet(w, r)
	if s == nil {
		return
	}
	if s.session != "" {
		w.WriteHeader(http.StatusConflict)
		_, _ = io.WriteString(w, exception("RunnerScaleSetSessionConflictException"))
		return
	}
	f.lastID++
	s.session = fmt.Sprintf("00000000-0000-0000-0000-%012d", f.lastID)
	reply(w, http.StatusOK, map[string]any{
		"sessionId":               s.session,
		"messageQueueUrl":         fmt.Sprintf("https://queue.example/%s/%d?sig=%s", s.repository, s.id, canary),
		"messageQueueAccessToken": canary,
		"statistics":              statistics(s.assigned),
	})
}

func (f *fakeGitHub) closeSession(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if s := f.scaleSet(w, r); s != nil && s.session == r.PathValue("session") {
		s.session = ""
		w.WriteHeader(http.StatusNoContent)
	}
}

func (f *fakeGitHub) acquire(w http.ResponseWriter, r *http.Request) {
	var ids []int64
	_ = json.NewDecoder(r.Body).Decode(&ids)
	f.record(fmt.Sprint("acquired ", ids))
	reply(w, http.StatusOK, list(ids))
}

func (f *fakeGitHub) poll(w http.ResponseWriter, r *http.Request) {
	nothing := time.After(50 * time.Second)
	last, _ := strconv.Atoi(r.FormValue("lastMessageId"))
	for {
		f.mu.Lock()
		s := f.scaleSet(w, r)
		if s == nil {
			f.mu.Unlock()
			return
		}
		for _, m := range s.messages {
			if m.MessageID > last {
				f.mu.Unlock()
				reply(w, http.StatusOK, m)
				return
			}
		}
		changed := f.changed
		f.mu.Unlock()
		select {
		case <-changed:
		case <-nothing:
			w.WriteHeader(http.StatusAccepted)
			return
		case <-r.Context().Done():
			return
		}
	}
}

func (f *fakeGitHub) acknowledge(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s := f.scaleSet(w, r)
	if s == nil {
		return
	}
	s.messages = slices.DeleteFunc(s.messages, func(m fakeMessage) bool {
		return strconv.Itoa(m.MessageID) == r.PathValue("message")
	})
	w.WriteHeader(http.StatusNoContent)
}

// jitConfig is the configuration of a runner of that ID.
func jitConfig(id int) string {
	return base64.StdEncoding.EncodeToString(fmt.Appendf(nil, "%s %d", canary, id))
}

func (f *fakeGitHub) registerRunner(w http.ResponseWriter, r *http.Request) {
	var body struct{ Name, WorkFolder string }
	_ = json.NewDecoder(r.Body).Decode(&body)
	f.mu.Lock()
	defer f.mu.Unlock()
	s := f.scaleSet(w, r)
	if s == nil {
		return
	}
	if slices.ContainsFunc(f.runners, func(r fakeRunner) bool {
		return r.Name == body.Name && r.repository == s.repository
	}) {
		w.WriteHeader(http.StatusConflict)
		_, _ = io.WriteString(w, exception("AgentExistsException"))
		return
	}
	if body.WorkFolder != "_work" {
		f.t.Errorf("work folder = %q", body.WorkFolder)
	}
	f.lastID++
	f.runners = append(f.runners, fakeRunner{f.lastID, body.Name, s.id, s.repository, false})
	reply(w, http.StatusOK, map[string]string{"encodedJITConfig": jitConfig(f.lastID)})
}

func (f *fakeGitHub) getRunner(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	found := []fakeRunner{}
	for _, runner := range f.runners {
		if runner.Name == r.FormValue("agentName") && runner.repository == repositoryOf(r) {
			found = append(found, runner)
		}
	}
	reply(w, http.StatusOK, list(found))
}

func (f *fakeGitHub) removeRunner(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i, runner := range f.runners {
		if strconv.Itoa(runner.ID) != r.PathValue("runner") || runner.repository != repositoryOf(r) {
			continue
		}
		if runner.busy {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, exception("JobStillRunningException"))
			return
		}
		f.runners = slices.Delete(f.runners, i, i+1)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	w.WriteHeader(http.StatusNotFound)
	_, _ = io.WriteString(w, exception("AgentNotFoundException"))
}
