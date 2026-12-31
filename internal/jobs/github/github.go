// Package github runs jobs of GitHub Actions. Each runner set is a runner scale
// set in every repository.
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
const DefaultImage = "ghcr.io/krystal/actions-runner"

// runnerGroup is the ID of the default group. A repository has no other one.
const runnerGroup = 1

//go:embed machine/common.sh
var commonScript string

//go:embed machine/setup.sh
var setupScript string

//go:embed machine/runner.sh
var runnerScript string

// Config is the configuration of a Provider.
type Config struct {
	// ClientID is the client ID of the GitHub App. Its App ID works too.
	ClientID string
	// InstallationID is the installation of the App on the account that owns the
	// repositories. Another account needs another Provider.
	InstallationID int64
	// PrivateKey is the key of the App in the PEM format. It is never logged.
	PrivateKey string
	// Repositories are the names of the repositories, such as "owner/name". With
	// Discover, a name here only makes a difference if the repository is public.
	Repositories []string
	// Discover also serves all other repositories of the installation, except for
	// public, archived and disabled ones. It is meant for the repositories of a
	// personal account, and not well suited for many of them, because each one needs
	// its own scale sets, sessions and connections.
	Discover bool
	// DiscoverPublic makes Discover serve public repositories too. Everyone can
	// propose changes to those, and the workflows of such a change may run on a
	// machine.
	DiscoverPublic bool
	// DiscoverInterval is the time between two requests of Discover for the
	// repositories. The default is DefaultDiscoverInterval.
	DiscoverInterval time.Duration
	// RunnerSets are offered in every repository, under their names here.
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

// Provider implements jobs.Provider for GitHub Actions.
type Provider struct {
	// These do not change after New.
	images         map[string]string // by runner set
	discover       bool
	discoverPublic bool
	interval       time.Duration   // of discover
	listed         map[string]bool // the names in the configuration
	installationID int64
	jwt            scaleset.JWTProvider
	newClient      func() *http.Client // one that the caller may change
	log            *slog.Logger
	// started is true once Run was called.
	started atomic.Bool

	// mu guards the rest. Only the goroutine of Run changes repositories, and no
	// request is made with the lock.
	mu sync.Mutex
	// repositories has all that were known since the start, by their ID at GitHub in
	// decimal, or by their name without Discover.
	repositories map[string]*repository
	// loaded is true once the repositories are known.
	loaded bool
}

// queue is a runner set in one repository.
type queue struct {
	id jobs.Queue
	// client belongs to this queue alone. While one call of a client gets a new
	// token, all others wait for it.
	client *scaleset.Client
	log    *slog.Logger
	// retryAt is when RemoveRunner may ask again after GitHub refused to answer or
	// limited the rate. It is zero if GitHub did not. The lock of the provider guards
	// it.
	retryAt time.Time
}

var _ jobs.Provider = (*Provider)(nil)

// New returns a provider for the repositories in cfg. It does not connect to
// GitHub.
func New(cfg Config) (*Provider, error) { return newProvider(cfg, nil) }

var (
	repositoryPattern = regexp.MustCompile(`^([A-Za-z0-9._-]+)/([A-Za-z0-9._-]+)$`)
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
	case cfg.InstallationID <= 0:
		return nil, errors.New("github: the installation ID is missing or not valid")
	case cfg.DiscoverInterval != 0 && cfg.DiscoverInterval < minDiscoverInterval:
		return nil, fmt.Errorf("github: the interval to discover repositories is %s, but must be at least %s",
			cfg.DiscoverInterval, minDiscoverInterval)
	case len(cfg.Repositories) == 0 && !cfg.Discover:
		return nil, errors.New("github: there is no repository")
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
		images:         map[string]string{},
		discover:       cfg.Discover,
		discoverPublic: cfg.DiscoverPublic,
		interval:       cfg.DiscoverInterval,
		listed:         map[string]bool{},
		installationID: cfg.InstallationID,
		log:            cfg.Logger,
		repositories:   map[string]*repository{},
		loaded:         !cfg.Discover,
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
	}

	for _, fullName := range cfg.Repositories {
		if !validRepository(fullName) {
			return nil, fmt.Errorf("github: %q is not a repository, such as owner/name", fullName)
		}
		// Machines record the name of their queue, so a new spelling in the
		// configuration must not change it.
		name := strings.ToLower(fullName)
		if p.listed[name] {
			return nil, fmt.Errorf("github: repository %q is there twice", fullName)
		}
		p.listed[name] = true
		if !cfg.Discover {
			p.repositories[name] = &repository{name: name, fullName: fullName, served: true}
		}
	}

	key, err := jwt.ParseRSAPrivateKeyFromPEM([]byte(cfg.PrivateKey))
	if err != nil {
		// The error could contain a part of the key.
		return nil, errors.New("github: the private key is not an RSA key in the PEM format")
	}
	p.jwt = &scaleset.SignerJWTProvider{ClientID: cfg.ClientID, Signer: key}
	return p, nil
}

