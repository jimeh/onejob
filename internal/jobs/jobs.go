// Package jobs defines what onejob needs from a CI system.
package jobs

import "context"

// Provider connects onejob to one CI system.
//
// A provider serves one or more queues. A queue is the smallest scope that a
// runner can be registered for, such as a single repository on GitHub. Its name
// is not empty.
//
// Methods must be safe for concurrent use. They must return soon after their
// context is canceled, because the pool waits for them.
type Provider interface {
	// Run reports the demand of every queue to the pool until ctx is canceled.
	Run(ctx context.Context, pool Pool) error

	// SetupScript returns a Bash script that prepares a new machine for the
	// runners of this provider. It runs as root when the machine boots for the
	// first time, and the machine is not used unless it succeeds. It may be empty.
	//
	// It is the same for every machine, because a new machine does not belong to a
	// queue yet. It must not contain credentials, because the compute service and
	// every job can read it. Services limit the size of user data, so keep it
	// small.
	SetupScript() string

	// NewRunner prepares a runner that takes exactly one job from the queue and
	// then exits. It is called once a machine is ready, so that credentials are
	// as short-lived as possible.
	//
	// The runner gets the name of its machine. A runner of that name that never
	// started is replaced. It exists if an earlier call failed. Errors must not
	// contain the script.
	NewRunner(ctx context.Context, queue, name string) (Runner, error)

	// RemoveRunner makes sure that a runner never takes a job from now on, so
	// that its machine can be deleted. It returns false, and leaves the runner
	// alone, only if the runner has a job.
	//
	// This decides the race between a runner that takes a job and a pool that
	// wants its machine back, so the CI system must have the last word. Either it
	// refuses to remove a runner that has a job, or the provider first stops the
	// runner from getting jobs and then checks that it has none. Checking first is
	// not enough. False is a definite answer: a provider that cannot be sure
	// returns an error, and the pool asks again.
	//
	// A runner that no longer exists counts as removed. After an error the outcome
	// is unknown, and the pool calls this again. The runner may have been created
	// before a restart, so queue and name must be enough to find it.
	//
	// After a restart, the queue comes from the machine, where a job with root
	// access could have changed it. The provider must not trust it, and returns an
	// error if it does not serve a queue of that name.
	RemoveRunner(ctx context.Context, queue, name string) (bool, error)
}

// Pool is the view that a Provider has of the machines shared by all queues.
type Pool interface {
	// SetDemand reports how many jobs the queue has for onejob in total, both
	// waiting and running. It replaces the previous value, so that a missed or
	// repeated update corrects itself. A queue that is gone has a demand of 0.
	SetDemand(queue string, jobs int)

	// Capacity returns how many jobs the queue may hold in total, both waiting
	// and running. Other queues share the same machines, so this is a hint for
	// CI systems that ask for a limit and not a reservation. The pool enforces
	// the maximum number of machines by itself.
	Capacity(queue string) int
}

// Runner is a prepared runner that has not started yet.
type Runner struct {
	// Script is a Bash script that runs the runner in the foreground until its
	// job is done. It usually contains credentials: send it over stdin, and
	// never log it or pass it as an argument.
	Script string
}
