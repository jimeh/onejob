// Package jobs defines what onejob needs from a CI system.
package jobs

import "context"

// Provider connects onejob to one CI system.
//
// A provider serves one or more queues. A queue is the smallest scope that a
// runner can be registered for, such as a single repository on GitHub.
//
// Methods must be safe for concurrent use.
type Provider interface {
	// Run reports the demand of every queue to the pool until ctx is canceled.
	Run(ctx context.Context, pool Pool) error

	// NewRunner prepares a runner that takes exactly one job from the queue and
	// then exits. It is called once a machine is ready, so that credentials are
	// as short-lived as possible.
	NewRunner(ctx context.Context, queue, name string) (Runner, error)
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
