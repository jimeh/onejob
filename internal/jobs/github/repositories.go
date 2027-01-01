package github

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/actions/scaleset"

	"github.com/jimeh/onejob/internal/jobs"
)

const (
	// pageSize is the largest one that GitHub allows.
	pageSize = 100
	// manyQueues is how many queues can get new tokens at once without reaching a
	// limit of GitHub. All of them do after an outage.
	manyQueues = 60
)

// scope is what the runners of a queue are registered for. It is a repository that is
// or was served, or that the installation has access to, or the only organization. A
// repository stays the same scope when its name changes.
type scope struct {
	id       int64  // at GitHub, or 0 without Discover, because it is not known
	name     string // of its queues
	fullName string // as GitHub or the configuration spells it
	served   bool
	// missing is true if the last complete list did not have it.
	missing bool
	// queues has those that were needed so far, by runner set.
	queues map[string]*queue
}

// queueName returns the name of the queues of a repository. The name of a
// repository can move to another one, so the ID after it decides. The rest is for
// people who read the logs.
func queueName(fullName string, id int64) string {
	return strings.ToLower(fullName) + "#" + strconv.FormatInt(id, 10)
}

// organizationQueueName returns the name of the queues of an organization. Another
// group has other scale sets, so its queues must not be mistaken for the same ones.
// The name has no slash, unlike that of a repository.
func organizationQueueName(organization, group string) string {
	name := strings.ToLower(organization)
	if group != "" {
		name += "@" + url.PathEscape(strings.ToLower(group))
	}
	return name
}

// find returns the scope of a queue, or nil if there is none. The name can be
// forged, so it is only compared with what GitHub or the configuration named. It
// needs the lock.
func (p *Provider) find(queue string) *scope {
	if p.discover == "" {
		return p.scopes[queue]
	}
	_, id, _ := strings.CutLast(queue, "#")
	return p.scopes[id]
}

// newAPI returns a client for the installation that has a scope. With Discover, all
// repositories have the same one. The body is the one of its requests for a token, or
// empty.
func (p *Provider) newAPI(fullName, body string) api {
	finder := &installationFinder{body: body}
	switch {
	case p.organization != "":
		finder.path, finder.login = "/orgs/"+p.organization, p.organization
	case p.discover != "":
		// This works for an organization too.
		finder.path, finder.login = "/users/"+p.discover, p.discover
	default:
		finder.path = "/repos/" + fullName
		finder.login, _, _ = strings.Cut(fullName, "/")
	}
	finder.path += "/installation"
	client := p.newClient()
	finder.RoundTripper = client.Transport
	client.Transport = apiAnswers{finder}
	return api{client: client, jwt: p.jwt}
}

// queue returns a queue of a scope under its current name. It needs the lock.
func (p *Provider) queue(s *scope, set string) (*queue, error) {
	if q := s.queues[set]; q != nil {
		return q, nil
	}
	body := ""
	if s.id != 0 {
		// The library only knows the name of the repository. If that moves to another
		// one, GitHub refuses the requests instead of answering for the wrong one.
		body = fmt.Sprintf(`{"repository_ids":[%d]}`, s.id)
	}
	a := p.newAPI(s.fullName, body)
	client, err := scaleset.NewClientWithJWTProvider(scaleset.ClientWithJWTProviderConfig{
		GitHubConfigURL: "https://github.com/" + s.fullName,
		InstallationID:  placeholderInstallation,
		SystemInfo:      scaleset.SystemInfo{System: "onejob"},
	}, p.jwt, scaleset.WithHTTPClient(a.client))
	if err != nil {
		return nil, errors.New("github: cannot create a client for the queue")
	}
	if s.queues == nil {
		s.queues = map[string]*queue{}
	}
	s.queues[set] = &queue{
		id:           jobs.Queue{RunnerSet: set, Name: s.name},
		organization: p.organization,
		group:        p.group,
		client:       client,
		api:          a,
		log:          p.log.With("queue", s.name, "runner_set", set),
	}
	return s.queues[set], nil
}

