package pool

import (
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/jimeh/onejob/internal/compute"
	"github.com/jimeh/onejob/internal/jobs"
)

// Config is the configuration of a Pool. A duration of zero means its default.
type Config struct {
	// Compute holds the compute configs by name. The names are part of the names of
	// the machines. A config that no runner set uses is only emptied, and so is one
	// that Reconfigure removes or renames. A new Pool does not find the machines of a
	// config that it does not have.
	//
	// No two configs may cover the same machines.
	Compute map[string]Compute
	// Jobs holds the jobs providers by name.
	Jobs map[string]Jobs

	// Interval is the time between two looks at the machines, and the time
	// before a failed call is repeated. The default is 10 seconds.
	Interval time.Duration
	// CallTimeout limits one call to a provider. A compute provider can ask for
	// more time to create a machine. The default is 1 minute.
	CallTimeout time.Duration
	// CreateGrace is how long a machine may take to be listed after the call
	// that creates it returned, and how long a target rests after it failed to
	// create or to build a machine. The default is 2 minutes.
	CreateGrace time.Duration
	// ReadyTimeout is how long a new machine may take to become ready before it
	// is replaced. It is also how long a queue or a target that failed may not take
	// places from others. The default is 10 minutes.
	ReadyTimeout time.Duration
	// MaxIdle is the age at which a machine that no queue got is replaced. It
	// leaves a job at least MaxLifetime - MaxIdle if it is picked up at once. The
	// default is 4 hours.
	MaxIdle time.Duration
	// MaxLifetime is the age at which every machine is deleted, even if it has a
	// job. The default is 12 hours.
	MaxLifetime time.Duration
	// RetireAfter is how long a queue must have more runners than jobs before
	// one is retired. It is also how long a compute service must fail to list its
	// machines before nobody relies on them. The default is 1 minute.
	RetireAfter time.Duration

	// Logger is where the pool reports what it does. The default discards it. A pool
	// keeps the one that New got.
	Logger *slog.Logger
}

// Compute is a compute config.
type Compute struct {
	// Provider can be replaced by Reconfigure. The new one must find the machines of the
	// old one, with the same IDs, and understand their handles. Providers must be
	// comparable, such as pointers, and one that stays must be equal to itself.
	Provider compute.Provider
	// Max is the number of its machines that may exist in total. With 0, the config is
	// paused: it is only emptied, and its targets are not used.
	Max int
	// Place says where the machines are, in words that an error can show. It is
	// optional. Reconfigure refuses another place for a config that it still has,
	// because the machines in the old one would be forgotten.
	Place string
	// Variants says for each variant what a new machine is like. It is optional. If that
	// changes, machines of the variant that no queue got are replaced.
	Variants map[string]string
}

// Jobs is a jobs provider and the runner sets that it offers, by name.
type Jobs struct {
	Provider   jobs.Provider
	RunnerSets map[string]RunnerSet
}

// RunnerSet is a kind of runner. Its machines are only used for its own queues.
type RunnerSet struct {
	// Min is the number of idle machines to keep waiting.
	Min int
	// Max is the number of machines of the runner set that may exist in total. Zero
	// means that only the compute configs limit it.
	Max int
	// Targets are the places where its machines can be created, the preferred one
	// first.
	Targets []Target
}

// Target is a variant of a compute config.
type Target struct {
	Compute, Variant string
}

func (cfg *Config) setDefaults() error {
	for _, d := range []struct {
		name     string
		value    *time.Duration
		standard time.Duration
	}{
		{"interval", &cfg.Interval, 10 * time.Second},
		{"call timeout", &cfg.CallTimeout, time.Minute},
		{"create grace", &cfg.CreateGrace, 2 * time.Minute},
		{"ready timeout", &cfg.ReadyTimeout, 10 * time.Minute},
		{"max idle", &cfg.MaxIdle, 4 * time.Hour},
		{"max lifetime", &cfg.MaxLifetime, 12 * time.Hour},
		{"retire after", &cfg.RetireAfter, time.Minute},
	} {
		if *d.value < 0 {
			return fmt.Errorf("pool: %s is negative: %s", d.name, *d.value)
		}
		if *d.value == 0 {
			*d.value = d.standard
		}
	}
	if cfg.MaxIdle >= cfg.MaxLifetime {
		return fmt.Errorf(
			"pool: max idle (%s) must be shorter than max lifetime (%s)",
			cfg.MaxIdle, cfg.MaxLifetime,
		)
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}
	return nil
}

// read checks a config and returns its compute configs and runner sets. They know
// nothing yet about what runs, and the sets have no setup script.
func read(cfg *Config) ([]*service, []*set, error) {
	if err := cfg.setDefaults(); err != nil {
		return nil, nil, err
	}
	services, err := newServices(*cfg)
	if err != nil {
		return nil, nil, err
	}
	sets, err := newSets(*cfg, services)
	return services, sets, err
}

