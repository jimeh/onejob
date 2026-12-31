package github

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/actions/scaleset"

	"github.com/jimeh/onejob/internal/jobs"
)

const (
	// discoverInterval is the time between two requests for the repositories.
	discoverInterval = time.Minute
	// pageSize is the largest one that GitHub allows.
	pageSize = 100
	// keepRunner is how long a runner is remembered after the last question about
	// it. The default lifetime of a machine is half as long.
	keepRunner = 24 * time.Hour
)

// repository is one that is or was served, or that the installation has access to.
// It stays the same one when its name changes.
type repository struct {
	name     string // in lower case, as in the name of a queue
	fullName string // as GitHub or the configuration spells it
	served   bool
	// missing is true if the last complete list did not have it.
	missing bool
	// queues has those that were needed so far, by runner set.
	queues map[string]*queue
}

// runner is what the provider knows about a runner that may exist.
type runner struct {
	repository *repository
	seen       time.Time
}

// queue returns a queue of a repository under its current name. It needs the lock.
func (p *Provider) queue(r *repository, set string) (*queue, error) {
	if q := r.queues[set]; q != nil {
		return q, nil
	}
	client, err := scaleset.NewClientWithJWTProvider(scaleset.ClientWithJWTProviderConfig{
		GitHubConfigURL: "https://github.com/" + r.fullName,
		InstallationID:  p.installationID,
		SystemInfo:      scaleset.SystemInfo{System: "onejob"},
	}, p.jwt, scaleset.WithHTTPClient(p.newClient()))
	if err != nil {
		return nil, errors.New("github: cannot create a client for the repository")
	}
	if r.queues == nil {
		r.queues = map[string]*queue{}
	}
	r.queues[set] = &queue{
		id:     jobs.Queue{RunnerSet: set, Name: r.name},
		client: client,
		log:    p.log.With("queue", r.name, "runner_set", set),
	}
	return r.queues[set], nil
}

// servedQueue returns a queue that can get new runners, and its repository.
func (p *Provider) servedQueue(id jobs.Queue) (*repository, *queue, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	r := p.names[id.Name]
	if p.images[id.RunnerSet] == "" || r == nil || !r.served || r.name != id.Name {
		return nil, nil, errors.New("github: this queue is not configured or not served")
	}
	q, err := p.queue(r, id.RunnerSet)
	return r, q, err
}

