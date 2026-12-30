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
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jimeh/onejob/internal/jobs"
)

// canary is a part of every credential, so that a test can look for it.
const canary = "canary"

var testKey = sync.OnceValue(func() string {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		panic(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{
		Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key),
	}))
})

// fakeGitHub answers the requests of the library without a network. It is also
// the pool, so that events has the order of everything that happened.
type fakeGitHub struct {
	t   *testing.T
	mux *http.ServeMux
	// names has the name of a request by the pattern of its route.
	names map[string]string
	began time.Time
	log   bytes.Buffer

	mu     sync.Mutex
	events []string
	// answer replaces the answer of the fake, unless it returns nil and no error.
	// It is called without the lock.
	answer    func(request string, r *http.Request) (*http.Response, error)
	scaleSets []*fakeScaleSet
	runners   []fakeRunner
	lastID    int
	capacity  int
	// changed is closed when there is a new message.
	changed chan struct{}
}

type fakeScaleSet struct {
	id               int
	repository, name string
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
		{"get token", "POST api.github.com/app/installations/1/access_tokens", f.getToken},
		{"get registration", "POST api.github.com/repos/{owner}/{name}/actions/runners/registration-token", f.getToken},
		{"get connection", "POST api.github.com/actions/runner-registration", f.getConnection},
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
		ClientID:       "client",
		InstallationID: 1,
		PrivateKey:     testKey(),
		Repositories:   []string{"octo/alpha"},
		RunnerSets:     map[string]RunnerSet{"small": {}},
		Logger:         slog.New(slog.NewTextHandler(&f.log, nil)),
	}
}

func (f *fakeGitHub) provider(cfg Config) *Provider {
	f.t.Helper()
	p, err := newProvider(cfg, &http.Client{Transport: f})
	if err != nil {
		f.t.Fatal(err)
	}
	return p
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
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastID++
	s := &fakeScaleSet{id: f.lastID, repository: "octo/alpha", name: name}
	f.scaleSets = append(f.scaleSets, s)
	return s
}

func (f *fakeGitHub) addRunner(name string, scaleSet int, busy bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastID++
	f.runners = append(f.runners, fakeRunner{f.lastID, name, scaleSet, "octo/alpha", busy})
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
	if name == "poll" {
		event += " capacity=" + r.Header.Get("X-ScaleSetMaxCapacity")
	}
	f.record(event)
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

func repositoryOf(r *http.Request) string {
	return strings.ToLower(r.PathValue("owner") + "/" + r.PathValue("name"))
}

func (f *fakeGitHub) getToken(w http.ResponseWriter, _ *http.Request) {
	reply(w, http.StatusCreated, map[string]string{"token": canary})
}

func (f *fakeGitHub) getConnection(w http.ResponseWriter, r *http.Request) {
	var body struct{ URL string }
	_ = json.NewDecoder(r.Body).Decode(&body)
	repository := strings.TrimPrefix(body.URL, "https://github.com/")
	encode := base64.RawURLEncoding.EncodeToString
	token := encode([]byte(`{"alg":"HS256"}`)) + "." +
		encode(fmt.Appendf(nil, `{"exp":%d}`, time.Now().Add(time.Hour).Unix())) + "." + canary
	reply(w, http.StatusOK, map[string]string{"url": "https://service.example/" + repository, "token": token})
}

func (f *fakeGitHub) getScaleSet(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	found := []map[string]any{}
	for _, s := range f.scaleSets {
		if s.repository == repositoryOf(r) && s.name == r.FormValue("name") && r.FormValue("runnerGroupId") == "1" {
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
		id: f.lastID, repository: repositoryOf(r), name: body.Name,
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
	if slices.ContainsFunc(f.runners, func(r fakeRunner) bool { return r.Name == body.Name }) {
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
		if strconv.Itoa(runner.ID) != r.PathValue("runner") {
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
