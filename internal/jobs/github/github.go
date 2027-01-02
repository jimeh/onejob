// Package github runs jobs of GitHub Actions. Each runner set is a runner scale
// set in every repository, or a single one of an organization.
package github

import (
	"context"
	_ "embed"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/actions/scaleset"
	"github.com/golang-jwt/jwt/v5"

	"github.com/jimeh/onejob/internal/jobs"
)

// DefaultImage is the image of the runner if a runner set does not name one.
const DefaultImage = "ghcr.io/jimeh/onejob-actions-runner:latest"

// defaultGroup is the ID of the default group of runners. A repository has no other
// one.
const defaultGroup = 1

//go:embed machine/common.sh
var commonScript string

//go:embed machine/setup.sh
var setupScript string

//go:embed machine/runner.sh
var runnerScript string

// Config is the configuration of a Provider. What it serves is either Repositories,
// Discover or Organization. The installation of the App is found by these names.
type Config struct {
	// ClientID is the client ID of the GitHub App. Its App ID works too.
	ClientID string
	// PrivateKey is the key of the App in the PEM format. It is never logged.
	PrivateKey string
	// Repositories are the names of the repositories, such as "owner/name". With
	// Discover, a name here only makes a difference if the repository is public.
	Repositories []string
	// Discover is the name of an account, or empty. It serves all repositories of that
	// account that the App is installed on, except for public, archived and disabled
	// ones. It is meant for a personal account, and not well suited for many
	// repositories, because each one needs its own scale sets, sessions and
	// connections.
	Discover string
	// DiscoverPublic makes Discover serve public repositories too. Everyone can
	// propose changes to those, and the workflows of such a change may run on a
	// machine.
	DiscoverPublic bool
	// DiscoverInterval is the time between two requests of Discover for the
	// repositories. The default is DefaultDiscoverInterval.
	DiscoverInterval time.Duration
	// Organization is the name of an organization, or empty. It is served as a whole,
	// with one scale set and one session for each runner set. GitHub decides which of
	// its repositories can use them.
	Organization string
	// RunnerGroup is the group of the Organization that has the scale sets. It must
	// exist. The default is the default group.
	RunnerGroup string
	// RunnerSets are offered in every repository or in the Organization, under their
	// names here.
	RunnerSets map[string]RunnerSet
	// Logger is optional.
	Logger *slog.Logger
}

const (
	// DefaultDiscoverInterval is used if a Config has no DiscoverInterval.
	DefaultDiscoverInterval = 90 * time.Second
	// minDiscoverInterval protects the limits of GitHub from a wrong unit.
	minDiscoverInterval = 10 * time.Second
)

// RunnerSet is a kind of runner.
type RunnerSet struct {
	// Image is the image that the runner runs in. The default is DefaultImage.
	Image string
}

// Provider implements jobs.Provider for GitHub Actions. Its settings can change while it
// runs, see Update.
type Provider struct {
	newClient func() *http.Client // one that the caller may change
	log       *slog.Logger
	// started is true once Run was called.
	started atomic.Bool

	// mu guards the rest. No request is made with the lock, and no call to the pool.
	mu sync.Mutex
	settings
	// interrupt tells Run that the settings changed. It is nil before Run was called.
	interrupt context.CancelFunc
	// scopes has all that were known since the start. The key of a repository that
	// GitHub listed is repositoryKey, and that of others is the name of their queues.
	scopes map[string]*scope
	// serving has those that are served.
	serving []*scope
	// reported has the queues whose demand the pool has from a worker. It is not a part of a
	// queue, because the demand stays when the queue gets another App.
	reported map[jobs.Queue]bool
	// answered is when GitHub last opened a session or answered a poll, also for a queue that
	// is not served anymore.
	answered time.Time
	// listFailing is since when the list of repositories cannot be read, and listFailure is
	// why. They are empty if the last attempt succeeded.
	listFailing time.Time
	listFailure string
	// pulled is what the last new machine of each runner set said about its image. It has no
	// runner set that is not in the settings.
	pulled map[string]pulledImage
	// loaded is true once the scopes are known.
	loaded bool
	// apps and offered have the GitHub Apps, by client ID, and the runner sets that were
	// ever in the configuration. Runners of them can still be there.
	apps    map[string]*app
	offered map[string]bool
}

