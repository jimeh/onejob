package daemon

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/netip"
	"slices"

	"github.com/jimeh/onejob/internal/access/ssh"
	"github.com/jimeh/onejob/internal/compute"
	"github.com/jimeh/onejob/internal/compute/vm"
	"github.com/jimeh/onejob/internal/compute/vm/krystal"
	"github.com/jimeh/onejob/internal/config"
	"github.com/jimeh/onejob/internal/jobs/github"
	"github.com/jimeh/onejob/internal/pool"
)

// parts are what a config is made into.
type parts struct {
	config  config.Config
	access  *ssh.Provider
	compute map[string]*computePart
	jobs    map[string]*jobsPart
	// pool has the providers of all parts, but no logger.
	pool pool.Config
}

// computePart is a compute config at Krystal.
type computePart struct {
	settings krystal.Config // without the logger, so that it can be compared
	driver   *krystal.Driver
	stop     context.CancelFunc // ends Prepare of the driver, once it runs
}

// jobsPart is a jobs provider for GitHub.
type jobsPart struct {
	settings github.Config // without the logger, so that it can be compared
	provider *github.Provider
}

func newParts() *parts {
	return &parts{compute: map[string]*computePart{}, jobs: map[string]*jobsPart{}}
}

// build makes the parts of a config, which checks it without any request. The error has
// all problems.
func build(cfg config.Config, log *slog.Logger) (*parts, error) {
	// Their order has no effect, so it must not look like a change.
	cfg.SSH.AllowedSources = slices.SortedFunc(slices.Values(cfg.SSH.AllowedSources), netip.Prefix.Compare)
	cfg.SSH.AllowedSources = slices.Compact(cfg.SSH.AllowedSources)
	p := newParts()
	p.config, p.pool = cfg, cfg.Pool
	var problems []error
	access, err := ssh.New(cfg.SSH)
	if err != nil {
		problems = append(problems, err)
	}
	p.access = access
	var publicKey []byte // stays empty if there is a problem, and is then not used
	if access != nil {
		publicKey = access.PublicKey()
	}

	for _, name := range slices.Sorted(maps.Keys(cfg.Krystal)) {
		settings := cfg.Krystal[name]
		settings.Installation = compute.InstallationTag(publicKey)
		settings.AllowedSources = cfg.SSH.AllowedSources
		settings.Port = cmp.Or(cfg.SSH.Port, ssh.DefaultPort)
		c := &computePart{settings: settings}
		settings.Logger = log.With("compute", name)
		if c.driver, err = krystal.New(settings); err != nil {
			problems = append(problems, fmt.Errorf("compute config %q: %w", name, err))
			continue
		}
		p.compute[name] = c
	}
	for _, name := range slices.Sorted(maps.Keys(cfg.GitHub)) {
		settings := cfg.GitHub[name]
		j := &jobsPart{settings: settings}
		settings.Logger = log.With("jobs", name)
		if j.provider, err = github.New(settings); err != nil {
			problems = append(problems, fmt.Errorf("jobs provider %q: %w", name, err))
			continue
		}
		p.jobs[name] = j
	}
	if len(problems) > 0 {
		return nil, errors.Join(problems...)
	}
	p.connect()
	return p, nil
}

// connect gives the providers to the pool.
func (p *parts) connect() {
	// The config stays as it is.
	p.pool.Compute, p.pool.Jobs = maps.Clone(p.pool.Compute), maps.Clone(p.pool.Jobs)
	for name, c := range p.compute {
		service := p.pool.Compute[name]
		service.Provider = vm.New(c.driver, p.access)
		service.Place, service.Variants = place(c.settings), variants(c.settings)
		p.pool.Compute[name] = service
	}
	for name, j := range p.jobs {
		provider := p.pool.Jobs[name]
		provider.Provider = j.provider
		p.pool.Jobs[name] = provider
	}
}

// place says where the machines of a compute config are. The organization and the group
// decide which ones the driver finds.
func place(c krystal.Config) string {
	if c.Group == "" {
		return fmt.Sprintf("the organization %q", c.Organization)
	}
	return fmt.Sprintf("the organization %q with the group %q", c.Organization, c.Group)
}

// variants says for each variant what a new machine is like.
func variants(c krystal.Config) map[string]string {
	all := map[string]string{}
	for name, v := range c.Variants {
		all[name] = fmt.Sprintf("%q %q %q %q %v %d",
			c.DataCenter, c.Network, v.Package, v.DiskTemplate, c.AllowedSources, c.Port)
	}
	return all
}
