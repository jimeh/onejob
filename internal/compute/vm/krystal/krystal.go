// Package krystal creates and deletes virtual machines at Krystal Cloud.
package krystal

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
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
	// noteLifetime limits how long the driver remembers a build, and a machine that
	// it does not see. It is much longer than buildTime, because a machine can appear
	// long after it was requested.
	noteLifetime = time.Hour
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
	// Installation is the tag of the onejob installation, see
	// compute.InstallationTag. The driver recognizes its machines and groups by it.
	Installation string
	// Group is the ID of a virtual machine group, which must not contain anything
	// else. It needs a security group, and the driver changes neither of them. If it
	// is empty, the driver makes both groups itself.
	Group string
	// AllowedSources and Port are who may connect to the machines over SSH. The driver
	// only needs them for its own security group.
	AllowedSources []netip.Prefix
	Port           uint16
	// DataCenter is a permalink, such as uk-lon-01.
	DataCenter string
	// Network is the permalink of the public network, such as uk-lon-01-public.
	Network string
	// Variants holds the kinds of machines by name. There may be none, because a
	// config that is being emptied still lists and deletes its machines.
	Variants map[string]Variant
	// Logger is optional.
	Logger *slog.Logger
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
	// prepared is the result of the last attempt of this driver. It is guarded by
	// preparing.
	prepared prepared
	// These are for Problems, and mu guards them. groups is why the groups are not ready,
	// or nil. checks are those of Prepare, for what they found. accepted is when Krystal last
	// accepted a request for a machine of this driver, and acceptedFor is the same for each
	// variant. strangers are the names of machines of another installation in the last list.
	groups      *finding
	checks      []*check
	accepted    time.Time
	acceptedFor map[string]time.Time
	strangers   []string
	// memory is shared with the driver that this one succeeds, see Succeed.
	*memory
}

// memory is what the drivers of one compute config know and agree on.
type memory struct {
	// preparing has a value while an attempt to prepare the groups runs. Waiting for it
	// can be canceled, unlike for a mutex.
	preparing chan struct{}

	mu sync.Mutex
	// latest is the only driver that may change the groups and request machines.
	latest *Driver
	// requests has the driver of each request for a machine that is being sent. The
	// channel is closed when it has ended.
	requests map[chan struct{}]*Driver
	// changed is when the last change of the security group was sent, or when that
	// request ended. changes counts both, because two can have the same time.
	changed time.Time
	changes int
	// warned has when List last warned about the machines of another installation, by
	// its tag.
	warned map[string]time.Time
	// notes are by the ID of the machine.
	notes map[string]note
	// builds are those that this process requested. Each is there by the requested
	// name, and also by the ID of its machine once that is known.
	builds map[string]notedBuild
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
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}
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
	d := &Driver{cfg: cfg, client: client, acceptedFor: make(map[string]time.Time), memory: &memory{
		preparing: make(chan struct{}, 1), requests: make(map[chan struct{}]*Driver),
		warned: make(map[string]time.Time), notes: make(map[string]note), builds: make(map[string]notedBuild),
	}}
	d.latest = d
	return d, nil
}

// errSuperseded means that another driver has taken over.
var errSuperseded = errors.New("krystal: the config was replaced by a new one")

// Succeed makes this driver, which was not used yet, take over from another one of the same
// compute config, with the same organization and group. It waits for nothing.
//
// From then on, the old driver neither begins to change the groups nor requests a machine,
// so that the two cannot undo what the other one does. Everything else of it goes on, and
// both know what the other one saw.
func (d *Driver) Succeed(old *Driver) {
	old.mu.Lock()
	defer old.mu.Unlock()
	d.memory = old.memory
	d.latest = d
}

// superseded returns an error if another driver has taken over.
func (d *Driver) superseded() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.latest != d {
		return errSuperseded
	}
	return nil
}

// beginRequest notes that this driver sends a request for a machine, unless another one
// has taken over. The caller must call end after it.
func (d *Driver) beginRequest() (end func(), err error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.latest != d {
		return nil, errSuperseded
	}
	ended := make(chan struct{})
	d.requests[ended] = d
	return func() {
		d.mu.Lock()
		defer d.mu.Unlock()
		delete(d.requests, ended)
		close(ended)
	}, nil
}

// awaitOldRequests waits until no request for a machine of an older driver is being sent.
// There are no new ones, and each has ended after requestTimeout.
func (d *Driver) awaitOldRequests(ctx context.Context) error {
	var old []chan struct{}
	d.mu.Lock()
	for ended, of := range d.requests {
		if of != d {
			old = append(old, ended)
		}
	}
	d.mu.Unlock()
	for _, ended := range old {
		select {
		case <-ended:
		case <-ctx.Done():
			return fmt.Errorf("krystal: waiting for the requests of the last config: %w", ctx.Err())
		}
	}
	return nil
}