// queueOfRunner returns the queue to ask about a runner. The repository does not
// have to be served anymore. The name in id can be forged, so it is only used to
// find a repository that GitHub or the configuration named.
func (p *Provider) queueOfRunner(id jobs.Queue, name string) (*queue, error) {
	if p.images[id.RunnerSet] == "" {
		return nil, errors.New("github: this runner set is not configured")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	r := p.runners[name].repository
	if r == nil {
		r = p.names[id.Name]
	}
	switch {
	case r == nil && !p.loaded:
		return nil, errors.New("github: the repositories are not known yet")
	case r == nil:
		return nil, errors.New("github: this queue is not configured")
	}
	// The name can move to another repository before the next attempt.
	p.remember(name, r)
	if p.names[r.name] != r {
		return nil, errors.New("github: another repository has the name of the one that the runner belongs to")
	}
	return p.queue(r, id.RunnerSet)
}

// remember records the repository of a runner. It needs the lock.
func (p *Provider) remember(name string, r *repository) {
	now := time.Now()
	if _, ok := p.runners[name]; !ok {
		// Most machines stop after their job, and then nobody asks about the runner.
		maps.DeleteFunc(p.runners, func(_ string, old runner) bool {
			return now.Sub(old.seen) > keepRunner
		})
	}
	p.runners[name] = runner{repository: r, seen: now}
}

// served returns the repositories that are served, by name. It needs the lock.
func (p *Provider) served() map[string]*repository {
	served := map[string]*repository{}
	for name, r := range p.names {
		if r.served && r.name == name {
			served[name] = r
		}
	}
	return served
}

func (p *Provider) servedQueues() map[jobs.Queue]*repository {
	p.mu.Lock()
	defer p.mu.Unlock()
	queues := map[jobs.Queue]*repository{}
	for name, r := range p.served() {
		for set := range p.images {
			queues[jobs.Queue{RunnerSet: set, Name: name}] = r
		}
	}
	return queues
}

// allowsPublic decides whether a public repository is served.
func (p *Provider) allowsPublic(name string) bool {
	return p.discover == DiscoverAll || p.listed[name]
}

// discovery keeps the repositories up to date. Only the goroutine of Run uses it.
type discovery struct {
	*Provider
	client       scaleset.HTTPClient
	repositories map[int64]*repository // by the ID at GitHub
	// absent has the names in the configuration that the last complete list did not
	// have.
	absent map[string]bool
	// incomplete is true if the last list was not complete.
	incomplete bool
	numbers    numbers
}

// numbers counts repositories. Those that are not active are archived or disabled,
// and only active ones count as public.
type numbers struct{ served, public, inactive int }

// found is a repository in the list of GitHub.
type found struct {
	fullName          string
	private, inactive bool
}

func (r found) name() string { return strings.ToLower(r.fullName) }

// listing is the answer of GitHub to one request cycle.
type listing struct {
	repositories map[int64]found
	// complete is false if the list may lack a repository.
	complete bool
}

func (d *discovery) run(ctx context.Context, w *workers) {
	var failures backoff
	for ctx.Err() == nil {
		l, err := d.list(ctx)
		if ctx.Err() != nil {
			return
		}
		delay := discoverInterval
		if err != nil {
			delay = failures.next(err)
			d.log.Warn("cannot get the repositories from GitHub", "error", err, "delay", delay)
		} else {
			failures = 0
			d.apply(l)
			w.update(ctx)
		}
		sleepUntil(ctx, time.Now().Add(delay))
	}
}

// apply changes the repositories to what a list says. A repository is only gone
// if two complete lists in a row do not have it. When the repositories change
// between two pages, one can move to a page that was read before.
func (d *discovery) apply(l listing) {
	d.mu.Lock()
	before := d.served()
	for id, f := range l.repositories {
		r := d.repositories[id]
		if r == nil {
			r = &repository{}
			d.repositories[id] = r
		}
		name := f.name()
		if r.name != name {
			r.name = name
			r.queues = nil // Their clients have the old name.
		}
		r.fullName = f.fullName
		r.missing = false
		r.served = !f.inactive && (f.private || d.allowsPublic(name))
		// This list has only one repository of this name. If the other one is in it
		// too, that sets what it is now.
		if other := d.names[name]; other != nil && other != r && other.name == name {
			other.served = false
		}
		d.names[name] = r
	}
	if l.complete {
		for id, r := range d.repositories {
			if _, ok := l.repositories[id]; ok {
				continue
			}
			if r.missing {
				r.served = false
			}
			r.missing = true
		}
	}
	d.loaded = true
	after := d.served()
	d.mu.Unlock()
	d.report(l, before, after)
}

// report logs what a list changed.
func (d *discovery) report(l listing, before, after map[string]*repository) {
	for name, r := range before {
		if after[name] != r {
			d.log.Info("not serving a repository anymore", "repository", name)
		}
	}
	for name, r := range after {
		if before[name] != r {
			d.log.Info("serving a repository", "repository", name)
		}
	}
	if !l.complete && !d.incomplete {
		d.log.Warn("the list of repositories from GitHub is not complete, " +
			"so none counts as missing until it is")
	}
	d.incomplete = !l.complete

	names := map[string]bool{}
	n := numbers{served: len(after)}
	for _, f := range l.repositories {
		names[f.name()] = true
		switch {
		case f.inactive:
			n.inactive++
		case !f.private:
			n.public++
		}
	}
	for name := range d.listed {
		switch {
		case names[name]:
			delete(d.absent, name)
		case l.complete && !d.absent[name]:
			d.absent[name] = true
			d.log.Warn("the GitHub App has no access to a repository of the configuration, "+
				"or it has another name now", "repository", name)
		}
	}
	if l.complete && n != d.numbers {
		d.numbers = n
		d.log.Info("the repositories of the installation changed", "served", n.served,
			"public", n.public, "archived_or_disabled", n.inactive)
	}
}

// list gets all repositories that the installation has access to. It asks for a
// new token each time, which is one more request but nothing to keep.
func (d *discovery) list(ctx context.Context) (listing, error) {
	const what = "list the repositories"
	token, err := call(ctx, callTimeout, "get a token to "+what, d.token)
	if err != nil {
		return listing{}, err
	}

	l := listing{repositories: map[int64]found{}, complete: true}
	ids := map[string]int64{}
	total := 0
	for page := 1; page == 1 || (page-1)*pageSize < total; page++ {
		p, err := call(ctx, callTimeout, what, func(ctx context.Context) (repositoryPage, error) {
			return d.page(ctx, token, page)
		})
		if err != nil {
			return listing{}, err
		}
		if page == 1 {
			total = *p.TotalCount
		}
		if *p.TotalCount != total {
			l.complete = false
		}
		for _, r := range *p.Repositories {
			if r.ID == nil || *r.ID <= 0 || r.FullName == nil || !validRepository(*r.FullName) ||
				r.Private == nil || r.Archived == nil || r.Disabled == nil {
				l.complete = false
				continue
			}
			f := found{fullName: *r.FullName, private: *r.Private, inactive: *r.Archived || *r.Disabled}
			if id, ok := ids[f.name()]; ok && id != *r.ID {
				return listing{}, errors.New("github: cannot " + what + ": two of them have the same name")
			}
			ids[f.name()] = *r.ID
			l.repositories[*r.ID] = f
		}
	}
	if len(l.repositories) != total {
		l.complete = false
	}
	return l, nil
}

// token returns a token of the installation that can only read what every App can.
func (d *discovery) token(ctx context.Context) (string, error) {
	appToken, err := d.jwt.Token(ctx)
	if err != nil {
		return "", err
	}
	var answer struct{ Token string }
	err = d.request(ctx, http.MethodPost, fmt.Sprintf("/app/installations/%d/access_tokens", d.installationID),
		appToken, `{"permissions":{"metadata":"read"}}`, http.StatusCreated, &answer)
	if err == nil && answer.Token == "" {
		err = errors.New("there is no token")
	}
	return answer.Token, err
}

// repositoryPage has pointers to tell what is missing from what is empty.
type repositoryPage struct {
	TotalCount   *int `json:"total_count"`
	Repositories *[]struct {
		ID       *int64
		FullName *string `json:"full_name"`
		Private  *bool
		Archived *bool
		Disabled *bool
	}
}

func (d *discovery) page(ctx context.Context, token string, page int) (repositoryPage, error) {
	var p repositoryPage
	err := d.request(ctx, http.MethodGet,
		fmt.Sprintf("/installation/repositories?per_page=%d&page=%d", pageSize, page),
		token, "", http.StatusOK, &p)
	if err == nil && (p.TotalCount == nil || p.Repositories == nil) {
		err = errors.New("the page is not valid")
	}
	return p, err
}

// request sends a request to the API of GitHub and decodes the answer. The library
// has nothing for this. Errors can contain credentials, so this needs call.
func (d *discovery) request(
	ctx context.Context, method, path, token, body string, status int, answer any,
) error {
	r, err := http.NewRequestWithContext(ctx, method, "https://api.github.com"+path, strings.NewReader(body))
	if err != nil {
		return err
	}
	r.Header.Set("Accept", "application/vnd.github+json")
	r.Header.Set("Authorization", "Bearer "+token)
	r.Header.Set("User-Agent", "onejob")
	response, err := d.client.Do(r)
	if err != nil {
		return err
	}
	defer response.Body.Close() //nolint:errcheck // there is nothing left to do with it
	if response.StatusCode != status {
		return refusal(response)
	}
	return json.NewDecoder(response.Body).Decode(answer)
}

// refusal returns the error for an answer with another status than expected. It
// recognizes rate limits like the library does.
func refusal(r *http.Response) error {
	after, spent := r.Header.Get("Retry-After"), r.Header.Get("X-RateLimit-Remaining") == "0"
	switch r.StatusCode {
	case http.StatusTooManyRequests:
	case http.StatusForbidden:
		body, _ := io.ReadAll(io.LimitReader(r.Body, 64<<10))
		if after == "" && !spent && !bytes.Contains(bytes.ToLower(body), []byte("secondary rate")) {
			return statusError(r.StatusCode)
		}
	default:
		return statusError(r.StatusCode)
	}
	limit := &scaleset.RateLimitError{StatusCode: r.StatusCode}
	if seconds, err := strconv.ParseUint(after, 10, 31); err == nil {
		limit.RetryAfter = time.Duration(seconds) * time.Second
	} else if reset, err := strconv.ParseInt(r.Header.Get("X-RateLimit-Reset"), 10, 64); err == nil && spent {
		limit.RetryAfter = max(0, time.Until(time.Unix(reset, 0)))
	}
	return limit
}