func validRepository(repository string) bool {
	parts := repositoryPattern.FindStringSubmatch(repository)
	if parts == nil {
		return false
	}
	owner, name := parts[1], parts[2]
	// The library takes "enterprises/name" for an enterprise.
	return !strings.EqualFold(owner, "enterprises") && owner != "." && owner != ".." && name != "." && name != ".."
}

// SetupScript implements jobs.Provider.
func (p *Provider) SetupScript(runnerSet string) string {
	image, ok := p.images[runnerSet]
	if !ok {
		return "echo 'onejob: this runner set is not configured' >&2\nexit 1\n"
	}
	return script(image, setupScript)
}

// script puts the parts of a script together that runs on a machine.
func script(image, program string) string {
	return "image='" + image + "'\n" + commonScript + program
}

// NewRunner implements jobs.Provider.
func (p *Provider) NewRunner(ctx context.Context, id jobs.Queue, name string) (jobs.Runner, error) {
	q, err := p.servedQueue(id)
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
			script(p.images[id.RunnerSet], runnerScript),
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

// RemoveRunner implements jobs.Provider.
func (p *Provider) RemoveRunner(ctx context.Context, id jobs.Queue, name string) (bool, error) {
	q, err := p.queueOfRunner(id)
	if err != nil {
		return false, err
	}
	if !p.mayAsk(q) {
		return false, errors.New("github: cannot look up the runner: GitHub refused or limited earlier requests")
	}
	removed, err := q.remove(ctx, name)

	failed, ok := errors.AsType[*callError](err)
	p.mu.Lock()
	defer p.mu.Unlock()
	if !ok {
		q.retryAt = time.Time{}
	} else if pause := failed.pause(); pause > 0 {
		// Another call can have found out about a longer one.
		if at := time.Now().Add(pause); at.After(q.retryAt) {
			q.retryAt = at
		}
	}
	return removed, err
}

// mayAsk reports whether RemoveRunner can send requests for a queue. After GitHub
// refused one or limited the rate, only a single call at a time finds out whether it
// still does. The pool asks every 10 seconds about each machine, and all queues share
// the requests.
func (p *Provider) mayAsk(q *queue) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	if now.Before(q.retryAt) {
		return false
	}
	if !q.retryAt.IsZero() {
		q.retryAt = now.Add(refusedDelay)
	}
	return true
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
	// The runner can be any of the repository.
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

// scaleSet returns nil if there is none. Its ID is not kept, because someone can
// delete the scale set, and the next session then creates another one.
func (q *queue) scaleSet(ctx context.Context, timeout time.Duration) (*scaleset.RunnerScaleSet, error) {
	return call(ctx, timeout, "look up the scale set",
		func(ctx context.Context) (*scaleset.RunnerScaleSet, error) {
			return q.client.GetRunnerScaleSet(ctx, runnerGroup, q.id.RunnerSet)
		})
}

func (q *queue) existingScaleSet(ctx context.Context) (*scaleset.RunnerScaleSet, error) {
	scaleSet, err := q.scaleSet(ctx, 0)
	if err == nil && scaleSet == nil {
		err = errors.New("github: the scale set does not exist")
	}
	return scaleSet, err
}
