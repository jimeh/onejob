// Package access defines how onejob reaches into a machine.
package access

import (
	"context"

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
	// powers off soon, so that the pool notices.
	//
	// A job can read the user data of its machine, so nothing in it may help to
	// reach or impersonate another one.
	UserData(name, setup string) (string, error)

	// Check reports whether a machine is ready and which queue it was given to.
	// A machine that is still booting is not an error.
	//
	// Reporting a machine as never given to a queue also claims it for this
	// process: a Start that an earlier onejob process sent, and that has not
	// recorded its queue yet, must fail from then on. One way is a token per
	// process that Check writes and Start compares, under one lock on the
	// machine. The pool deletes a machine without a queue that an earlier process
	// created, so a job that such a late Start runs would be interrupted.
	Check(ctx context.Context, m compute.Machine) (Status, error)

	// Start gives the machine to the queue and starts the runner, detached from
	// the connection.
	//
	// It first records the queue on the machine, durably, and then starts the
	// script. It fails without starting anything if a queue is already recorded.
	// From the moment the queue is recorded, the machine powers off once the
	// runner exits, or if it cannot be started.
	//
	// An error does not prove that the runner did not start. The script goes over
	// stdin, and errors must not contain it.
	Start(ctx context.Context, m compute.Machine, queue string, r jobs.Runner) error
}

// Status is what a machine knows about itself.
type Status struct {
	// Ready is false while onejob cannot use the machine. Nothing else is known
	// then, and the machine may have a runner.
	Ready bool
	// Queue is the queue that is recorded on the machine. It is empty if there is
	// no record. A job with root access can change or remove the record, so a
	// machine without one may still have run a job.
	Queue string
}
