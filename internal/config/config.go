// Package config reads the config file of onejob.
package config

import (
	"errors"
	"fmt"
	"maps"
	"math"
	"net/netip"
	"slices"

	"github.com/jimeh/onejob/internal/access/ssh"
	"github.com/jimeh/onejob/internal/compute/vm/krystal"
	"github.com/jimeh/onejob/internal/jobs/github"
	"github.com/jimeh/onejob/internal/pool"
)

// Config is what the config file says, with the content of the files that it names.
// It has secrets, so never log it.
//
// All loggers and providers are left empty, so that two configs can be compared.
type Config struct {
	SSH ssh.Config
	// KeyFile is the file that has the SSH key, which is the config file if the key
	// is in there.
	KeyFile string
	// Krystal has the settings of the compute configs at Krystal, by name.
	Krystal map[string]krystal.Config
	// GitHub has the settings of the jobs providers for GitHub, by name.
	GitHub map[string]github.Config
	Pool   pool.Config
	// HealthAddress is where the health check is answered. It is not valid if it is off.
	HealthAddress netip.AddrPort
}

// Load reads a config file. The warnings are about the modes of files, and also
// valid if there is an error.
//
// The error has a line for each problem. It never shows a secret setting, the text
// around a syntax error, a value of the wrong type or the path of a secret file that
// cannot be opened. It can show other values, such as names.
func Load(path string) (Config, []string, error) {
	data, mode, err := readFile(path)
	if err != nil {
		return Config{}, nil, fmt.Errorf("%s: %w", path, err)
	}
	tree, err := parse(path, data)
	if err != nil {
		return Config{}, nil, err
	}

	cfg, r := read(path, tree)
	if r.inline {
		r.checkMode(path, mode)
	}
	return cfg, r.warnings, errors.Join(r.problems...)
}

// read reads the content of the config file at path. The reader has the problems.
func read(path string, tree any) (Config, *reader) {
	r := &reader{file: path, known: map[string]bool{}}
	cfg := Config{
		KeyFile: path,
		Krystal: map[string]krystal.Config{},
		GitHub:  map[string]github.Config{},
		Pool:    pool.Config{Compute: map[string]pool.Compute{}, Jobs: map[string]pool.Jobs{}},
	}
	r.visit("", tree, func(root table) {
		root.table("ssh", required, cfg.readSSH)
		root.table("pool", optional, cfg.readPool)
		root.table("health", optional, cfg.readHealth)
		root.entries("compute", required, cfg.readCompute)
		root.entries("jobs", required, cfg.readJobs)
		if t, ok := root.values["compute"].(map[string]any); ok && len(t) == 0 {
			r.fail("compute", "must have at least one entry")
		}
	})
	cfg.checkSources(r)
	cfg.checkVariants(r)
	return cfg, r
}

func (cfg *Config) readSSH(t table) {
	key, file := t.secret("key", "if there are no machines yet, create a key with: "+
		"ssh-keygen -t ed25519 -N '' -f FILE; if there are, restore the lost key, "+
		"because onejob cannot reach them with another one")
	if file != "" {
		cfg.KeyFile = file
	}
	cfg.SSH.Key = key
	t.list("allowed_sources", required, func(path string, value any) {
		text, ok := t.asText(path, value)
		source, err := netip.ParsePrefix(text)
		if ok && err != nil {
			t.fail(path, "must be an address with the length of its prefix, such as 203.0.113.10/32")
		}
		cfg.SSH.AllowedSources = append(cfg.SSH.AllowedSources, source)
	})
	cfg.SSH.Port = uint16(t.number("port", optional, 1, math.MaxUint16))
}

func (cfg *Config) readPool(t table) {
	cfg.Pool.ReadyTimeout = t.duration("ready_timeout")
	cfg.Pool.MaxIdle = t.duration("max_idle")
	cfg.Pool.MaxLifetime = t.duration("max_lifetime")
}

func (cfg *Config) readHealth(t table) {
	text := t.text("address", required)
	if text == "" {
		return // That is a problem already.
	}
	address, err := netip.ParseAddrPort(text)
	if err != nil || address.Port() == 0 {
		t.fail(t.at("address"), "must be an IP address with a port, such as 127.0.0.1:9180 or [::1]:9180")
		return
	}
	// An IPv4 address that is written as IPv6 is the same one.
	cfg.HealthAddress = netip.AddrPortFrom(address.Addr().Unmap(), address.Port())
}

func (cfg *Config) readCompute(name string, t table) {
	cfg.Pool.Compute[name] = pool.Compute{Max: int(t.number("max", required, 0, math.MaxInt32))}
	t.table("krystal", required, func(t table) {
		token, _ := t.secret("token", "")
		c := krystal.Config{
			Name:         name,
			Token:        token,
			Organization: t.text("organization", required),
			Group:        t.text("group", optional),
			DataCenter:   t.text("data_center", required),
			Network:      t.text("network", required),
			Variants:     map[string]krystal.Variant{},
		}
		t.entries("variants", optional, func(name string, t table) {
			c.Variants[name] = krystal.Variant{
				Package:      t.text("package", required),
				DiskTemplate: t.text("disk_template", required),
			}
		})
		cfg.Krystal[name] = c
	})
}

