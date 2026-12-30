// Package compute defines what onejob needs from a service that runs machines.
package compute

import (
	"context"
	"net/netip"
	"time"
)

// Provider creates and deletes machines on one compute service.
//
// Size, image, network and credentials are specific to a service, so they belong
// to the configuration of an implementation and not to this interface.
//
// Methods must be safe for concurrent use. They must return soon after their
// context is canceled, because the pool waits for them.
type Provider interface {
	// Create requests a new machine and returns without waiting for it to boot.
	//
	// An error does not prove that no machine exists, because a request can time
	// out after the service accepted it. List must then report the machine under
	// the requested name, so that it can be found and deleted.
	Create(ctx context.Context, req CreateRequest) (Machine, error)

	// List returns every machine that belongs to this onejob installation,
	// including those created before a restart. It must never return a machine
	// that onejob did not create, because callers may delete any of them.
	//
	// It includes machines whose deletion has not finished, as StateStopped, so
	// that it can be completed after a restart. It also includes every machine
	// whose Create returned before List was called. An implementation whose
	// service shows machines later must hide that delay.
	List(ctx context.Context) ([]Machine, error)

	// Delete permanently removes a machine and everything billed with it, such
	// as disks, IP addresses and trash. Deleting a machine that is already gone
	// succeeds, and a delete that failed halfway can be repeated.
	Delete(ctx context.Context, id string) error
}

// CreateRequest describes a machine to create.
type CreateRequest struct {
	// Name is unique within the onejob installation.
	Name string
	// UserData is the cloud-init user data of the machine. Pass it on unread, and
	// never log it: it holds the private host key of the machine. It must not
	// contain CI credentials, because services can show it to API users.
	UserData string
}

// Machine is a machine as last reported by its provider.
type Machine struct {
	// ID identifies the machine to its provider. It is the same in the results of
	// Create and List.
	ID string
	// Name is the name that was requested, in the results of Create and List. The
	// access provider needs it to recognize the machine.
	Name  string
	State State
	// CreatedAt is always set, because the pool deletes machines by age.
	CreatedAt time.Time
	// Address is where onejob reaches the machine over SSH. It is the zero Addr
	// until the provider has assigned one.
	Address netip.Addr
}

// State is the power state of a machine.
type State string

const (
	// StatePending is a machine that is being built or started.
	StatePending State = "pending"
	// StateRunning is a machine that is powered on. SSH may not be ready yet.
	StateRunning State = "running"
	// StateStopped is a machine that is powered off or failed to build. Machines
	// are never restarted, so it only remains to delete it.
	StateStopped State = "stopped"
)