// newServices checks the compute configs and returns them sorted by name.
func newServices(cfg Config) ([]*service, error) {
	var services []*service
	tags := map[string]string{}
	for _, name := range slices.Sorted(maps.Keys(cfg.Compute)) {
		c := cfg.Compute[name]
		if err := checkName(name); err != nil {
			return nil, fmt.Errorf("pool: compute config %q: %w", name, err)
		}
		if c.Provider == nil {
			return nil, fmt.Errorf("pool: compute config %q: the provider is missing", name)
		}
		if c.Max < 0 {
			return nil, fmt.Errorf("pool: compute config %q: max is %d, but must not be negative", name, c.Max)
		}
		s := &service{
			name:          name,
			tag:           compute.ConfigTag(name),
			provider:      c.Provider,
			place:         c.Place,
			max:           c.Max,
			createTimeout: max(cfg.CallTimeout, c.Provider.CreateTimeout()),
			deleted:       map[string]bool{},
		}
		if other, ok := tags[s.tag]; ok {
			return nil, fmt.Errorf("pool: compute config %q: rename it, because its machines "+
				"could not be told from those of %q", name, other)
		}
		tags[s.tag] = name
		services = append(services, s)
	}
	return services, nil
}

// newSets checks the runner sets and returns them sorted by jobs provider and
// name.
func newSets(cfg Config, services []*service) ([]*set, error) {
	var sets []*set
	tags := map[string]string{}
	for _, provider := range slices.Sorted(maps.Keys(cfg.Jobs)) {
		j := cfg.Jobs[provider]
		if err := checkName(provider); err != nil {
			return nil, fmt.Errorf("pool: jobs provider %q: %w", provider, err)
		}
		if j.Provider == nil {
			return nil, fmt.Errorf("pool: jobs provider %q: the provider is missing", provider)
		}
		for _, name := range slices.Sorted(maps.Keys(j.RunnerSets)) {
			s, err := newSet(j.RunnerSets[name], name, cfg.Compute, services)
			if err != nil {
				return nil, fmt.Errorf("pool: runner set %q of %q: %w", name, provider, err)
			}
			s.provider, s.jobs = provider, j.Provider
			s.tag = compute.SetTag(provider, name)
			if other, ok := tags[s.tag]; ok {
				return nil, fmt.Errorf("pool: runner set %q of %q: rename it, because its machines "+
					"could not be told from those of %s", name, provider, other)
			}
			tags[s.tag] = fmt.Sprintf("%q of %q", name, provider)
			sets = append(sets, s)
		}
	}
	return sets, nil
}

func newSet(
	cfg RunnerSet, name string, configs map[string]Compute, services []*service,
) (*set, error) {
	if err := checkName(name); err != nil {
		return nil, err
	}
	if len(cfg.Targets) == 0 {
		return nil, errors.New("it has no target")
	}

	s := &set{name: name, min: cfg.Min, max: cfg.Max}
	limit, paused := 0, false
	for i, t := range cfg.Targets {
		at := slices.IndexFunc(services, func(s *service) bool { return s.name == t.Compute })
		switch {
		case at < 0:
			return nil, fmt.Errorf("there is no compute config %q", t.Compute)
		case t.Variant == "":
			return nil, fmt.Errorf("the target on %q has no variant", t.Compute)
		case slices.Contains(cfg.Targets[:i], t):
			return nil, fmt.Errorf("the target %s/%s is repeated", t.Compute, t.Variant)
		}
		s.targets = append(s.targets, &target{
			service: services[at], variant: t.Variant, description: configs[t.Compute].Variants[t.Variant],
		})
		if !slices.Contains(s.services, services[at]) {
			s.services = append(s.services, services[at])
			limit += services[at].max
			paused = paused || services[at].paused()
		}
		services[at].used = true
	}

	if cfg.Max < 0 {
		return nil, fmt.Errorf("max is %d, but must not be negative", cfg.Max)
	}
	if paused {
		limit = math.MaxInt // Nobody knows what its max was before, and min was fine then.
	}
	if cfg.Max > 0 {
		limit = min(limit, cfg.Max)
	}
	if cfg.Min < 0 {
		return nil, fmt.Errorf("min is %d, but must not be negative", cfg.Min)
	}
	if cfg.Min > limit {
		return nil, fmt.Errorf("min is %d, but the limits only allow %d", cfg.Min, limit)
	}
	return s, nil
}

func checkName(name string) error {
	if name == "" || strings.Contains(name, "\x00") {
		return errors.New("the name is empty or has a NUL byte")
	}
	return nil
}
