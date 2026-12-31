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
	"sync/atomic"
	"time"
	"unicode"

	"github.com/actions/scaleset"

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
	// Repositories are the names of the repositories, such as "owner/name".
	Repositories []string
	// RunnerSets are offered in every repository, under their names here.
	RunnerSets map[string]RunnerSet
	// Logger is optional.
	Logger *slog.Logger
}

// RunnerSet is a kind of runner.
type RunnerSet struct {
	// Image is the image that the runner runs in. The default is DefaultImage.
	Image string
}

// Provider implements jobs.Provider for GitHub Actions.
type Provider struct {
	// Neither map changes after New.
	queues map[jobs.Queue]*queue
	images map[string]string // by runner set
	// started is true once Run was called.
	started atomic.Bool
}

// queue is a runner set in one repository.
type queue struct {
	id jobs.Queue
	// client belongs to this queue alone. While one call of a client gets a new
	// token, all others wait for it.
	client *scaleset.Client
	log    *slog.Logger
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
// client is nil.
func newProvider(cfg Config, client scaleset.HTTPClient) (*Provider, error) {
	switch {
	case cfg.ClientID == "":
		return nil, errors.New("github: the client ID is missing")
	case cfg.InstallationID <= 0:
		return nil, errors.New("github: the installation ID is missing or not valid")
	case len(cfg.Repositories) == 0:
		return nil, errors.New("github: there is no repository")
	case len(cfg.RunnerSets) == 0:
		return nil, errors.New("github: there is no runner set")
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}

	p := &Provider{queues: map[jobs.Queue]*queue{}, images: map[string]string{}}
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

	clear(seen)
	for _, repository := range cfg.Repositories {
		if !validRepository(repository) {
			return nil, fmt.Errorf("github: %q is not a repository, such as owner/name", repository)
		}
		// Machines record the name of their queue, so a new spelling in the
		// configuration must not change it.
		name := strings.ToLower(repository)
		if seen[name] {
			return nil, fmt.Errorf("github: repository %q is there twice", repository)
		}
		seen[name] = true
		for set := range cfg.RunnerSets {
			httpClient := client
			if httpClient == nil {
				httpClient = newHTTPClient()
			}
			c, err := scaleset.NewClientWithGitHubApp(scaleset.ClientWithGitHubAppConfig{
				GitHubConfigURL: "https://github.com/" + repository,
				GitHubAppAuth: scaleset.GitHubAppAuth{
					ClientID:       cfg.ClientID,
					InstallationID: cfg.InstallationID,
					PrivateKey:     cfg.PrivateKey,
				},
				SystemInfo: scaleset.SystemInfo{System: "onejob"},
			}, scaleset.WithHTTPClient(httpClient))
			if err != nil {
				// The rest was checked above. The error could contain a part of the key.
				return nil, errors.New("github: the private key is not an RSA key in the PEM format")
			}
			id := jobs.Queue{RunnerSet: set, Name: name}
			p.queues[id] = &queue{
				id: id, client: c, log: cfg.Logger.With("queue", name, "runner_set", set),
			}
		}
	}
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

func (p *Provider) queue(id jobs.Queue) (*queue, error) {
	q, ok := p.queues[id]
	if !ok {
		return nil, errors.New("github: this queue is not configured")
	}
	return q, nil
}

// NewRunner implements jobs.Provider.
func (p *Provider) NewRunner(ctx context.Context, id jobs.Queue, name string) (jobs.Runner, error) {
	q, err := p.queue(id)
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
	q, err := p.queue(id)
	if err != nil {
		return false, err
	}
	return q.remove(ctx, name)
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
