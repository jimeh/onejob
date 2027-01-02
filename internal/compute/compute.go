// Package compute defines what onejob needs from a service that runs machines.
package compute

import (
	"context"
	"errors"
	"time"

	"github.com/jimeh/onejob/internal/jobs"
)

// ErrNotCreated is wrapped by the error of Provider.Create if it is certain that
// no machine exists and that none will appear, such as when the service refused
// the request.
var ErrNotCreated = errors.New("no machine was created")

// ErrDeleting is wrapped by the error of Provider.Delete if the deletion is on its
// way and only needs more time than the call had.
var ErrDeleting = errors.New("the deletion needs more time")

// Provider manages the machines of one compute config: it creates and deletes
// them, looks at them from the inside and starts runners on them.
//
// A machine is whatever runs exactly one runner and is then deleted, such as a
// virtual machine. How it is prepared and reached is up to the provider.
//
// Size, image, network and credentials are specific to a service, so they belong
// to the configuration of an implementation and not to this interface.
//
// If the configuration changes while onejob runs, another provider can take over the same
// machines. It must use the same IDs and understand the handles of the old one, whose
// calls in progress go on next to its own. The pool compares providers with ==, so use
// pointers or structs of them.
//
// Methods must be safe for concurrent use. They must return soon after their
// context is canceled, because the pool waits for them.
//
// Their errors are shown in the log and in the status, so they must contain no
// credentials and no output of a machine or a job. Only an error of Check may have
// output of a machine, because it is only in the log. It must not have credentials
// either.
type Provider interface {
	// Create requests a new machine and returns without waiting for it to boot. It
	// returns an error for a variant that it does not know.
	//
	// The machine runs the setup script once, as root. It is ready once the script
	// succeeded. If it fails, the machine stops soon, so that the pool notices.
	//
	// An error does not prove that no machine exists, because a request can time
	// out after the service accepted it. List must then report the machine under
	// the requested name, so that it can be found and deleted. Only an error that
	// wraps ErrNotCreated proves it.
	Create(ctx context.Context, req CreateRequest) (Machine, error)

	// CreateTimeout returns how long Create may need. Zero means that the timeout
	// of the other calls is enough.
	CreateTimeout() time.Duration

	// List returns every machine that belongs to this compute config, including
	// those created before a restart. It must never return a machine that onejob
	// did not create, because callers may delete any of them.
	//
	// It includes machines whose deletion has not finished, as StateStopped, so
	// that it can be completed after a restart. It also includes every machine
	// whose Create returned before List was called. An implementation whose
	// service shows machines later must hide that delay.
	List(ctx context.Context) ([]Machine, error)

	// Delete permanently removes a machine and everything billed with it, such
	// as disks, IP addresses and trash. Deleting a machine that is already gone
	// succeeds, and a delete that failed halfway can be repeated. An error that
	// wraps ErrDeleting is not a problem yet, as long as a later call succeeds.
	Delete(ctx context.Context, id string) error

	// Check reports whether a machine is ready and which queue it was given to.
	// A machine that is still booting is not an error.
	//
	// Reporting a machine as never given to a queue also claims it for this
	// process: a Start that an earlier onejob process sent, and that has not
	// recorded its queue yet, must fail from then on. One way is a token per
	// process that Check writes and Start compares, under one lock on the
	// machine. The pool deletes a machine without a queue that an earlier process
	// created, so a job that such a late Start runs would be interrupted.
	Check(ctx context.Context, m Machine) (Status, error)

	// Start gives the machine to the queue and starts the runner, detached from
	// the connection.
	//
	// It first records the queue on the machine, durably, and then starts the
	// script. It fails without starting anything if a queue is already recorded.
	// From the moment the queue is recorded, the machine stops once the runner
	// exits, or if it cannot be started.
	//
	// An error does not prove that the runner did not start. It must not contain
	// the script.
	Start(ctx context.Context, m Machine, queue string, r jobs.Runner) error
}

// Reporter is a Provider that knows problems that do not show in the results of its
// calls, such as a wrong setting. It is optional, and only for people.
type Reporter interface {
	// Problems returns at once and sends no request. Its texts must not contain credentials
	// or text from a machine.
	Problems() []string
}

// CreateRequest describes a machine to create.
type CreateRequest struct {
	// Name is unique within the onejob installation. See NewName for its format.
	Name string
	// Variant is the name of one of the kinds of machines that the compute config
	// offers, which differ in size, image or architecture.
	Variant string
	// SetupScript is the Bash script that prepares the machine for its runners. It
	// contains no credentials.
	//
	// It can leave a note for the jobs provider, see jobs.Provider.SetupScript. A provider
	// that supports this sets the variable ONEJOB_NOTE for it to the path of a file, and
	// has the content of the file in the result of Check. This is optional.
	SetupScript string
}

// Machine is a machine as last reported by its provider.
type Machine struct {
	// ID identifies the machine to its provider. It is the same in the results of
	// Create and List. Another provider may use the same ID.
	ID string
	// Name is the name that was requested, in the results of Create and List. It
	// must come from the service and not from inside the machine, where a job could
	// change it.
	Name  string
	State State
	// CreatedAt is always set, because the pool deletes machines by age.
	CreatedAt time.Time
	// Handle is what the provider needs to reach the machine in Check and Start,
	// such as an address. Only the provider that set it reads it, or the one that took
	// over from it. It is nil if the provider needs nothing.
	Handle any
}

// State is the power state of a machine.
type State string

const (
	// StatePending is a machine that is being built or started, or that cannot be
	// reached yet.
	StatePending State = "pending"
	// StateRunning is a machine that is powered on and has all that Check needs. It
	// may still be booting.
	StateRunning State = "running"
	// StateStopped is a machine that is powered off or failed to build. Machines
	// are never restarted, so it only remains to delete it.
	StateStopped State = "stopped"
)

// MaxNote is how many bytes a note of a setup script has at most.
const MaxNote = 1 << 10

// Status is what a machine knows about itself.
type Status struct {
	// Ready is false while onejob cannot use the machine. Nothing else is known
	// then, and the machine may have a runner.
	Ready bool
	// Queue is the queue that is recorded on the machine. It is empty if there is
	// no record. A job with root access can change or remove the record, so a
	// machine without one may still have run a job.
	Queue string
	// Reason is why the machine is not ready, if the provider knows something that
	// helps the operator. It is safe to log, and never has text from the machine.
	Reason string
	// Note is what the setup script left for the jobs provider. It is only there if the
	// machine is ready and has no queue, and has at most MaxNote bytes. It is empty if there
	// is none, if it is too long or cannot be read, or if the provider has no notes, and none
	// of that is an error. Its content is from the machine, so nobody may log it.
	Note string
}