func (cfg *Config) readJobs(name string, t table) {
	var c github.Config
	t.table("github", required, func(t table) {
		c = readGitHub(t)
	})
	c.RunnerSets = map[string]github.RunnerSet{}
	sets := map[string]pool.RunnerSet{}
	t.entries("runner_sets", required, func(name string, t table) {
		c.RunnerSets[name] = github.RunnerSet{Image: t.text("image", optional)}
		sets[name] = readRunnerSet(t)
	})
	cfg.GitHub[name] = c
	cfg.Pool.Jobs[name] = pool.Jobs{RunnerSets: sets}
}

func readGitHub(t table) github.Config {
	key, _ := t.secret("private_key", "")
	c := github.Config{
		ClientID:         t.text("client_id", required),
		PrivateKey:       key,
		DiscoverPublic:   t.flag("discover_public"),
		DiscoverInterval: t.duration("discover_interval"),
		Organization:     t.text("organization", optional),
		RunnerGroup:      t.text("runner_group", optional),
	}
	t.list("repositories", optional, func(path string, value any) {
		if name, ok := t.asText(path, value); ok {
			c.Repositories = append(c.Repositories, name)
		}
	})

	// A setting that is not valid still says what shall be served. Otherwise one mistake
	// would lead to several problems.
	discover, discovers := t.take("discover", optional)
	_, listed := t.values["repositories"]
	_, organized := t.values["organization"]
	_, isFlag := discover.(bool)
	problem := "" // of the other settings of discover
	switch {
	case organized:
		problem = "has no effect with organization"
		if listed {
			t.fail(t.at("repositories"), problem)
		}
		if discovers {
			t.fail(t.at("discover"), problem)
		}
	case isFlag: // It was one in earlier versions.
		t.fail(t.at("discover"), "must be the name of the account whose repositories to serve, such as octo")
	case discovers:
		c.Discover, _ = t.asText(t.at("discover"), discover)
	default:
		problem = "has no effect without discover"
		if !listed {
			t.fail(t.path, "needs repositories, discover or organization, to say what to serve")
		}
	}
	if problem != "" && c.DiscoverPublic {
		t.fail(t.at("discover_public"), problem)
	}
	if problem != "" && c.DiscoverInterval != 0 {
		t.fail(t.at("discover_interval"), problem)
	}
	if !organized && c.RunnerGroup != "" {
		t.fail(t.at("runner_group"), "has no effect without organization")
	}
	return c
}

func readRunnerSet(t table) pool.RunnerSet {
	s := pool.RunnerSet{
		Min: int(t.number("min", optional, 0, math.MaxInt32)),
		Max: int(t.number("max", optional, 1, math.MaxInt32)),
	}
	t.list("targets", required, func(path string, value any) {
		var target pool.Target
		t.visit(path, value, func(t table) {
			target = pool.Target{Compute: t.text("compute", required), Variant: t.text("variant", required)}
		})
		// Also one that is not valid, so that the others keep their index.
		s.Targets = append(s.Targets, target)
	})
	return s
}

// checkSources finds allowed sources that keep onejob from reaching any machine at
// Krystal. The SSH provider itself also works with IPv6 only.
func (cfg *Config) checkSources(r *reader) {
	sources := cfg.SSH.AllowedSources
	usable := slices.ContainsFunc(sources, func(p netip.Prefix) bool {
		return !p.IsValid() || p.Addr().Is4() // One that is not valid is a problem already.
	})
	if len(cfg.Krystal) > 0 && len(sources) > 0 && !usable {
		r.fail("ssh.allowed_sources", "must have an IPv4 prefix, such as 203.0.113.10/32, "+
			"because onejob reaches machines at Krystal over IPv4")
	}
}

// checkVariants finds targets with a variant that their compute config does not have.
// The pool only finds those without a compute config, because it knows no variants.
func (cfg *Config) checkVariants(r *reader) {
	for _, provider := range slices.Sorted(maps.Keys(cfg.Pool.Jobs)) {
		sets := cfg.Pool.Jobs[provider].RunnerSets
		for _, name := range slices.Sorted(maps.Keys(sets)) {
			for i, target := range sets[name].Targets {
				c, ok := cfg.Krystal[target.Compute]
				if _, exists := c.Variants[target.Variant]; !ok || exists || target.Variant == "" {
					continue
				}
				path := join(join("jobs", provider)+".runner_sets", name)
				r.fail(fmt.Sprintf("%s.targets[%d]", path, i), fmt.Sprintf(
					"the compute config %q has no variant %q", target.Compute, target.Variant))
			}
		}
	}
}
