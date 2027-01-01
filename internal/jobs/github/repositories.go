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
// or was served, or that the installation has access to, or an organization with a group.
// A repository stays the same scope when its name changes. A scope has all that is needed
// to ask about its runners, whatever the provider serves now.
type scope struct {
	id       int64  // at GitHub, or 0 if it is only known from the configuration
	name     string // of its queues
	fullName string // as GitHub or the configuration spells it
	served   bool
	// missing is how many complete lists in a row did not have it.
	missing int
	// public and inactive are what the last list said that had it.
	public, inactive bool
	// organization and group are only set for an organization, and the group can be empty.
	organization, group string
	lookup              lookup
	app                 *app
	// queues has those that were needed so far, by runner set.
	queues map[string]*queue
}

// lookup is how the installation of the App is found that has a scope.
type lookup struct {
	path  string // what has it at api.github.com
	login string // the account that it must belong to
}

// gone is how many complete lists in a row must lack a repository until it is not served
// anymore.
const gone = 2

// repositoryKey is the key of a repository that GitHub listed. The name of an account can
// be a number too, but has no such sign.
func repositoryKey(id string) string { return "#" + id }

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
	if _, id, ok := strings.CutLast(queue, "#"); ok {
		return p.scopes[repositoryKey(id)]
	}
	return p.scopes[queue]
}

// serve decides which scopes are served with the current settings. Those use the current
// App, and the others keep the one that they had. It needs the lock.
func (p *Provider) serve() {
	before := len(p.serving)
	p.serving = nil
	for _, s := range p.scopes {
		switch {
		case s.id != 0:
			s.served = s.missing < gone && !s.inactive &&
				(!s.public || p.discoverPublic || p.listed[strings.ToLower(s.fullName)])
		case p.organization != "":
			s.served = s.name == organizationQueueName(p.organization, p.group)
		default:
			s.served = p.discover == "" && p.listed[s.name]
		}
		if s.served && s.app != p.app {
			s.app = p.app
			s.queues = nil // Their clients have the old one.
		}
		if s.served {
			p.serving = append(p.serving, s)
		}
	}
	if before == 0 {
		p.expectAnswer()
	}
}

// accountLookup finds the installation that has all repositories of an account. It
// works for an organization too.
func accountLookup(account string) lookup {
	return lookup{"/users/" + account, account}
}

// newAPI returns a client for an installation. The body is the one of its requests for a
// token, or empty.
func (p *Provider) newAPI(l lookup, a *app, body string) api {
	client := p.newClient()
	client.Transport = apiAnswers{&installationFinder{
		RoundTripper: client.Transport, path: l.path + "/installation", login: l.login, body: body,
	}}
	return api{client: client, jwt: a}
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
	a := p.newAPI(s.lookup, s.app, body)
	client, err := scaleset.NewClientWithJWTProvider(scaleset.ClientWithJWTProviderConfig{
		GitHubConfigURL: "https://github.com/" + s.fullName,
		InstallationID:  placeholderInstallation,
		SystemInfo:      scaleset.SystemInfo{System: "onejob"},
	}, s.app, scaleset.WithHTTPClient(a.client))
	if err != nil {
		return nil, errors.New("github: cannot create a client for the queue")
	}
	if s.queues == nil {
		s.queues = map[string]*queue{}
	}
	s.queues[set] = &queue{
		id:           jobs.Queue{RunnerSet: set, Name: s.name},
		organization: s.organization,
		group:        s.group,
		app:          s.app,
		client:       client,
		api:          a,
		log:          p.log.With("queue", s.name, "runner_set", set),
	}
	return s.queues[set], nil
}

// servedQueue returns a queue that can get new runners, and the image for them.
func (p *Provider) servedQueue(id jobs.Queue) (*queue, string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	s, image := p.find(id.Name), p.images[id.RunnerSet]
	if image == "" || s == nil || !s.served || s.name != id.Name {
		return nil, "", errors.New("github: this queue is not configured or not served")
	}
	q, err := p.queue(s, id.RunnerSet)
	return q, image, err
}

// queueOfRunner returns the queue to ask about a runner. The repository or organization
// does not have to be served anymore, and a repository can have another name now.
func (p *Provider) queueOfRunner(id jobs.Queue) (*queue, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.offered[id.RunnerSet] {
		return nil, errors.New("github: this runner set is not configured")
	}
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
	for _, s := range p.serving {
		served[s.name] = s.fullName
	}
	return served
}

// servedQueues returns the queues that need a worker.
func (p *Provider) servedQueues() map[jobs.Queue]*queue {
	p.mu.Lock()
	defer p.mu.Unlock()
	queues := map[jobs.Queue]*queue{}
	for _, s := range p.serving {
		for set := range p.images {
			q, err := p.queue(s, set)
			if err != nil {
				p.log.Error("cannot serve a queue", "queue", s.name, "runner_set", set, "error", err)
				continue
			}
			queues[q.id] = q
		}
	}
	return queues
}

// discovery keeps the repositories of an account up to date. Only the goroutine of Run
// uses it.
type discovery struct {
	*Provider
	// current are the settings of the provider, unless the context of run is canceled.
	current settings
	api     api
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

// run reads the list again and again until ctx is canceled. It calls update after each.
func (d *discovery) run(ctx context.Context, update func()) {
	var failures backoff
	for ctx.Err() == nil {
		l, err := d.list(ctx)
		if ctx.Err() != nil {
			return
		}
		delay := d.current.interval
		if err != nil {
			delay = failures.next(err)
			d.noteListFailure(ctx, err)
			d.log.Warn("cannot get the repositories from GitHub", "error", err, "delay", delay)
		} else {
			failures = 0
			if !d.apply(ctx, l) {
				return
			}
			update()
		}
		sleepUntil(ctx, time.Now().Add(delay))
	}
}

// apply changes the repositories to what a list says. A repository is only gone
// if two complete lists in a row do not have it. When the repositories change
// between two pages, one can move to a page that was read before.
//
// It does nothing and returns false if ctx is canceled, because the list can be about
// another account then.
func (d *discovery) apply(ctx context.Context, l listing) bool {
	d.mu.Lock()
	if ctx.Err() != nil {
		d.mu.Unlock()
		return false
	}
	before := d.served()
	for id, f := range l.repositories {
		key := repositoryKey(strconv.FormatInt(id, 10))
		r := d.scopes[key]
		if r == nil {
			r = &scope{id: id, lookup: accountLookup(d.discover), app: d.app}
			d.scopes[key] = r
		}
		if name := queueName(f.fullName, id); r.name != name {
			r.name = name
			r.lookup = accountLookup(d.discover) // It can have moved to another account.
			r.queues = nil                       // Their clients have the old name.
		}
		r.fullName = f.fullName
		r.missing, r.public, r.inactive = 0, !f.private, f.inactive
	}
	if l.complete {
		for _, r := range d.scopes {
			if _, ok := l.repositories[r.id]; !ok {
				r.missing++
			}
		}
	}
	d.serve()
	d.loaded = true
	d.listFailing, d.listFailure = time.Time{}, ""
	after := d.served()
	d.mu.Unlock()
	d.report(l, before, after)
	return true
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

	queues := len(after) * len(d.current.images)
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
	for name := range d.current.listed {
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
