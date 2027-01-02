package config

import (
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jimeh/onejob/internal/access/ssh"
	"github.com/jimeh/onejob/internal/compute/vm/krystal"
	"github.com/jimeh/onejob/internal/jobs/github"
	"github.com/jimeh/onejob/internal/pool"
)

// canary is part of every secret here, and must never show up in a message.
const canary = "canary"

// These have only what is required. Both say the same.
const (
	minimalYAML = `ssh:
  key_file: ssh_key
  allowed_sources: [203.0.113.10/32]
compute:
  london:
    max: 8
    krystal:
      token_file: krystal_token
      organization: org_example
      group: vmgrp_example
      data_center: uk-lon-01
      network: uk-lon-01-public
      variants:
        small: {package: example-small, disk_template: ubuntu}
jobs:
  personal:
    github:
      client_id: Iv1.example
      private_key_file: github.pem
      repositories: [octo/alpha]
    runner_sets:
      linux:
        targets:
          - {compute: london, variant: small}
`
	minimalTOML = `[ssh]
key_file = "ssh_key"
allowed_sources = ["203.0.113.10/32"]
[compute.london]
max = 8
[compute.london.krystal]
token_file = "krystal_token"
organization = "org_example"
group = "vmgrp_example"
data_center = "uk-lon-01"
network = "uk-lon-01-public"
[compute.london.krystal.variants]
small = {package = "example-small", disk_template = "ubuntu"}
[jobs.personal.github]
client_id = "Iv1.example"
private_key_file = "github.pem"
repositories = ["octo/alpha"]
[jobs.personal.runner_sets.linux]
targets = [{compute = "london", variant = "small"}]
`
)

// secrets returns a directory with the files that the configs name.
func secrets(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for _, name := range []string{"ssh_key", "krystal_token", "github.pem"} {
		write(t, filepath.Join(dir, name), " "+canary+"-"+name+"\n\n", 0o600)
	}
	return dir
}

func write(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil { // without the umask
		t.Fatal(err)
	}
}

// load writes a config and loads it. No message may have a secret.
func load(t *testing.T, path, content string) (cfg Config, warnings []string, problem string) {
	t.Helper()
	write(t, path, content, 0o600)
	return reload(t, path)
}

func reload(t *testing.T, path string) (cfg Config, warnings []string, problem string) {
	t.Helper()
	cfg, warnings, err := Load(path)
	if err != nil {
		problem = err.Error()
	}
	if messages := problem + strings.Join(warnings, "\n"); strings.Contains(messages, canary) {
		t.Errorf("a message has a secret:\n%s", messages)
	}
	if err == nil {
		checkSchemaAccepts(t, path)
	}
	return cfg, warnings, problem
}

// replace changes a part of a config, written as "old => new".
func replace(t *testing.T, content, change string) string {
	t.Helper()
	before, after, ok := strings.Cut(change, " => ")
	if !ok || strings.Count(content, before) != 1 {
		t.Fatalf("cannot apply %q", change)
	}
	return strings.Replace(content, before, after, 1)
}

func TestExamples(t *testing.T) {
	dir := secrets(t)
	var configs []Config
	for _, name := range []string{"onejob.yaml", "onejob.toml"} {
		content, err := os.ReadFile(filepath.Join("../../docs/examples", name))
		if err != nil {
			t.Fatal(err)
		}
		cfg, warnings, problem := load(t, filepath.Join(dir, name), string(content))
		if problem != "" || len(warnings) > 0 {
			t.Fatalf("%s: warnings = %q, error = %s", name, warnings, problem)
		}
		configs = append(configs, cfg)
	}

	const image = "ghcr.io/jimeh/onejob-actions-runner:latest"
	small, large := pool.Target{Compute: "london", Variant: "small"}, pool.Target{Compute: "london", Variant: "large"}
	want := Config{
		KeyFile: filepath.Join(dir, "ssh_key"),
		SSH: ssh.Config{
			Key: "canary-ssh_key", AllowedSources: []netip.Prefix{netip.MustParsePrefix("203.0.113.10/32")}, Port: 22,
		},
		Krystal: map[string]krystal.Config{"london": {
			Name: "london", Token: "canary-krystal_token", Organization: "org_example",
			DataCenter: "uk-lon-01", Network: "uk-lon-01-public",
			Variants: map[string]krystal.Variant{
				"small": {Package: "example-small", DiskTemplate: "templates/ubuntu-24-04-cloud"},
				"large": {Package: "example-large", DiskTemplate: "templates/ubuntu-24-04-cloud"},
			},
		}},
		GitHub: map[string]github.Config{"personal": {
			ClientID: "Iv1.example", PrivateKey: "canary-github.pem",
			Repositories: []string{"octo/alpha", "octo/beta"},
			RunnerSets:   map[string]github.RunnerSet{"linux": {Image: image}, "linux-large": {}},
		}},
		Pool: pool.Config{
			ReadyTimeout: 10 * time.Minute, MaxIdle: 4 * time.Hour, MaxLifetime: 12 * time.Hour,
			Compute: map[string]pool.Compute{"london": {Max: 8}},
			Jobs: map[string]pool.Jobs{"personal": {RunnerSets: map[string]pool.RunnerSet{
				"linux":       {Max: 6, Targets: []pool.Target{small, large}},
				"linux-large": {Targets: []pool.Target{large}},
			}}},
		},
	}
	for i, cfg := range configs {
		if !reflect.DeepEqual(cfg, want) {
			t.Errorf("config %d = %+v\nwant %+v", i, cfg, want)
		}
	}
}

