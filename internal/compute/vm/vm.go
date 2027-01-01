// Package vm makes a compute provider for virtual machines out of a driver for
// the cloud and an access provider.
package vm

import (
	"context"
	"fmt"
	"net/netip"
	"time"

	"github.com/jimeh/onejob/internal/access"
	"github.com/jimeh/onejob/internal/compute"
	"github.com/jimeh/onejob/internal/jobs"
)

// Driver creates and deletes the virtual machines of one compute config.
//
// CreateTimeout, List and Delete are the methods of compute.Provider, and so are
// the rules for all methods.
type Driver interface {
	// Create is the method of compute.Provider, with user data in place of a setup
	// script.
	Create(ctx context.Context, req CreateRequest) (Machine, error)
	CreateTimeout() time.Duration
	List(ctx context.Context) ([]Machine, error)
	Delete(ctx context.Context, id string) error
}

// CreateRequest describes a virtual machine to create.
type CreateRequest struct {
	// Name and Variant are those of compute.CreateRequest.
	Name, Variant string
	// UserData is the cloud-init user data of the machine. Pass it on unread, and
	// never log it: it holds the private host key of the machine. It must not
	// contain CI credentials, because services can show it to API users.
	UserData string
}

// Machine is a virtual machine as last reported by its driver. All but the
// address are the fields of compute.Machine.
type Machine struct {
	ID        string
	Name      string
	State     compute.State
	CreatedAt time.Time
	// Address is where onejob reaches the machine. It is the zero Addr until the
	// service has assigned one.
	Address netip.Addr
}

type provider struct {
	Driver // for CreateTimeout and Delete
	access access.Provider
}

// New returns a provider that creates machines with the driver and reaches them
// with the access provider.
func New(driver Driver, access access.Provider) compute.Provider {
	return provider{driver, access}
}

func (p provider) Create(ctx context.Context, req compute.CreateRequest) (compute.Machine, error) {
	userData, err := p.access.UserData(req.Name, req.SetupScript)
	if err != nil {
		return compute.Machine{}, fmt.Errorf("user data: %w: %w", compute.ErrNotCreated, err)
	}
	m, err := p.Driver.Create(ctx, CreateRequest{
		Name: req.Name, Variant: req.Variant, UserData: userData,
	})
	if err != nil {
		return compute.Machine{}, err
	}
	return convert(m), nil
}

func (p provider) List(ctx context.Context) ([]compute.Machine, error) {
	found, err := p.Driver.List(ctx)
	if err != nil {
		return nil, err
	}
	machines := make([]compute.Machine, 0, len(found))
	for _, m := range found {
		machines = append(machines, convert(m))
	}
	return machines, nil
}

func (p provider) Check(ctx context.Context, m compute.Machine) (compute.Status, error) {
	return p.access.Check(ctx, target(m))
}

func (p provider) Start(ctx context.Context, m compute.Machine, queue string, r jobs.Runner) error {
	return p.access.Start(ctx, target(m), queue, r)
}

// Problems implements compute.Reporter. There are none if the driver is no Reporter.
func (p provider) Problems() []string {
	if r, ok := p.Driver.(compute.Reporter); ok {
		return r.Problems()
	}
	return nil
}

func convert(m Machine) compute.Machine {
	if m.State == compute.StateRunning && !m.Address.IsValid() {
		m.State = compute.StatePending
	}
	return compute.Machine{
		ID: m.ID, Name: m.Name, State: m.State, CreatedAt: m.CreatedAt, Handle: m.Address,
	}
}

func target(m compute.Machine) access.Machine {
	address, _ := m.Handle.(netip.Addr) // The zero Addr is one that nobody answers on.
	return access.Machine{Name: m.Name, Address: address}
}
