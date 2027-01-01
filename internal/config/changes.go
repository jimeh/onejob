package config

import (
	"maps"
	"reflect"
	"slices"
	"strings"
)

// section is the value of a setting that is there because the config file has an entry of
// that name. All settings below it come and go with it.
type section struct{}

// Changes returns the paths of the settings that differ between two configs, sorted. An
// entry that only one of them has is a single path. It never shows a value, because that
// can be a secret. A file with a secret counts if its content differs.
func Changes(old, next Config) []string {
	before, after := old.settings(), next.settings()
	all := maps.Clone(before)
	maps.Copy(all, after)
	var changes, entries []string
	for _, path := range slices.Sorted(maps.Keys(all)) {
		if slices.ContainsFunc(entries, func(above string) bool { return strings.HasPrefix(path, above+".") }) {
			continue
		}
		_, had := before[path]
		_, has := after[path]
		switch {
		case !had:
			changes = append(changes, path+" (new)")
			entries = append(entries, path)
		case !has:
			changes = append(changes, path+" (removed)")
			entries = append(entries, path)
		case !reflect.DeepEqual(before[path], after[path]):
			changes = append(changes, path)
		}
	}
	return changes
}

// settings returns the values by the path of their setting. Those that are optional are
// there too, so only entries can be missing.
func (cfg Config) settings() map[string]any {
	s := map[string]any{
		"ssh.key":             cfg.SSH.Key,
		"ssh.key_file":        cfg.KeyFile,
		"ssh.allowed_sources": cfg.SSH.AllowedSources,
		"ssh.port":            cfg.SSH.Port,
		"pool.ready_timeout":  cfg.Pool.ReadyTimeout,
		"pool.max_idle":       cfg.Pool.MaxIdle,
		"pool.max_lifetime":   cfg.Pool.MaxLifetime,
		"health.address":      cfg.HealthAddress,
	}
	for name, c := range cfg.Krystal {
		path := join("compute", name)
		s[path] = section{}
		s[path+".max"] = cfg.Pool.Compute[name].Max
		path += ".krystal"
		s[path+".token"] = c.Token
		s[path+".organization"] = c.Organization
		s[path+".group"] = c.Group
		s[path+".data_center"] = c.DataCenter
		s[path+".network"] = c.Network
		for name, v := range c.Variants {
			path := join(path+".variants", name)
			s[path] = section{}
			s[path+".package"] = v.Package
			s[path+".disk_template"] = v.DiskTemplate
		}
	}
	for name, c := range cfg.GitHub {
		path := join("jobs", name)
		s[path] = section{}
		for name, set := range cfg.Pool.Jobs[name].RunnerSets {
			path := join(path+".runner_sets", name)
			s[path] = section{}
			s[path+".image"] = c.RunnerSets[name].Image
			s[path+".min"] = set.Min
			s[path+".max"] = set.Max
			s[path+".targets"] = set.Targets
		}
		path += ".github"
		s[path+".client_id"] = c.ClientID
		s[path+".private_key"] = c.PrivateKey
		s[path+".repositories"] = c.Repositories
		s[path+".discover"] = c.Discover
		s[path+".discover_public"] = c.DiscoverPublic
		s[path+".discover_interval"] = c.DiscoverInterval
		s[path+".organization"] = c.Organization
		s[path+".runner_group"] = c.RunnerGroup
	}
	return s
}