func TestMinimal(t *testing.T) {
	dir := secrets(t)
	for name, content := range map[string]string{"a.yaml": minimalYAML, "a.yml": minimalYAML, "a.toml": minimalTOML} {
		cfg, warnings, problem := load(t, filepath.Join(dir, name), content)
		if problem != "" || len(warnings) > 0 {
			t.Errorf("%s: warnings = %q, error = %s", name, warnings, problem)
		}
		// Zero means the default of each part.
		if cfg.SSH.Port != 0 || cfg.Pool.ReadyTimeout != 0 || cfg.Pool.MaxIdle != 0 || cfg.Pool.MaxLifetime != 0 {
			t.Errorf("%s: the config has settings that are not in the file: %+v", name, cfg)
		}
	}
}

func TestValid(t *testing.T) {
	for name, tt := range map[string]struct {
		yaml, toml string
		check      func(Config) bool
	}{
		"no jobs": {
			minimalYAML[:strings.Index(minimalYAML, "jobs:")] + "jobs: {}\n",
			"jobs = {}\n" + minimalTOML[:strings.Index(minimalTOML, "[jobs")],
			func(c Config) bool { return len(c.GitHub) == 0 && len(c.Pool.Compute) == 1 },
		},
		"max of 0": {
			replace(t, minimalYAML, "max: 8 => max: 0"),
			replace(t, minimalTOML, "max = 8 => max = 0"),
			func(c Config) bool { return c.Pool.Compute["london"].Max == 0 },
		},
		"no group": {
			replace(t, minimalYAML, "      group: vmgrp_example\n => "),
			replace(t, minimalTOML, "group = \"vmgrp_example\"\n => "),
			func(c Config) bool { return c.Krystal["london"].Group == "" },
		},
		"a group": {minimalYAML, minimalTOML, func(c Config) bool {
			return c.Krystal["london"].Group == "vmgrp_example"
		}},
		"discover": {
			replace(t, minimalYAML, "repositories: [octo/alpha] => discover: octo\n"+
				"      discover_public: true\n      discover_interval: 2m"),
			replace(t, minimalTOML, `repositories = ["octo/alpha"] => discover = "octo"`+
				"\ndiscover_public = true\n"+`discover_interval = "2m"`),
			func(c Config) bool {
				g := c.GitHub["personal"]
				return g.Discover == "octo" && g.DiscoverPublic && g.DiscoverInterval == 2*time.Minute && len(g.Repositories) == 0
			},
		},
		"discover_public without an effect": {
			replace(t, minimalYAML, "client_id: Iv1.example => client_id: Iv1.example\n      discover_public: false"),
			replace(t, minimalTOML, "client_id => discover_public = false\nclient_id"),
			func(c Config) bool { return !c.GitHub["personal"].DiscoverPublic },
		},
		"organization": {
			replace(t, minimalYAML, "repositories: [octo/alpha] => organization: octo\n      runner_group: Big Builders"),
			replace(t, minimalTOML, `repositories = ["octo/alpha"] => organization = "octo"`+"\nrunner_group = \"Big Builders\""),
			func(c Config) bool {
				g := c.GitHub["personal"]
				return g.Organization == "octo" && g.RunnerGroup == "Big Builders" && g.Discover == "" && len(g.Repositories) == 0
			},
		},
		"no health check": {minimalYAML, minimalTOML, func(c Config) bool { return !c.HealthAddress.IsValid() }},
		"health check": {
			"health: {address: 127.0.0.1:9180}\n" + minimalYAML,
			"[health]\naddress = \"127.0.0.1:9180\"\n" + minimalTOML,
			func(c Config) bool { return c.HealthAddress.String() == "127.0.0.1:9180" },
		},
		"health check on IPv6": {
			"health: {address: '[::]:65535'}\n" + minimalYAML,
			"[health]\naddress = \"[::]:65535\"\n" + minimalTOML,
			func(c Config) bool { return c.HealthAddress.String() == "[::]:65535" },
		},
		"IPv4 health check written as IPv6": {
			"health: {address: '[::ffff:127.0.0.1]:9180'}\n" + minimalYAML,
			"[health]\naddress = \"[::ffff:127.0.0.1]:9180\"\n" + minimalTOML,
			func(c Config) bool { return c.HealthAddress.String() == "127.0.0.1:9180" },
		},
		"a name that looks like a number": {
			strings.ReplaceAll(minimalYAML, "london", `"2404"`),
			strings.ReplaceAll(strings.ReplaceAll(minimalTOML, `"london"`, `"2404"`), "london", "2404"),
			func(c Config) bool { return c.Pool.Compute["2404"].Max == 8 },
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir := secrets(t)
			for file, content := range map[string]string{"a.yaml": tt.yaml, "a.toml": tt.toml} {
				cfg, _, problem := load(t, filepath.Join(dir, file), content)
				if problem != "" || !tt.check(cfg) {
					t.Errorf("%s: config = %+v, error = %s", file, cfg, problem)
				}
			}
		})
	}
}

