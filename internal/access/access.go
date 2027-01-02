// Package access defines how onejob reaches into a virtual machine.
package access

import (
	"context"
	"net/netip"

	"github.com/jimeh/onejob/internal/compute"
	"github.com/jimeh/onejob/internal/jobs"
)

// Provider looks at machines and starts runners on them.
//
// Methods must be safe for concurrent use. They must return soon after their
// context is canceled, because the pool waits for them.
type Provider interface {
	// UserData returns the cloud-init user data that prepares the machine with
	// that name for this provider. It also runs the setup script, once, as root.
	// The machine is ready once the script succeeded. If it fails, the machine
	// powers off soon, so that the pool notices. Whether the script can leave a note
	// is up to the provider, see compute.CreateRequest.
	//
	// A job can read the user data of its machine, so nothing in it may help to
	// reach or impersonate another one.
	UserData(name, setup string) (string, error)

	// Check implements compute.Provider.Check for a machine with this user data.
	Check(ctx context.Context, m Machine) (compute.Status, error)

	// Start implements compute.Provider.Start for a machine with this user data.
	// The script goes over stdin, because the arguments of a command are visible
	// to others.
	Start(ctx context.Context, m Machine, queue string, r jobs.Runner) error
}

// Machine is how onejob reaches a machine.
type Machine struct {
	// Name is the name for which the user data was made. It is needed to
	// recognize the machine, because addresses are reused.
	Name string
	// Address is the zero Addr if the machine has none yet.
	Address netip.Addr
}
