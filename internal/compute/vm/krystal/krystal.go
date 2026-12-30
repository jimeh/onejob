// Package krystal creates and deletes virtual machines at Krystal Cloud.
package krystal

import (
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/krystal/go-katapult"

	"github.com/jimeh/onejob/internal/compute"
	"github.com/jimeh/onejob/internal/compute/vm"
)

const (
	// requestTimeout limits one request, so that one that hangs does not use up
	// the time of the whole call.
	requestTimeout = 30 * time.Second
	// pollInterval is the time between two looks at a machine.
	pollInterval = 10 * time.Second
	// buildTime is how long a machine may still be building. After that, it is
	// what its state says, so that a build that hangs cannot keep it forever.
	buildTime = 5 * time.Minute
	// noteLifetime is longer than buildTime, because nobody needs a note about an
	// older machine.
	noteLifetime = 10 * time.Minute
)

// Config is the configuration of a Driver.
type Config struct {
	// Name is the name of the compute config.
	Name string
	// Token is an API token. It cannot be limited to a group, so onejob should
	// have an organization of its own.
	Token string
	// Organization is the ID of the organization.
	Organization string
	// Group is the ID of the virtual machine group, which must not contain
	// anything else. It needs a security group.
	Group string
	// DataCenter is a permalink, such as uk-lon-01.
	DataCenter string
	// Network is the permalink of the public network, such as uk-lon-01-public.
	Network string
	// Variants holds the kinds of machines by name. There may be none, because a
	// config that is being emptied still lists and deletes its machines.
	Variants map[string]Variant
}

// Variant is a kind of machine.
type Variant struct {
	// Package is the permalink of the package, which sets the size.
	Package string
	// DiskTemplate is the permalink of the disk template.
	DiskTemplate string
}

// Driver implements vm.Driver for Krystal Cloud.
type Driver struct {
	cfg    Config
	client *katapult.Client

	mu    sync.Mutex
	notes map[string]note // by the name of the machine
}

var _ vm.Driver = (*Driver)(nil)

// New returns a driver for one compute config. It makes no request.
func New(cfg Config) (*Driver, error) {
	return newDriver(cfg, http.DefaultTransport)
}

func newDriver(cfg Config, transport http.RoundTripper) (*Driver, error) {
	if err := cfg.validate(); err != nil {
		return nil, fmt.Errorf("krystal: %w", err)
	}
	cfg.Variants = maps.Clone(cfg.Variants)
	client, err := katapult.New(
		katapult.WithAPIKey(cfg.Token),
		katapult.WithUserAgent("onejob"),
		katapult.WithHTTPClient(&http.Client{
			Transport: transport,
			Timeout:   requestTimeout,
			// Following a redirect could send the request for a machine twice.
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}),
	)
	if err != nil {
		return nil, fmt.Errorf("krystal: %w", err)
	}
	return &Driver{cfg: cfg, client: client, notes: make(map[string]note)}, nil
}

func (c Config) validate() error {
	for _, field := range []struct{ name, value string }{
		{"name", c.Name},
		{"token", c.Token},
		{"organization", c.Organization},
		{"group", c.Group},
		{"data center", c.DataCenter},
		{"network", c.Network},
	} {
		if field.value == "" {
			return fmt.Errorf("the %s is empty", field.name)
		}
	}
	if strings.ContainsFunc(c.Token, unicode.IsSpace) {
		return errors.New("the token contains white space")
	}
	for name, variant := range c.Variants {
		switch {
		case name == "":
			return errors.New("the name of a variant is empty")
		case variant.Package == "":
			return fmt.Errorf("the package of variant %q is empty", name)
		case variant.DiskTemplate == "":
			return fmt.Errorf("the disk template of variant %q is empty", name)
		}
	}
	return nil
}

// owns reports whether a machine belongs to the compute config. The group alone
// does not prove it, because someone can put another machine there.
func (d *Driver) owns(v virtualMachine) bool {
	return v.Group != nil && v.Group.ID == d.cfg.Group && compute.IsName(d.cfg.Name, v.Hostname)
}

// convert returns what Krystal said about a machine in an answer to a request
// that began at that time.
func (d *Driver) convert(v virtualMachine, began time.Time) vm.Machine {
	m := vm.Machine{
		ID:        v.ID,
		Name:      v.Hostname,
		CreatedAt: time.Unix(v.CreatedAt, 0),
	}
	m.State = d.state(m, v.State, began)
	for _, ip := range v.IPAddresses {
		if address, err := netip.ParseAddr(ip.Address); err == nil && address.Is4() {
			m.Address = address
			break
		}
	}
	return m
}

func (d *Driver) state(m vm.Machine, state string, began time.Time) compute.State {
	switch state {
	case "stopped":
		// A machine that has not booted yet is stopped too. What another call saw
		// after this one began does not count, because this answer can be older.
		n := d.note(m.Name)
		if n.bootedBefore(began) || !n.young(m, began) {
			return compute.StateStopped
		}
		return compute.StatePending
	case "started":
		d.noteBooted(m.Name)
		return compute.StateRunning
	case "failed":
		d.noteBooted(m.Name)
		return compute.StateStopped
	case "allocating", "allocated", "starting", "resetting", "migrating",
		"stopping", "shutting_down", "transferring", "orphaned":
		d.noteBooted(m.Name)
		return compute.StatePending
	}
	// A state that is not documented could come before a machine boots.
	return compute.StatePending
}

// note is what this process knows about a machine that Krystal does not show. It
// only matters while the machine is young.
type note struct {
	added time.Time
	build string // the ID of its build, if this process requested it
	// booted is when the machine was first seen in another state than stopped.
	booted time.Time
}

func (n note) bootedBefore(t time.Time) bool {
	return !n.booted.IsZero() && n.booted.Before(t)
}

// young reports whether the machine may still be building at that time. The note
// must be old enough too, because a wrong clock can make a new machine look old.
func (n note) young(m vm.Machine, at time.Time) bool {
	return at.Sub(m.CreatedAt) < buildTime || at.Sub(n.added) < buildTime
}

func (d *Driver) note(name string) note {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.notes[name]
}

func (d *Driver) noteBuild(name, build string) {
	d.updateNote(name, func(n *note) { n.build = build })
}

func (d *Driver) noteBooted(name string) {
	d.updateNote(name, func(n *note) {
		if n.booted.IsZero() {
			n.booted = time.Now()
		}
	})
}

func (d *Driver) updateNote(name string, update func(*note)) {
	d.mu.Lock()
	defer d.mu.Unlock()
	n, ok := d.notes[name]
	if !ok {
		n.added = time.Now()
		maps.DeleteFunc(d.notes, func(_ string, old note) bool {
			return n.added.Sub(old.added) > noteLifetime
		})
	}
	update(&n)
	d.notes[name] = n
}