var lineNumber = regexp.MustCompile(`line [0-9]+:`)

func TestProblems(t *testing.T) {
	const number, atLeast0 = "must be a whole number", "must be a whole number of at least 0"
	const text, duration = "must be text", "must be a duration"
	for name, tt := range map[string]struct {
		yaml, toml string // changes of the minimal configs, or empty
		want       string // the whole error
	}{
		"unknown at the top": {
			"ssh: => sshd: {}\nssh:", "[ssh] => [sshd]\n[ssh]", `FILE: unknown setting "sshd"`,
		},
		"unknown in ssh": {
			"key_file: ssh_key => key_file: ssh_key\n  keys: x", "[ssh] => [ssh]\nkeys = 1", `ssh: unknown setting "keys"`,
		},
		"unknown in the pool": {
			"compute:\n => pool: {interval: 1s}\ncompute:\n", "[ssh] => [pool]\ninterval = \"1s\"\n[ssh]", `pool: unknown setting "interval"`,
		},
		"unknown in the health check": {
			"ssh: => health: {address: '127.0.0.1:1', port: 1}\nssh:",
			"[ssh] => [health]\naddress = \"127.0.0.1:1\"\nport = 1\n[ssh]", `health: unknown setting "port"`,
		},
		"no address for the health check": {
			"ssh: => health: {}\nssh:", "[ssh] => [health]\n[ssh]", "health.address: is missing",
		},
		"unknown in a compute config": {
			"max: 8 => max: 8\n    maxx: 8", "max = 8 => max = 8\nmaxx = 8", `compute.london: unknown setting "maxx"`,
		},
		"unknown in krystal": {
			"group: => groups: x\n      group:", "group = => groups = 1\ngroup =", `compute.london.krystal: unknown setting "groups"`,
		},
		"unknown in a variant": {
			"disk_template => size: 1, disk_template", "disk_template => size = 1, disk_template",
			`compute.london.krystal.variants.small: unknown setting "size"`,
		},
		"unknown in a jobs provider": {
			"    github: =>     gitlab: {}\n    github:", "[jobs.personal.github] => [jobs.personal.gitlab]\n[jobs.personal.github]",
			`jobs.personal: unknown setting "gitlab"`,
		},
		"unknown in github": {
			"client_id: => Client: x\n      client_id:", "client_id = => Client = 1\nclient_id =",
			`jobs.personal.github: unknown setting "Client"`,
		},
		"unknown in a runner set": {
			"        targets: =>         labels: []\n        targets:", "targets = => labels = []\ntargets =",
			`jobs.personal.runner_sets.linux: unknown setting "labels"`,
		},
		"unknown in a target": {
			"variant: small} => variant: small, x: 1}", `variant = "small"} => variant = "small", x = 1}`,
			`jobs.personal.runner_sets.linux.targets[0]: unknown setting "x"`,
		},
		"wrong case": {
			"max: 8 => Max: 8", "max = 8 => Max = 8",
			"compute.london.max: is missing\n" + `compute.london: unknown setting "Max"`,
		},
		"a secret as a name": {
			"max: 8 => max: 8\n    canary1: 8", "max = 8 => max = 8\ncanary1 = 8", "compute.london: there is an unknown setting, " +
				"whose name is not shown because it could be a secret",
		},
		"a long name": {
			"max: 8 => max: 8\n    canaryabcdefghijklmnopqrs: 8", "max = 8 => max = 8\ncanaryabcdefghijklmnopqrs = 8",
			"compute.london: there is an unknown setting, whose name is not shown because it could be a secret",
		},

		"repeated": {"max: 8 => max: 8\n    max: 9", "max = 8 => max = 8\nmax = 9", "FILE: line N: a setting is there twice"},
		"repeated table": {
			"jobs:\n => ssh: {}\njobs:\n", "[jobs.personal.github] => [ssh]\n[jobs.personal.github]", "FILE: line N: a setting is there twice",
		},

		"a float":        {"max: 8 => max: 8.0", "max = 8 => max = 8.0", "compute.london.max: " + atLeast0},
		"a large number": {"max: 8 => max: 99999999999999999999", "", "compute.london.max: " + atLeast0},
		"text as a number": {
			`max: 8 => max: "canary"`, `max = 8 => max = "canary"`, "compute.london.max: " + atLeast0,
		},
		"a boolean as a number": {"max: 8 => max: true", "max = 8 => max = true", "compute.london.max: " + atLeast0},
		"a negative max":        {"max: 8 => max: -1", "max = 8 => max = -1", "compute.london.max: " + atLeast0},
		"max of 0 in a set": {
			"        targets: =>         max: 0\n        targets:", "targets = => max = 0\ntargets =",
			"jobs.personal.runner_sets.linux.max: " + number + " of at least 1",
		},
		"a negative min": {
			"        targets: =>         min: -1\n        targets:", "targets = => min = -1\ntargets =",
			"jobs.personal.runner_sets.linux.min: " + atLeast0,
		},
		"port 0": {
			"  allowed_sources =>   port: 0\n  allowed_sources", "allowed_sources => port = 0\nallowed_sources",
			"ssh.port: " + number + " from 1 to 65535",
		},
		"port 65536": {
			"  allowed_sources =>   port: 65536\n  allowed_sources", "allowed_sources => port = 65536\nallowed_sources",
			"ssh.port: " + number + " from 1 to 65535",
		},
		"null as a value": {"max: 8 => max:", "", "compute.london.max: " + atLeast0},
		"null as a table": {"jobs: => pool:\njobs:", "", "pool: must be a table, which is a mapping in YAML"},
		"a secret as a table": {
			"small: {package: example-small, disk_template: ubuntu} => small: canary",
			`small = {package = "example-small", disk_template = "ubuntu"} => small = "canary"`,
			"compute.london.krystal.variants.small: must be a table, which is a mapping in YAML\n" +
				`jobs.personal.runner_sets.linux.targets[0]: the compute config "london" has no variant "small"`,
		},
		"a date as text": {
			"group: vmgrp_example => group: 2026-01-02", `group = "vmgrp_example" => group = 2026-01-02`,
			"compute.london.krystal.group: " + text + "; put it in quotes if it looks like something else",
		},
		"a number as text": {
			"group: vmgrp_example => group: 1234", `group = "vmgrp_example" => group = 1234`,
			"compute.london.krystal.group: " + text + "; put it in quotes if it looks like something else",
		},
		"empty text": {
			`group: vmgrp_example => group: ""`, `group = "vmgrp_example" => group = ""`, "compute.london.krystal.group: is empty",
		},
		"a secret as a list": {
			"repositories: [octo/alpha] => repositories: canary", `repositories = ["octo/alpha"] => repositories = "canary"`,
			"jobs.personal.github.repositories: must be a list",
		},
		"a number in a list": {
			"[octo/alpha] => [octo/alpha, 1]", `["octo/alpha"] => ["octo/alpha", 1]`,
			"jobs.personal.github.repositories[1]: " + text + "; put it in quotes if it looks like something else",
		},
		"text as a boolean": {
			"client_id: => discover_public: yes\n      client_id:", "client_id = => discover_public = \"yes\"\nclient_id =",
			"jobs.personal.github.discover_public: must be true or false",
		},
		"a number as a duration": {
			"jobs:\n => pool: {max_idle: 60}\njobs:\n", "[ssh] => [pool]\nmax_idle = 60\n[ssh]",
			"pool.max_idle: " + duration + ` above zero in quotes, such as "10m" or "1h30m"`,
		},
		"a duration of zero": {
			"jobs:\n => pool: {max_idle: 0s}\njobs:\n", "[ssh] => [pool]\nmax_idle = \"0s\"\n[ssh]",
			"pool.max_idle: " + duration + ` above zero in quotes, such as "10m" or "1h30m"`,
		},
		"a source without a length": {
			"203.0.113.10/32 => canary", "203.0.113.10/32 => canary",
			"ssh.allowed_sources[0]: must be an address with the length of its prefix, such as 203.0.113.10/32",
		},

		"only sources without IPv4": {
			"[203.0.113.10/32] => ['2001:db8::/32', '::/0']", `["203.0.113.10/32"] => ["2001:db8::/32", "::/0"]`, "ssh.allowed_sources: " +
				"must have an IPv4 prefix, such as 203.0.113.10/32, because onejob reaches machines at Krystal over IPv4",
		},
		"a malformed source and one without IPv4": {
			"[203.0.113.10/32] => [canary, '2001:db8::/32']", `["203.0.113.10/32"] => ["canary", "2001:db8::/32"]`,
			"ssh.allowed_sources[0]: must be an address with the length of its prefix, such as 203.0.113.10/32",
		},
		"a number as a source": {
			"[203.0.113.10/32] => [1]", `["203.0.113.10/32"] => [1]`,
			"ssh.allowed_sources[0]: " + text + "; put it in quotes if it looks like something else",
		},
		"sources that are not a list": {
			"[203.0.113.10/32] => canary", `["203.0.113.10/32"] => "canary"`, "ssh.allowed_sources: must be a list",
		},

		"no ssh": {
			"ssh:\n  key_file: ssh_key\n  allowed_sources: [203.0.113.10/32]\n => ",
			"[ssh]\nkey_file = \"ssh_key\"\nallowed_sources = [\"203.0.113.10/32\"]\n => ", "ssh: is missing",
		},
		"no variant of that name": {
			"variant: small => variant: smal", `variant = "small" => variant = "smal"`,
			`jobs.personal.runner_sets.linux.targets[0]: the compute config "london" has no variant "smal"`,
		},
		"a wrong variant after a target that is not a table": {
			"- {compute: london, variant: small} => [canary, {compute: london, variant: smal}]",
			`[{compute = "london", variant = "small"}] => ["canary", {compute = "london", variant = "smal"}]`,
			"jobs.personal.runner_sets.linux.targets[0]: must be a table, which is a mapping in YAML\n" +
				`jobs.personal.runner_sets.linux.targets[1]: the compute config "london" has no variant "smal"`,
		},
		"no repositories": {
			"      repositories: [octo/alpha]\n => ", "repositories = [\"octo/alpha\"]\n => ", "jobs.personal.github: " +
				"needs repositories, discover or organization, to say what to serve",
		},
		// It was one in earlier versions.
		"discover as a boolean": {
			"repositories: [octo/alpha] => discover: true\n      discover_public: true\n      discover_interval: 2m",
			"repositories = [\"octo/alpha\"] => discover = true\ndiscover_public = true\ndiscover_interval = \"2m\"",
			"jobs.personal.github.discover: must be the name of the account whose repositories to serve, such as octo",
		},
		"discover as a number": {
			"repositories: [octo/alpha] => discover: 1", "repositories = [\"octo/alpha\"] => discover = 1",
			"jobs.personal.github.discover: " + text + "; put it in quotes if it looks like something else",
		},
		"an installation ID": {
			"client_id: => installation_id: 12345678\n      client_id:", "client_id = => installation_id = 12345678\nclient_id =",
			`jobs.personal.github: unknown setting "installation_id"`,
		},
		"an organization with other ways": {
			"client_id: => organization: octo\n      discover: octo\n      discover_public: true\n      discover_interval: 2m\n      client_id:",
			"client_id = => organization = \"octo\"\ndiscover = \"octo\"\ndiscover_public = true\ndiscover_interval = \"2m\"\nclient_id =",
			"jobs.personal.github.repositories: has no effect with organization\n" +
				"jobs.personal.github.discover: has no effect with organization\n" +
				"jobs.personal.github.discover_public: has no effect with organization\n" +
				"jobs.personal.github.discover_interval: has no effect with organization",
		},
		"an organization that is empty": {
			`repositories: [octo/alpha] => organization: ""`, `repositories = ["octo/alpha"] => organization = ""`,
			"jobs.personal.github.organization: is empty",
		},
		"a runner group without an organization": {
			"client_id: => runner_group: builders\n      client_id:", "client_id = => runner_group = \"builders\"\nclient_id =",
			"jobs.personal.github.runner_group: has no effect without organization",
		},
		"discover settings without discover": {
			"client_id: => discover_public: true\n      discover_interval: 90s\n      client_id:",
			"client_id = => discover_public = true\ndiscover_interval = \"90s\"\nclient_id =",
			"jobs.personal.github.discover_public: has no effect without discover\n" +
				"jobs.personal.github.discover_interval: has no effect without discover",
		},
		"both ways to give a secret": {
			"token_file: => token: canary\n      token_file:", "token_file = => token = \"canary\"\ntoken_file =",
			"compute.london.krystal.token: must not be there together with token_file",
		},
		"neither way to give a secret": {
			"      token_file: krystal_token\n => ", "token_file = \"krystal_token\"\n => ",
			"compute.london.krystal.token_file: is missing, and so is token",
		},
		"a secret of the wrong type": {
			"token_file: krystal_token => token: [canary]", `token_file = "krystal_token" => token = ["canary"]`,
			"compute.london.krystal.token: " + text + "; put it in quotes if it looks like something else",
		},
		"a name with special characters": {
			"      linux: =>       \"a.b c\": {}\n      linux:", "[jobs.personal.runner_sets.linux] => " +
				"[jobs.personal.runner_sets.\"a.b c\"]\n[jobs.personal.runner_sets.linux]",
			`jobs.personal.runner_sets."a.b c".targets: is missing`,
		},

		"an alias as a name": {
			"max: 8 => &m max: 1\n    *m : 80", "", "FILE: line N: aliases and merges are not supported",
		},
		"an alias as a value": {
			"max: 8\n => max: &m 8\n    x: *m\n", "", "FILE: line N: aliases and merges are not supported",
		},
		"a merge of an alias": {
			"small: {package: example-small, disk_template: ubuntu} => " +
				"small: &s {package: a, disk_template: b}\n        large: {<<: *s, package: c}", "",
			"FILE: line N: aliases and merges are not supported",
		},
		"a merge of a map": {
			"max: 8 => max: 8\n    <<: {max: 80}", "", "FILE: line N: aliases and merges are not supported",
		},
		"a merge with a number as a name": {
			"      linux: =>       <<: {2404: {}}\n      linux:", "", "FILE: line N: aliases and merges are not supported",
		},
		"a merge by its tag": {
			"max: 8 => max: 8\n    !!merge x: {max: 80}", "", "FILE: line N: aliases and merges are not supported",
		},
		"a repeated name in base64": {
			"max: 8 => max: 8\n    !!binary bWF4: 80", "", `compute.london: has a name that is not text; put it in quotes, such as "2404"`,
		},

		"a number as a name":  {"      linux: =>       2404: {}\n      linux:", "", `jobs.personal.runner_sets: has a name that is not text; put it in quotes, such as "2404"`},
		"null as a top name":  {"ssh:\n => ~: 1\nssh:\n", "", `FILE: has a name that is not text; put it in quotes, such as "2404"`},
		"a second document":   {"jobs:\n => ---\njobs:\n", "", "FILE: this is not one valid YAML document"},
		"a secret as a value": {"", `max = 8 => max = canary`, "FILE: line N: this is not valid TOML"},
		"a secret as an anchor": {
			"max: 8 => max: *canary", "", "FILE: line N: this is not valid YAML",
		},
		"a secret with an open quote": {
			`token_file: krystal_token => token: "canary`, `token_file = "krystal_token" => token = "canary`, "FILE: line N: this is not valid FORMAT",
		},
		"a secret with a wrong tag": {"max: 8 => max: !!int canary", "", "FILE: this is not one valid YAML document"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := secrets(t)
			for i, format := range []struct{ name, minimal, change string }{
				{"onejob.yaml", minimalYAML, tt.yaml}, {"onejob.toml", minimalTOML, tt.toml},
			} {
				if format.change == "" {
					continue
				}
				path := filepath.Join(dir, format.name)
				_, _, got := load(t, path, replace(t, format.minimal, format.change))
				want := strings.ReplaceAll(tt.want, "FILE", path)
				want = strings.ReplaceAll(want, "FORMAT", []string{"YAML", "TOML"}[i])
				got = lineNumber.ReplaceAllString(got, "line N:")
				if got != want {
					t.Errorf("%s: error = %s\nwant %s", format.name, got, want)
				}
			}
		})
	}
}