// settings are what a Config says. They are only replaced as a whole, so a copy stays
// valid without the lock.
type settings struct {
	images         map[string]string // by runner set
	discover       string            // the account, or empty
	discoverPublic bool
	interval       time.Duration   // of discover
	listed         map[string]bool // the names in the configuration
	organization   string          // or empty
	group          string          // of the organization, or empty for the default one
	app            *app
}

// queue is a runner set in one scope.
type queue struct {
	id jobs.Queue
	// organization and group are those of the scope.
	organization, group string
	app                 *app
	// client belongs to this queue alone. While one call of a client gets a new
	// token, all others wait for it.
	client *scaleset.Client
	api    api // with the connections of client
	log    *slog.Logger
	// retryAt is when RemoveRunner may ask again after GitHub refused to answer or
	// limited the rate. It is zero if GitHub did not. The lock of the provider guards
	// it, and also the fields below.
	retryAt time.Time
	// refusal is the error of RemoveRunner until then. It is nil if retryAt is zero.
	refusal *callError
	// turn is when the worker of the queue makes its first attempt, which can be in the
	// future. It is zero if the queue has no worker.
	turn time.Time
	// seen is what the worker of the queue saw last.
	seen observation
}

var _ jobs.Provider = (*Provider)(nil)

// New returns a provider for what cfg names. It does not connect to GitHub.
func New(cfg Config) (*Provider, error) { return newProvider(cfg, nil) }

