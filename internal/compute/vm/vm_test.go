package vm

import (
	"context"
	"errors"
	"net/netip"
	"slices"
	"testing"
	"time"

	"github.com/jimeh/onejob/internal/access"
	"github.com/jimeh/onejob/internal/compute"
	"github.com/jimeh/onejob/internal/jobs"
)

var (
	errFake = errors.New("fake failure")
	address = netip.MustParseAddr("192.0.2.1")
)

type fakeDriver struct {
	Driver
	created CreateRequest
	machine Machine
	err     error
}

func (d *fakeDriver) Create(_ context.Context, req CreateRequest) (Machine, error) {
	d.created = req
	return d.machine, d.err
}

func (d *fakeDriver) CreateTimeout() time.Duration { return 90 * time.Second }

func (d *fakeDriver) List(context.Context) ([]Machine, error) {
	return []Machine{d.machine}, d.err
}

// checked is what every Check returns, with a value in each field.
var checked = compute.Status{Ready: true, Queue: "queue", Reason: "reason", Note: "note"}

// fakeAccess answers with what it was asked.
type fakeAccess struct {
	err error
	got access.Machine
}

func (a *fakeAccess) UserData(name, setup string) (string, error) {
	return name + " runs " + setup, a.err
}

func (a *fakeAccess) Check(_ context.Context, m access.Machine) (compute.Status, error) {
	a.got = m
	return checked, a.err
}

func (a *fakeAccess) Start(_ context.Context, m access.Machine, queue string, r jobs.Runner) error {
	a.got = m
	return errors.New(queue + " runs " + r.Script)
}

func TestCreate(t *testing.T) {
	req := compute.CreateRequest{Name: "name", Variant: "small", SetupScript: "setup"}
	created := time.Now()
	driver := &fakeDriver{machine: Machine{
		ID: "1", Name: "name", State: compute.StateRunning, CreatedAt: created, Address: address,
	}}
	accessor := &fakeAccess{}
	p := New(driver, accessor)

	got, err := p.Create(t.Context(), req)
	want := compute.Machine{
		ID: "1", Name: "name", State: compute.StateRunning, CreatedAt: created, Handle: address,
	}
	if err != nil || got != want {
		t.Errorf("Create = %v, %v, want %v", got, err, want)
	}
	if want := (CreateRequest{Name: "name", Variant: "small", UserData: "name runs setup"}); driver.created != want {
		t.Errorf("the driver got %v, want %v", driver.created, want)
	}
	if got := p.CreateTimeout(); got != 90*time.Second {
		t.Errorf("CreateTimeout = %s, want that of the driver", got)
	}

	driver.err = errFake
	if _, err := p.Create(t.Context(), req); !errors.Is(err, errFake) || errors.Is(err, compute.ErrNotCreated) {
		t.Errorf("error = %v, want that of the driver", err)
	}

	driver.created = CreateRequest{}
	accessor.err = errFake
	_, err = p.Create(t.Context(), req)
	if !errors.Is(err, errFake) || !errors.Is(err, compute.ErrNotCreated) {
		t.Errorf("error = %v, want one that proves that there is no machine", err)
	}
	if driver.created != (CreateRequest{}) {
		t.Error("the driver was asked for a machine without user data")
	}
}

func TestList(t *testing.T) {
	driver := &fakeDriver{}
	p := New(driver, &fakeAccess{})
	for name, tt := range map[string]struct {
		state   compute.State
		address netip.Addr
		want    compute.State
	}{
		"running":                 {compute.StateRunning, address, compute.StateRunning},
		"running without address": {compute.StateRunning, netip.Addr{}, compute.StatePending},
		"stopped without address": {compute.StateStopped, netip.Addr{}, compute.StateStopped},
	} {
		driver.machine = Machine{ID: "1", State: tt.state, Address: tt.address}
		got, err := p.List(t.Context())
		if err != nil || len(got) != 1 || got[0].ID != "1" || got[0].State != tt.want {
			t.Errorf("%s: List = %v, %v, want the state %q", name, got, err, tt.want)
		}
	}

	driver.err = errFake
	if _, err := p.List(t.Context()); !errors.Is(err, errFake) {
		t.Errorf("error = %v, want that of the driver", err)
	}
}

func TestAccess(t *testing.T) {
	driver := &fakeDriver{machine: Machine{Name: "name", State: compute.StateRunning, Address: address}}
	accessor := &fakeAccess{}
	p := New(driver, accessor)
	list, err := p.List(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	want := access.Machine{Name: "name", Address: address}

	status, err := p.Check(t.Context(), list[0])
	if err != nil || status != checked || accessor.got != want {
		t.Errorf("Check(%v) = %v, %v, want it for %v", accessor.got, status, err, want)
	}

	accessor.got = access.Machine{}
	err = p.Start(t.Context(), list[0], "queue", jobs.Runner{Script: "script"})
	if err == nil || err.Error() != "queue runs script" || accessor.got != want {
		t.Errorf("Start(%v) = %v, want it for %v", accessor.got, err, want)
	}
}

// reporter is a driver that knows problems.
type reporter struct{ fakeDriver }

func (*reporter) Problems() []string { return []string{"problem"} }

func TestProblems(t *testing.T) {
	for driver, want := range map[Driver][]string{&fakeDriver{}: nil, &reporter{}: {"problem"}} {
		r, ok := New(driver, &fakeAccess{}).(compute.Reporter)
		if !ok {
			t.Fatal("the provider is no compute.Reporter")
		}
		if got := r.Problems(); !slices.Equal(got, want) {
			t.Errorf("problems of %T = %q, want %q", driver, got, want)
		}
	}
}