func TestHealthAddressProblems(t *testing.T) {
	const want = "health.address: must be an IP address with a port, such as 127.0.0.1:9180 or [::1]:9180"
	for _, address := range []string{
		"127.0.0.1", ":9180", "localhost:9180", "127.0.0.1:0", "127.0.0.1:65536", "127.0.0.1:http", "::1:9180", "127.0.0.1:9180/",
	} {
		_, _, problem := load(t, filepath.Join(secrets(t), "a.yaml"), "health: {address: '"+address+"'}\n"+minimalYAML)
		if !strings.HasSuffix(problem, want) || strings.Contains(problem, "\n") {
			t.Errorf("%q: error = %s", address, problem)
		}
	}
}

// Someone can paste a private key into the wrong setting.
func TestPrivateKeyInOtherSetting(t *testing.T) {
	const problem = ": must be one line of text, and not a private key"
	const start, end = "-----BEGIN PRIVATE KEY-----", "-----END PRIVATE KEY-----"
	dir := secrets(t)
	for change, setting := range map[string]string{
		"key_file: ssh_key => key_file: KEY":                       "ssh.key_file",
		"[203.0.113.10/32] => [KEY]":                               "ssh.allowed_sources[0]",
		"token_file: krystal_token => token_file: KEY":             "compute.london.krystal.token_file",
		"group: vmgrp_example => group: KEY":                       "compute.london.krystal.group",
		"package: example-small => package: KEY":                   "compute.london.krystal.variants.small.package",
		"client_id: Iv1.example => client_id: KEY":                 "jobs.personal.github.client_id",
		"[octo/alpha] => [octo/alpha, KEY]":                        "jobs.personal.github.repositories[1]",
		"repositories: [octo/alpha] => discover: KEY":              "jobs.personal.github.discover",
		"        targets: =>         image: KEY\n        targets:": "jobs.personal.runner_sets.linux.image",
		"{compute: london, => {compute: KEY,":                      "jobs.personal.runner_sets.linux.targets[0].compute",
		"variant: small} => variant: KEY}":                         "jobs.personal.runner_sets.linux.targets[0].variant",
	} {
		for form, key := range map[string]string{
			"lines":                `"` + start + `\ncanary\n` + end + `\n"`,
			"lines without a head": `"canary\ncanary"`,
			"carriage returns":     `"canary\rcanary"`,
			// YAML turns these line breaks into spaces.
			"folded": start + "\n            canary\n            " + end,
		} {
			content := replace(t, minimalYAML, strings.Replace(change, "KEY", key, 1))
			if _, _, got := load(t, filepath.Join(dir, "onejob.yaml"), content); got != setting+problem {
				t.Errorf("%s: error = %s\nwant %s", form, got, setting+problem)
			}
		}
	}
}