var (
	namePattern = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
	// imagePattern has nothing that is special in the quotes of a script, or that
	// could make the name an option.
	imagePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/:@-]*$`)
)

// newHTTPClient returns the default client of the library, but it also checks its
// connections. Without that, an HTTP/2 connection that died silently gets every
// new request, until the system gives it up after many minutes.
func newHTTPClient() *http.Client {
	transport := scaleset.DefaultTransport()
	transport.HTTP2 = &http.HTTP2Config{
		SendPingTimeout: 30 * time.Second,
		PingTimeout:     15 * time.Second,
	}
	return &http.Client{Transport: transport, Timeout: scaleset.DefaultTimeout}
}

// newProvider gives each queue its own HTTP client, with its own connections, if
// client is nil. So does the request for the repositories.
func newProvider(cfg Config, client *http.Client) (*Provider, error) {
	switch {
	case cfg.ClientID == "":
		return nil, errors.New("github: the client ID is missing")
	case cfg.DiscoverInterval != 0 && cfg.DiscoverInterval < minDiscoverInterval:
		return nil, fmt.Errorf("github: the interval to discover repositories is %s, but must be at least %s",
			cfg.DiscoverInterval, minDiscoverInterval)
	case cfg.Organization != "" && (cfg.Discover != "" || len(cfg.Repositories) > 0):
		return nil, errors.New("github: an organization is served as a whole, " +
			"so there must be no repositories and no account to discover")
	case cfg.Organization == "" && cfg.Discover == "" && len(cfg.Repositories) == 0:
		return nil, errors.New("github: there is no repository, no account to discover and no organization")
	case cfg.Organization != "" && !validAccount(cfg.Organization):
		return nil, fmt.Errorf("github: %q is not the name of an organization", cfg.Organization)
	case cfg.Discover != "" && !validAccount(cfg.Discover):
		return nil, fmt.Errorf("github: %q is not the name of an account", cfg.Discover)
	case cfg.RunnerGroup != "" && cfg.Organization == "":
		return nil, errors.New("github: there is a runner group, but only an organization has those")
	case cfg.RunnerGroup != "" && strings.TrimSpace(cfg.RunnerGroup) == "":
		return nil, errors.New("github: the name of the runner group is empty")
	case len(cfg.RunnerSets) == 0:
		return nil, errors.New("github: there is no runner set")
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}

	if cfg.DiscoverInterval == 0 {
		cfg.DiscoverInterval = DefaultDiscoverInterval
	}

	p := &Provider{
		settings: settings{
			images:         map[string]string{},
			discover:       cfg.Discover,
			discoverPublic: cfg.DiscoverPublic,
			interval:       cfg.DiscoverInterval,
			listed:         map[string]bool{},
			organization:   cfg.Organization,
			group:          cfg.RunnerGroup,
		},
		log:      cfg.Logger,
		scopes:   map[string]*scope{},
		reported: map[jobs.Queue]bool{},
		pulled:   map[string]pulledImage{},
		loaded:   cfg.Discover == "",
		apps:     map[string]*app{},
		offered:  map[string]bool{},
		newClient: func() *http.Client {
			if client == nil {
				return newHTTPClient()
			}
			c := *client
			return &c
		},
	}
	seen := map[string]bool{}
	for name, set := range cfg.RunnerSets {
		if name == "" || strings.ContainsFunc(name, func(r rune) bool {
			return unicode.IsSpace(r) || unicode.IsControl(r)
		}) {
			return nil, fmt.Errorf("github: the name of runner set %q is empty or has white space", name)
		}
		// GitHub ignores the case of these names.
		if seen[strings.ToLower(name)] {
			return nil, fmt.Errorf("github: there are two runner sets with the name %q", name)
		}
		seen[strings.ToLower(name)] = true
		if set.Image == "" {
			set.Image = DefaultImage
		}
		if !imagePattern.MatchString(set.Image) {
			return nil, fmt.Errorf("github: runner set %q: %q is not the name of an image", name, set.Image)
		}
		p.images[name] = set.Image
		p.offered[name] = true
	}

	for _, fullName := range cfg.Repositories {
		if !validRepository(fullName) {
			return nil, fmt.Errorf("github: %q is not a repository, such as owner/name", fullName)
		}
		// Machines record the name of their queue, so a new spelling in the
		// configuration must not change it.
		name := strings.ToLower(fullName)
		if owner, _, _ := strings.Cut(name, "/"); cfg.Discover != "" && owner != strings.ToLower(cfg.Discover) {
			return nil, fmt.Errorf("github: repository %q does not belong to %q, whose repositories are discovered",
				fullName, cfg.Discover)
		}
		if p.listed[name] {
			return nil, fmt.Errorf("github: repository %q is there twice", fullName)
		}
		p.listed[name] = true
		if cfg.Discover == "" {
			owner, _, _ := strings.Cut(fullName, "/")
			p.scopes[name] = &scope{
				name: name, fullName: fullName, lookup: lookup{"/repos/" + fullName, owner},
			}
		}
	}
	if cfg.Organization != "" {
		name := organizationQueueName(cfg.Organization, cfg.RunnerGroup)
		p.scopes[name] = &scope{
			name: name, fullName: cfg.Organization, organization: cfg.Organization, group: cfg.RunnerGroup,
			lookup: lookup{"/orgs/" + cfg.Organization, cfg.Organization},
		}
	}

	key, err := jwt.ParseRSAPrivateKeyFromPEM([]byte(cfg.PrivateKey))
	if err != nil {
		// The error could contain a part of the key.
		return nil, errors.New("github: the private key is not an RSA key in the PEM format")
	}
	p.app = &app{clientID: cfg.ClientID, key: key, changed: make(chan struct{})}
	p.apps[cfg.ClientID] = p.app
	p.serve()
	return p, nil
}

func validRepository(repository string) bool {
	owner, name, _ := strings.Cut(repository, "/")
	return validAccount(owner) && validName(name)
}

func validAccount(account string) bool {
	// The library takes "enterprises/name" for an enterprise.
	return validName(account) && !strings.EqualFold(account, "enterprises")
}

// validName reports whether a name is safe as a part of a path.
func validName(name string) bool {
	return namePattern.MatchString(name) && name != "." && name != ".."
}

// SetupScript implements jobs.Provider.
func (p *Provider) SetupScript(runnerSet string) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	image, ok := p.images[runnerSet]
	if !ok {
		return "echo 'onejob: this runner set is not configured' >&2\nexit 1\n"
	}
	return script(image, setupScript)
}

// TemplateScript returns the setup script for a machine whose disk becomes a template. It
// leaves out the files of the runner, because every setup copies them again.
func (p *Provider) TemplateScript(runnerSet string) string {
	return p.SetupScript(runnerSet) + "rm -rf /home/runner /opt/hostedtoolcache\n"
}

// script puts the parts of a script together that runs on a machine.
func script(image, program string) string {
	return "image='" + image + "'\n" + commonScript + program
}

// NewRunner implements jobs.Provider.
func (p *Provider) NewRunner(ctx context.Context, id jobs.Queue, name string) (jobs.Runner, error) {
	q, image, err := p.servedQueue(id)
	if err != nil {
		return jobs.Runner{}, err
	}
	config, err := q.register(ctx, name)
	if errors.Is(err, errRunnerExists) {
		// The answer to an earlier request was lost, or the runner never started.
		var removed bool
		if removed, err = q.remove(ctx, name); err != nil {
			return jobs.Runner{}, err
		}
		if !removed {
			return jobs.Runner{}, errors.New("github: there is a runner of this name, and it has a job")
		}
		config, err = q.register(ctx, name)
	}
	if err != nil {
		return jobs.Runner{}, err
	}
	return jobs.Runner{
		Script: "export ACTIONS_RUNNER_INPUT_JITCONFIG='" + config + "'\n" +
			script(image, runnerScript),
	}, nil
}

// register creates a runner and returns its configuration, which contains its
// credentials.
func (q *queue) register(ctx context.Context, name string) (string, error) {
	scaleSet, err := q.existingScaleSet(ctx)
	if err != nil {
		return "", err
	}
	runner, err := call(ctx, 0, "register the runner",
		func(ctx context.Context) (*scaleset.RunnerScaleSetJitRunnerConfig, error) {
			return q.client.GenerateJitRunnerConfig(ctx, &scaleset.RunnerScaleSetJitRunnerSetting{
				Name: name, WorkFolder: "_work",
			}, scaleSet.ID)
		})
	if err != nil {
		return "", err
	}
	if runner == nil {
		return "", errors.New("github: there is no configuration of the runner")
	}
	config := runner.EncodedJITConfig
	// This also makes it safe in the quotes of the script. The decoder ignores
	// line breaks.
	if _, err := base64.StdEncoding.DecodeString(config); err != nil ||
		config == "" || strings.ContainsAny(config, "\r\n") {
		return "", errors.New("github: the configuration of the runner is not valid")
	}
	return config, nil
}

// RemoveRunner implements jobs.Provider. Its error is the same one for as long as GitHub
// refuses requests or limits the rate for the same reason, whether it sent a request or not,
// because the pool logs each text that is new.
func (p *Provider) RemoveRunner(ctx context.Context, id jobs.Queue, name string) (bool, error) {
	q, err := p.queueOfRunner(id)
	if err != nil {
		return false, err
	}
	a, err := p.mayAsk(q)
	if err != nil {
		return false, err
	}
	removed, err := q.remove(ctx, name)

	failed, ok := errors.AsType[*callError](err)
	var pause time.Duration
	if ok {
		pause = failed.pause()
		failed = failed.withoutWait()
		err = failed
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	select {
	case <-a.keyChanged:
		return removed, err // The answer says nothing about the new key.
	default:
	}
	if !ok {
		q.retryAt, q.refusal = time.Time{}, nil
		return removed, err
	}
	// Another call can have found out about a longer pause.
	at := time.Now().Add(pause)
	longer := pause > 0 && at.After(q.retryAt)
	if longer {
		q.retryAt = at
	}
	switch {
	case errors.Is(failed, context.Canceled): // It was stopped, which is no answer.
	case q.refusal != nil && q.refusal.reason == failed.reason:
		// Another request can be the one that fails now, but the reason is what counts.
		return removed, q.refusal
	case longer, a.probes(q): // Any other call began before the refusal.
		q.refusal = failed
	}
	return removed, err
}

// admission lets a call of RemoveRunner send requests.
type admission struct {
	// until is how long the others wait for this call, if it finds out whether GitHub still
	// refuses or limits requests. Otherwise it is zero.
	until time.Time
	// keyChanged is closed once the App has another key than at the admission.
	keyChanged <-chan struct{}
}

// probes reports whether the other calls still wait for the answer to this one. They do not if
// another answer came meanwhile. It needs the lock.
func (a admission) probes(q *queue) bool { return !a.until.IsZero() && a.until.Equal(q.retryAt) }

// mayAsk returns an error if RemoveRunner must not send requests for a queue. After GitHub
// refused one or limited the rate, only a single call at a time finds out whether it
// still does. The pool asks every 10 seconds about each machine, and all queues share
// the requests.
func (p *Provider) mayAsk(q *queue) (admission, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	if now.Before(q.retryAt) {
		return admission{}, q.refusal
	}
	a := admission{keyChanged: q.app.keyChanged()}
	if !q.retryAt.IsZero() {
		a.until = now.Add(refusedDelay)
		q.retryAt = a.until
	}
	return a, nil
}

func (q *queue) remove(ctx context.Context, name string) (bool, error) {
	runner, err := call(ctx, 0, "look up the runner",
		func(ctx context.Context) (*scaleset.RunnerReference, error) {
			return q.client.GetRunnerByName(ctx, name)
		})
	if err != nil {
		return false, err
	}
	if runner == nil {
		return true, nil
	}
	// The runner can be any of the repository or organization.
	scaleSet, err := q.existingScaleSet(ctx)
	if err != nil {
		return false, err
	}
	if runner.RunnerScaleSetID != scaleSet.ID {
		return false, errors.New("github: the runner of this name belongs to another scale set")
	}

	_, err = call(ctx, 0, "remove the runner", func(ctx context.Context) (struct{}, error) {
		return struct{}{}, q.client.RemoveRunner(ctx, int64(runner.ID))
	})
	switch {
	case err == nil, errors.Is(err, errRunnerNotFound):
		return true, nil
	case errors.Is(err, errRunnerHasJob):
		return false, nil
	}
	return false, err
}

// groupID returns the ID of the group that has the scale sets. It is not kept, because
// someone can delete the group and create another one of the same name.
func (q *queue) groupID(ctx context.Context, timeout time.Duration) (int, error) {
	if q.group == "" {
		return defaultGroup, nil
	}
	group, err := call(ctx, timeout, "look up the runner group",
		func(ctx context.Context) (*scaleset.RunnerGroup, error) {
			group, err := q.client.GetRunnerGroupByName(ctx, q.group)
			// The library has no other sign for this.
			if err != nil && strings.Contains(err.Error(), "no runner group found with name") {
				return nil, nil
			}
			if err == nil && (group.ID <= 0 || !strings.EqualFold(group.Name, q.group)) {
				return nil, errors.New("the answer is about another group")
			}
			return group, err
		})
	if err != nil {
		return 0, err
	}
	if group == nil {
		return 0, fmt.Errorf("github: the organization has no runner group with the name %q", q.group)
	}
	return group.ID, nil
}

// scaleSet returns nil if there is none. Its ID is not kept, because someone can
// delete the scale set, and the next session then creates another one.
func (q *queue) scaleSet(ctx context.Context, timeout time.Duration, group int) (*scaleset.RunnerScaleSet, error) {
	return call(ctx, timeout, "look up the scale set",
		func(ctx context.Context) (*scaleset.RunnerScaleSet, error) {
			return q.client.GetRunnerScaleSet(ctx, group, q.id.RunnerSet)
		})
}

func (q *queue) existingScaleSet(ctx context.Context) (*scaleset.RunnerScaleSet, error) {
	group, err := q.groupID(ctx, 0)
	if err != nil {
		return nil, err
	}
	scaleSet, err := q.scaleSet(ctx, 0, group)
	if err == nil && scaleSet == nil {
		err = errors.New("github: the scale set does not exist")
	}
	return scaleSet, err
}

// groupIsPublic asks whether public repositories can use a group of the organization.
func (q *queue) groupIsPublic(ctx context.Context, group int) (bool, error) {
	return call(ctx, callTimeout, "check the runner group", func(ctx context.Context) (bool, error) {
		token, err := q.api.token(ctx, `{"organization_self_hosted_runners":"read"}`)
		if err != nil {
			return false, err
		}
		var answer struct {
			Public *bool `json:"allows_public_repositories"`
		}
		err = q.api.request(ctx, http.MethodGet,
			fmt.Sprintf("/orgs/%s/actions/runner-groups/%d", q.organization, group),
			token, "", http.StatusOK, &answer)
		if err != nil {
			return false, err
		}
		if answer.Public == nil {
			return false, errors.New("the answer does not say it")
		}
		return *answer.Public, nil
	})
}