func (c Config) validate() error {
	for _, field := range []struct{ name, value string }{
		{"name", c.Name},
		{"token", c.Token},
		{"organization", c.Organization},
		{"installation", c.Installation},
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
	if c.Group == "" && (len(c.AllowedSources) == 0 || c.Port == 0) {
		return errors.New("the security group needs allowed sources and a port")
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

// owns reports whether a machine belongs to the compute config, given the name and the
// installation in its annotations. Another installation can have a compute config with
// the same name, so the name alone does not prove it. Neither does the group, because
// someone can put another machine there.
//
// A group in the config counts for machines without our tag too: those of an older
// version and those from before the SSH key changed.
func (d *Driver) owns(v virtualMachine, name, installation string) bool {
	group := v.Group.value
	inGroup := d.cfg.Group != "" && group != nil && group.ID == d.cfg.Group
	return compute.IsName(d.cfg.Name, name) && (installation == d.cfg.Installation || inGroup)
}

// convert returns what Krystal said about a machine. The request began at the
// first time, by the local clock. Krystal answered at the second one, by its own
// clock, which also sets the creation time. The local clock can be wrong, so it
// does not count for the age.
func (d *Driver) convert(v virtualMachine, name string, began, answered time.Time) machine {
	created := time.Unix(v.CreatedAt, 0)
	m := machine{
		Machine: vm.Machine{ID: v.ID, Name: name, CreatedAt: created},
		age:     answered.Sub(created),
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

func (d *Driver) state(m machine, state string, began time.Time) compute.State {
	switch state {
	case "stopped":
		// A machine that has not booted yet is stopped too. What another call saw
		// after this one began does not count, because this answer can be older.
		if d.note(m.ID).bootedBefore(began) || !m.young() {
			return compute.StateStopped
		}
		return compute.StatePending
	case "started":
		d.noteBooted(m.ID)
		return compute.StateRunning
	case "failed":
		d.noteBooted(m.ID)
		return compute.StateStopped
	case "allocating", "allocated", "starting", "resetting", "migrating",
		"stopping", "shutting_down", "transferring", "orphaned":
		d.noteBooted(m.ID)
		return compute.StatePending
	}
	// A state that is not documented could come before a machine boots.
	return compute.StatePending
}

// note is what the driver saw when it looked at a machine itself. A build does not
// show whose the machine is now, so it must not change the note.
type note struct {
	seen time.Time // when the machine was last recognized
	name string    // empty if the machine was not recognized
	// booted is when the machine was first seen in another state than stopped.
	booted time.Time
}

func (n note) bootedBefore(t time.Time) bool {
	return !n.booted.IsZero() && n.booted.Before(t)
}

func (d *Driver) note(id string) note {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.notes[id]
}

type notedBuild struct {
	id    string
	noted time.Time
}

// noteBuild notes a build by the requested name or by the ID of its machine.
func (d *Driver) noteBuild(key, id string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	now := time.Now()
	maps.DeleteFunc(d.builds, func(_ string, old notedBuild) bool {
		return now.Sub(old.noted) > noteLifetime
	})
	d.builds[key] = notedBuild{id, now}
}

// buildID returns the ID of the build that is noted for a machine, or an empty
// string. If it is only noted by the name, it can be the build of another machine,
// because the name can be changed.
func (d *Driver) buildID(m machine) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	if b, ok := d.builds[m.ID]; ok {
		return b.id
	}
	return d.builds[m.Name].id
}

// noteSeen notes a machine that belongs to the compute config.
func (d *Driver) noteSeen(id, name string) {
	d.updateNote(id, func(n *note) { n.name = name })
}

func (d *Driver) noteBooted(id string) {
	d.updateNote(id, func(n *note) {
		if n.booted.IsZero() {
			n.booted = time.Now()
		}
	})
}

// disown drops a machine that belongs to someone else, in case it was recognized
// before.
func (d *Driver) disown(id string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.notes, id)
}

// forget drops the machines that were recognized before, but not since that time.
// They are gone, or belong to someone else now.
func (d *Driver) forget(since time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	maps.DeleteFunc(d.notes, func(_ string, n note) bool {
		return n.seen.Before(since)
	})
}

func (d *Driver) updateNote(id string, update func(*note)) {
	d.mu.Lock()
	defer d.mu.Unlock()
	n, ok := d.notes[id]
	n.seen = time.Now()
	if !ok {
		maps.DeleteFunc(d.notes, func(_ string, old note) bool {
			return n.seen.Sub(old.seen) > noteLifetime
		})
	}
	update(&n)
	d.notes[id] = n
}
