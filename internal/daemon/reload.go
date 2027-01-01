package daemon

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"maps"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/jimeh/onejob/internal/access/ssh"
	"github.com/jimeh/onejob/internal/config"
)

var errOtherKey = errors.New("ssh: the key is another one, and only a restart can change it, " +
	"because onejob does not recognize its machines with another key")

// reload loads the config again and applies what has changed. It returns the parts that
// have to run now.
//
// Everything that can fail comes first, so a config that is refused has no effect at all.
// Nothing waits for a service, so onejob can still stop at once.
func (d *Daemon) reload(
	ctx context.Context, load func() (config.Config, []string, error),
) (added *parts) {
	added = newParts()
	if ctx.Err() != nil {
		return added // It came together with the signal.
	}
	cfg, warnings, err := load()
	for _, warning := range warnings {
		d.log.Warn(warning)
	}
	if err != nil {
		d.refuse(err)
		return added
	}
	next, err := build(cfg, d.log)
	if err != nil {
		d.refuse(err)
		return added
	}
	if !bytes.Equal(next.access.PublicKey(), d.parts.access.PublicKey()) {
		d.refuse(errOtherKey)
		return added
	}
	// The file can be another one even if the settings are the same.
	key, err := d.lock(cfg.KeyFile)
	if err != nil {
		d.refuse(err)
		return added
	}
	if reflect.DeepEqual(next.config, d.parts.config) {
		d.log.Info("the config was read again, and nothing changed")
		d.noteReload()
	} else if !d.apply(ctx, next, added) {
		d.release(key)
		return added
	}
	key, d.key = d.key, key
	d.release(key)
	return added
}

// refuse logs each problem of a config that is not used, and keeps them for the status.
func (d *Daemon) refuse(err error) {
	var problems []string
	for line := range strings.Lines(err.Error()) {
		problem := strings.TrimSpace(line)
		d.log.Error("the new config is not used, and the old one stays in use", "error", problem)
		problems = append(problems, problem)
	}
	d.shown.update(func(f *facts) { f.refused, f.refusal = time.Now(), problems })
}

// noteReload notes that the parts of the last config are in use.
func (d *Daemon) noteReload() {
	d.shown.update(func(f *facts) {
		f.reloaded, f.refused, f.refusal = time.Now(), time.Time{}, nil
		f.config = d.parts.pool
	})
}

// apply makes the next parts the ones in use, and puts those that have to run now into
// added. What did not change goes on as it is. It returns false if nothing has changed,
// because the pool refused the config or onejob stops.
func (d *Daemon) apply(ctx context.Context, next, added *parts) bool {
	old := d.parts
	if sameAccess(next.config.SSH, old.config.SSH) {
		next.access = old.access // Only this one can use the idle machines that it has claimed.
	}
	for name, c := range next.compute {
		if running := old.compute[name]; running != nil && reflect.DeepEqual(running.settings, c.settings) {
			next.compute[name] = running
		} else {
			added.compute[name] = c
		}
	}
	var updates []func()
	for name, j := range next.jobs {
		known := d.providers[name]
		if known == nil {
			added.jobs[name] = j
			continue
		}
		if old.jobs[name] == nil || !reflect.DeepEqual(known.settings, j.settings) {
			provider := j.provider
			updates = append(updates, func() { known.provider.Update(provider) })
		}
		j.provider = known.provider
	}
	for name, j := range old.jobs {
		if next.jobs[name] == nil {
			updates = append(updates, j.provider.Retire)
		}
	}
	for name, c := range added.compute {
		if last := d.drivers[name]; last != nil && place(last.settings) == place(c.settings) {
			updates = append(updates, func() { c.driver.Succeed(last.driver) })
		}
	}
	next.connect()

	if ctx.Err() != nil {
		*added = *newParts()
		return false
	}
	err := d.pool.Reconfigure(next.pool, func() {
		for _, update := range updates {
			update()
		}
	})
	if err != nil {
		*added = *newParts()
		d.refuse(err)
		return false
	}
	for name, c := range old.compute {
		if next.compute[name] != c {
			c.stop()
		}
	}
	maps.Copy(d.drivers, next.compute)
	maps.Copy(d.providers, next.jobs)
	d.parts = next
	d.noteReload()
	d.log.Info("the new config is in use", "changed", strings.Join(config.Changes(old.config, next.config), ", "))
	return true
}

// sameAccess ignores the key, which was compared before.
func sameAccess(a, b ssh.Config) bool {
	return slices.Equal(a.AllowedSources, b.AllowedSources) &&
		cmp.Or(a.Port, ssh.DefaultPort) == cmp.Or(b.Port, ssh.DefaultPort)
}