// servedQueue returns a queue that can get new runners.
func (p *Provider) servedQueue(id jobs.Queue) (*queue, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	s := p.find(id.Name)
	if p.images[id.RunnerSet] == "" || s == nil || !s.served || s.name != id.Name {
		return nil, errors.New("github: this queue is not configured or not served")
	}
	return p.queue(s, id.RunnerSet)
}

// queueOfRunner returns the queue to ask about a runner. The repository does not
// have to be served anymore, and can have another name now.
func (p *Provider) queueOfRunner(id jobs.Queue) (*queue, error) {
	if p.images[id.RunnerSet] == "" {
		return nil, errors.New("github: this runner set is not configured")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	s := p.find(id.Name)
	switch {
	case s == nil && !p.loaded:
		return nil, errors.New("github: the repositories are not known yet")
	case s == nil:
		return nil, errors.New("github: this queue is not configured")
	}
	return p.queue(s, id.RunnerSet)
}

// served returns the scopes that are served, by the name of their queues. It needs
// the lock.
func (p *Provider) served() map[string]string {
	served := map[string]string{}
	for _, s := range p.scopes {
		if s.served {
			served[s.name] = s.fullName
		}
	}
	return served
}

func (p *Provider) servedQueues() map[jobs.Queue]bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	queues := map[jobs.Queue]bool{}
	for name := range p.served() {
		for set := range p.images {
			queues[jobs.Queue{RunnerSet: set, Name: name}] = true
		}
	}
	return queues
}

// allowsPublic decides whether a public repository is served.
func (p *Provider) allowsPublic(name string) bool {
	return p.discoverPublic || p.listed[name]
}

// discovery keeps the repositories up to date. Only the goroutine of Run uses it.
type discovery struct {
	*Provider
	api api
	// absent has the names in the configuration that the last complete list did not
	// have.
	absent map[string]bool
	// incomplete is true if the last list was not complete.
	incomplete bool
	// many is true if the last list led to more than manyQueues.
	many    bool
	numbers numbers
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
		delay := d.interval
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
		key := strconv.FormatInt(id, 10)
		r := d.scopes[key]
		if r == nil {
			r = &scope{id: id}
			d.scopes[key] = r
		}
		if name := queueName(f.fullName, id); r.name != name {
			r.name = name
			r.queues = nil // Their clients have the old name.
		}
		r.fullName = f.fullName
		r.missing = false
		r.served = !f.inactive && (f.private || d.allowsPublic(f.name()))
	}
	if l.complete {
		for _, r := range d.scopes {
			if _, ok := l.repositories[r.id]; ok {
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
func (d *discovery) report(l listing, before, after map[string]string) {
	for queue, repository := range before {
		if after[queue] == "" {
			d.log.Info("not serving a repository anymore", "repository", repository, "queue", queue)
		}
	}
	for queue, repository := range after {
		if before[queue] == "" {
			d.log.Info("serving a repository", "repository", repository, "queue", queue)
		}
	}
	if !l.complete && !d.incomplete {
		d.log.Warn("the list of repositories from GitHub is not complete, " +
			"so none counts as missing until it is")
	}
	d.incomplete = !l.complete

	queues := len(after) * len(d.images)
	if queues > manyQueues && !d.many {
		d.log.Warn("Discover is not well suited for this many repositories, because each "+
			"one has its own sessions with GitHub",
			"repositories", len(after), "queues", queues)
	}
	d.many = queues > manyQueues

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
	token, err := call(ctx, callTimeout, "get a token to "+what, func(ctx context.Context) (string, error) {
		return d.api.token(ctx, `{"metadata":"read"}`) // It can only read what every App can.
	})
	if err != nil {
		return listing{}, err
	}

	l := listing{repositories: map[int64]found{}, complete: true}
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
			l.repositories[*r.ID] = found{
				fullName: *r.FullName, private: *r.Private, inactive: *r.Archived || *r.Disabled,
			}
		}
	}
	if len(l.repositories) != total {
		l.complete = false
	}
	return l, nil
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
	err := d.api.request(ctx, http.MethodGet,
		fmt.Sprintf("/installation/repositories?per_page=%d&page=%d", pageSize, page),
		token, "", http.StatusOK, &p)
	if err == nil && (p.TotalCount == nil || p.Repositories == nil) {
		err = errors.New("the page is not valid")
	}
	return p, err
}
