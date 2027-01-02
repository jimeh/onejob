package config

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestChanges(t *testing.T) {
	dir := secrets(t)
	path := filepath.Join(dir, "onejob.yaml")
	data, err := os.ReadFile("../../docs/examples/onejob.yaml")
	if err != nil {
		t.Fatal(err)
	}
	before, _, _ := load(t, path, string(data))

	for _, tt := range []struct {
		change string // for replace
		want   []string
	}{
		{"", nil},
		{"# onejob as the machines see it => # another comment", nil},
		{"[203.0.113.10/32] => [203.0.113.11/32]", []string{"ssh.allowed_sources"}},
		{"port: 22 => port: 2222", []string{"ssh.port"}},
		{"ready_timeout: 10m => ready_timeout: 11m", []string{"pool.ready_timeout"}},
		{"max_idle: 4h => max_idle: 5h", []string{"pool.max_idle"}},
		{"max_lifetime: 12h => max_lifetime: 13h", []string{"pool.max_lifetime"}},
		{"max: 8 => max: 9", []string{"compute.london.max"}},
		{"token_file: krystal_token => token: canary", []string{"compute.london.krystal.token"}},
		{"organization: org_example => organization: org_other", []string{"compute.london.krystal.organization"}},
		{"data_center: uk-lon-01 => group: vmg_1\n      data_center: other", []string{
			"compute.london.krystal.data_center", "compute.london.krystal.group",
		}},
		{"network: uk-lon-01-public => network: other", []string{"compute.london.krystal.network"}},
		{"package: example-small => package: other", []string{"compute.london.krystal.variants.small.package"}},
		{
			"package: example-large\n          disk_template: templates/ubuntu-24-04-cloud => " +
				"package: example-large\n          disk_template: other",
			[]string{"compute.london.krystal.variants.large.disk_template"},
		},
		{
			"        small:\n =>         \"a.b\": {package: a, disk_template: b}\n        small:\n",
			[]string{`compute.london.krystal.variants."a.b" (new)`},
		},
		{
			"  london:\n =>   \"paris\": {max: 1, krystal: {token: canary, organization: o, data_center: d, network: n}}\n  london:\n",
			[]string{"compute.paris (new)"},
		},
		{"client_id: Iv1.example => client_id: other", []string{"jobs.personal.github.client_id"}},
		{"private_key_file: github.pem => private_key: canary", []string{"jobs.personal.github.private_key"}},
		{"[octo/alpha, octo/beta] => [octo/alpha]", []string{"jobs.personal.github.repositories"}},
		{
			"repositories: [octo/alpha, octo/beta] => discover: octo\n      discover_public: true\n      discover_interval: 2m",
			[]string{
				"jobs.personal.github.discover", "jobs.personal.github.discover_interval",
				"jobs.personal.github.discover_public", "jobs.personal.github.repositories",
			},
		},
		{"repositories: [octo/alpha, octo/beta] => organization: octo\n      runner_group: builders", []string{
			"jobs.personal.github.organization", "jobs.personal.github.repositories", "jobs.personal.github.runner_group",
		}},
		{"image: ghcr.io/jimeh/onejob-actions-runner:latest => image: other", []string{"jobs.personal.runner_sets.linux.image"}},
		{"min: 0 => min: 1", []string{"jobs.personal.runner_sets.linux.min"}},
		{"max: 6 => max: 7", []string{"jobs.personal.runner_sets.linux.max"}},
		{"          - { compute: london, variant: small }\n => ", []string{"jobs.personal.runner_sets.linux.targets"}},
		{"linux-large: => linux-other:", []string{
			"jobs.personal.runner_sets.linux-large (removed)", "jobs.personal.runner_sets.linux-other (new)",
		}},
		{"ssh: => health: {address: 127.0.0.1:9180}\nssh:", []string{"health.address"}},
		{"personal: => work:", []string{"jobs.personal (removed)", "jobs.work (new)"}},
	} {
		t.Run(tt.change, func(t *testing.T) {
			content := string(data)
			if tt.change != "" {
				content = replace(t, content, tt.change)
			}
			write(t, path, content, 0o600)
			after, _, err := Load(path)
			if err != nil {
				t.Fatal(err)
			}
			got := Changes(before, after)
			if !slices.Equal(got, tt.want) {
				t.Errorf("changes = %q, want %q", got, tt.want)
			}
			if strings.Contains(strings.Join(got, ""), canary) {
				t.Errorf("the changes have a secret: %q", got)
			}
		})
	}

	t.Run("the content of a file", func(t *testing.T) {
		write(t, filepath.Join(dir, "krystal_token"), canary+"-2", 0o600)
		after, _, _ := load(t, path, string(data))
		if got := Changes(before, after); !slices.Equal(got, []string{"compute.london.krystal.token"}) {
			t.Errorf("changes = %q, want the token", got)
		}
	})
}