func TestPrivateKeyAsName(t *testing.T) {
	const problem = ": has a name that is not one line of text, or that is a private key"
	dir := secrets(t)
	for change, table := range map[string]string{
		"compute:\n => compute:\n  KEY: {}\n":                 "compute",
		"small: {package => KEY: {}\n        small: {package": "compute.london.krystal.variants",
		"jobs:\n => jobs:\n  KEY: {}\n":                       "jobs",
		"      linux:\n =>       KEY: {}\n      linux:\n":     "jobs.personal.runner_sets",
	} {
		for _, key := range []string{`"-----BEGIN PRIVATE KEY----- canary"`, `"canary\ncanary"`, `"canary\rcanary"`} {
			content := replace(t, minimalYAML, strings.Replace(change, "KEY", key, 1))
			if _, _, got := load(t, filepath.Join(dir, "onejob.yaml"), content); got != table+problem {
				t.Errorf("error = %s\nwant %s", got, table+problem)
			}
		}
	}
}

func TestLineOfProblem(t *testing.T) {
	dir := secrets(t)
	for name, tt := range map[string]struct{ file, content string }{
		"YAML syntax":   {"a.yaml", "ssh:\n  port: 22\n  key: *canary\n"},
		"YAML alias":    {"c.yaml", "ssh: &canary\n  port: 22\n  key: *canary\n"},
		"YAML merge":    {"d.yaml", "ssh:\n  port: 22\n  <<: {port: 80}\n"},
		"YAML repeated": {"b.yaml", "ssh:\n  port: 22\n  port: 22\n"},
		"TOML syntax":   {"a.toml", "[ssh]\nport = 22\nkey = canary\n"},
		"TOML repeated": {"b.toml", "[ssh]\nport = 22\nport = 22\n"},
	} {
		if _, _, got := load(t, filepath.Join(dir, tt.file), tt.content); !strings.Contains(got, ": line 3: ") {
			t.Errorf("%s: error = %s, want line 3", name, got)
		}
	}
}

// All problems are there at once, and always in the same order.
func TestSeveralProblems(t *testing.T) {
	want := strings.Join([]string{
		"ssh.allowed_sources: is missing",
		"compute.b.max: is missing",
		"compute.b.krystal: is missing",
		"compute.c.max: is missing",
		"compute.c.krystal: is missing",
		`compute.c: unknown setting "x"`,
		`compute.c: unknown setting "y"`,
		"jobs: is missing",
	}, "\n")
	path := filepath.Join(secrets(t), "onejob.yaml")
	for range 20 {
		if _, _, got := load(t, path, "ssh: {key_file: ssh_key}\ncompute: {c: {y: 1, x: 1}, b: {}}\n"); got != want {
			t.Fatalf("error = %s\nwant %s", got, want)
		}
	}
}

func TestFileProblems(t *testing.T) {
	dir := secrets(t)
	for name, tt := range map[string]struct{ file, content, want string }{
		"empty YAML":       {"a.yaml", "", "the file is empty"},
		"empty TOML":       {"a.toml", " \n", "the file is empty"},
		"only a comment":   {"b.yaml", "# nothing\n", "this is not one valid YAML document"},
		"a list":           {"c.yaml", "- canary\n", "must be a table, which is a mapping in YAML"},
		"text":             {"d.yaml", "canary", "must be a table, which is a mapping in YAML"},
		"another ending":   {"a.json", "{}", "the name must end in .yaml, .yml or .toml"},
		"no ending":        {"config", "", "the name must end in .yaml, .yml or .toml"},
		"not UTF-8":        {"e.yaml", "canary: \xff\xfe", "this is not one valid YAML document"},
		"no compute":       {"f.yaml", replace(t, minimalYAML, "compute:\n => compute: {}\ncomputer:\n"), "compute: must have at least one entry"},
		"no compute, TOML": {"f.toml", "compute = {}\njobs = {}\n", "compute: must have at least one entry"},
	} {
		t.Run(name, func(t *testing.T) {
			if _, _, got := load(t, filepath.Join(dir, tt.file), tt.content); !strings.Contains(got, tt.want) {
				t.Errorf("error = %s, want %q", got, tt.want)
			}
		})
	}
	for name, path := range map[string]string{"missing": "missing.yaml", "directory": "."} {
		if _, _, err := Load(filepath.Join(dir, path)); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

func TestSecretFiles(t *testing.T) {
	const relative = "; a relative path starts at the directory of the config file"
	long := strings.Repeat("canary", 100)
	for name, tt := range map[string]struct {
		prepare func(t *testing.T, dir string)
		path    string // in place of the file with the token
		want    string // the error, or empty if the token is found
	}{
		"in another directory": {func(t *testing.T, dir string) {
			if err := os.Mkdir(filepath.Join(dir, "sub"), 0o700); err != nil {
				t.Fatal(err)
			}
			write(t, filepath.Join(dir, "sub", "token"), "canary-krystal_token", 0o600)
		}, "sub/token", ""},
		"behind a link": {func(t *testing.T, dir string) {
			if err := os.Symlink("krystal_token", filepath.Join(dir, "link")); err != nil {
				t.Fatal(err)
			}
		}, "link", ""},
		"missing":                                {nil, "missing", "the file does not exist" + relative},
		"a broken link":                          {func(t *testing.T, dir string) { _ = os.Symlink("nowhere", filepath.Join(dir, "link")) }, "link", "the file does not exist" + relative},
		"a directory":                            {nil, ".", "this is not a regular file" + relative},
		"empty":                                  {func(t *testing.T, dir string) { write(t, filepath.Join(dir, "empty"), " \n", 0o600) }, "empty", "the file is empty"},
		"the secret itself":                      {nil, "canary/x", "the file does not exist" + relative},
		"the secret itself, too long for a path": {nil, long, "the file cannot be read" + relative},
		"the secret itself, in several lines":    {nil, `-----BEGIN-----\ncanary\n-----END-----\n`, "must be one line of text, and not a private key"},
		"without permission": {func(t *testing.T, dir string) {
			write(t, filepath.Join(dir, "secret"), canary, 0)
			if os.Geteuid() == 0 {
				t.Skip("root can read everything")
			}
		}, "secret", "there is no permission to read the file" + relative},
	} {
		t.Run(name, func(t *testing.T) {
			dir := secrets(t)
			if tt.prepare != nil {
				tt.prepare(t, dir)
			}
			content := replace(t, minimalYAML, `token_file: krystal_token => token_file: "`+tt.path+`"`)
			cfg, _, got := load(t, filepath.Join(dir, "onejob.yaml"), content)
			want := tt.want
			if want != "" {
				want = "compute.london.krystal.token_file: " + want
			}
			if got != want {
				t.Errorf("error = %s\nwant %s", got, want)
			}
			if token := cfg.Krystal["london"].Token; want == "" && token != "canary-krystal_token" {
				t.Errorf("token = %q", token)
			}
		})
	}

	t.Run("the SSH key", func(t *testing.T) {
		dir := secrets(t)
		_, _, got := load(t, filepath.Join(dir, "onejob.yaml"), replace(t, minimalYAML, "key_file: ssh_key => key_file: missing"))
		if !strings.Contains(got, "ssh.key_file: the file does not exist") ||
			!strings.Contains(got, "ssh-keygen -t ed25519 -N '' -f FILE") || !strings.Contains(got, "restore the lost key") {
			t.Errorf("error = %s, want how to create a key", got)
		}
		if entries, _ := os.ReadDir(dir); len(entries) != 4 {
			t.Errorf("%d files, want only the config and the 3 secrets", len(entries))
		}
	})
}

func TestModes(t *testing.T) {
	inline := replace(t, minimalYAML, "token_file: krystal_token => token: canary")
	for name, tt := range map[string]struct {
		content             string
		config, token, both os.FileMode // both is the mode of the files of the other secrets
		want                []string    // the files with a warning
	}{
		"only the owner":             {inline, 0o600, 0o600, 0o600, nil},
		"the group reads":            {minimalYAML, 0o640, 0o640, 0o440, nil},
		"others read":                {minimalYAML, 0o600, 0o644, 0o600, []string{"krystal_token"}},
		"the group writes":           {minimalYAML, 0o600, 0o660, 0o600, []string{"krystal_token"}},
		"a config without a secret":  {minimalYAML, 0o644, 0o600, 0o600, nil},
		"a config with a secret":     {inline, 0o644, 0o644, 0o600, []string{"onejob.yaml"}},
		"every file, but the config": {minimalYAML, 0o666, 0o604, 0o601, []string{"ssh_key", "krystal_token", "github.pem"}},
	} {
		t.Run(name, func(t *testing.T) {
			dir := secrets(t)
			path := filepath.Join(dir, "onejob.yaml")
			write(t, path, tt.content, tt.config)
			for file, mode := range map[string]os.FileMode{"krystal_token": tt.token, "ssh_key": tt.both, "github.pem": tt.both} {
				if err := os.Chmod(filepath.Join(dir, file), mode); err != nil {
					t.Fatal(err)
				}
			}
			_, warnings, err := Load(path)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.EqualFunc(warnings, tt.want, func(warning, file string) bool {
				return strings.HasPrefix(warning, filepath.Join(dir, file)+" ") && strings.Contains(warning, "chmod")
			}) {
				t.Errorf("warnings = %q, want one for each of %q", warnings, tt.want)
			}
		})
	}
}

// The lock is on the file that has the key.
func TestKeyInConfig(t *testing.T) {
	path := filepath.Join(secrets(t), "onejob.yaml")
	cfg, _, problem := load(t, path, replace(t, minimalYAML, `key_file: ssh_key => key: "canary\n"`))
	if problem != "" || cfg.KeyFile != path || cfg.SSH.Key != canary {
		t.Errorf("key %q in %s, error = %s", cfg.SSH.Key, cfg.KeyFile, problem)
	}
}

// A file that several compute configs share needs only one warning.
func TestSharedSecretFile(t *testing.T) {
	dir := secrets(t)
	if err := os.Chmod(filepath.Join(dir, "krystal_token"), 0o644); err != nil {
		t.Fatal(err)
	}
	start, end := strings.Index(minimalYAML, "  london:"), strings.Index(minimalYAML, "jobs:")
	second := strings.Replace(minimalYAML[start:end], "london:", "paris:", 1)
	_, warnings, problem := load(t, filepath.Join(dir, "onejob.yaml"), minimalYAML[:end]+second+minimalYAML[end:])
	if problem != "" || len(warnings) != 1 {
		t.Errorf("warnings = %q, error = %s, want one warning", warnings, problem)
	}
}
