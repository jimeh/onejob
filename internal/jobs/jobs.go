// Package jobs defines what onejob needs from a CI system.
package jobs

import (
	"context"
	"fmt"
	"time"
)

// Queue is the smallest scope that a runner can be registered for, in one runner
// set. For GitHub that is one repository or one organization, and the scale set in
// it that has the name of the runner set.
type Queue struct {
	// RunnerSet is a kind of runner that the provider offers. Its name comes from
	// the configuration.
	RunnerSet string
	// Name is not empty.
	Name string
}

// Provider connects onejob to one CI system.
//
// Methods must be safe for concurrent use. They must return soon after their
// context is canceled, because the pool waits for them. Their errors are shown in the
// log and in the status, so they must contain no credentials and no output of a machine
// or a job.
type Provider interface {
	// Run reports the demand of every queue to the pool until ctx is canceled.
	Run(ctx context.Context, pool Pool) error

	// SetupScript returns a Bash script that prepares a new machine for the
	// runners of a runner set. It runs as root when the machine boots for the
	// first time, and the machine is not used unless it succeeds. It may be empty.
	//
	// It is the same for every machine of the runner set, because a new machine
	// does not belong to a queue yet. It must not contain credentials, because the
	// compute service and every job can read it. Services limit the size of what a
	// machine gets when it is created, so keep it small.
	//
	// It can tell the provider something about the machine, if that is a NoteReader: it
	// writes a note of at most 1 KiB without NUL bytes to the file whose path is in the
	// variable ONEJOB_NOTE. The script must also work without that variable, because not
	// every compute provider has it.
	//
	// It must return at once and must not call the Pool. If the configuration changes
	// while onejob runs, the pool calls it again, and replaces the machines that no
	// queue got yet if the script is another one.
	SetupScript(runnerSet string) string

	// NewRunner prepares a runner that takes exactly one job from the queue and
	// then exits. It is called once a machine is ready, so that credentials are
	// as short-lived as possible.
	//
	// The runner gets the name of its machine. A runner of that name that never
	// started is replaced. It exists if an earlier call failed. Errors must not
	// contain the script.
	NewRunner(ctx context.Context, queue Queue, name string) (Runner, error)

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
	// After a restart, the name of the queue comes from the machine, where a job
	// with root access could have changed it. The provider must not trust it, and
	// returns an error if it never served a queue of that name since it started. The
	// runner set does not come from the machine.
	//
	// A provider whose configuration can change while it runs must still answer for
	// queues and runner sets that it does not serve anymore. Otherwise their runners
	// that wait would hold their machines.
	RemoveRunner(ctx context.Context, queue Queue, name string) (bool, error)
}

// NoteReader is a Provider whose setup script leaves notes. It is optional.
type NoteReader interface {
	// ReadNote is called for every new machine that becomes ready, with the note that its
	// setup script left. The note is empty if there is none, or if it could not be read or
	// was too long. It is always from the current script of the runner set.
	//
	// The machine has never had a job when it is read, so no job wrote it. It still comes
	// from a machine, so it must be validated, and must not be logged as it is.
	//
	// It must return at once, without a request, and must not call the Pool.
	ReadNote(runnerSet, note string)
}

// Reporter is a Provider that can tell how it is connected to the CI system. It is
// optional, and only for people and alerts.
type Reporter interface {
	// Report returns at once and sends no request. Its texts must not contain credentials.
	Report() Report
}

// Report is the state of the connection to a CI system.
type Report struct {
	// Queues are all queues that the provider serves now.
	Queues []QueueReport
	// Unreachable is since when the provider has asked the CI system and got no useful
	// answer at all. It is zero if it has got one lately, or while it has not asked yet for
	// everything that it serves now.
	Unreachable time.Time
	// Problems are others than those of queues, such as that the list of repositories
	// cannot be read.
	Problems []Problem
}

// Problem is a sentence for the operator, without a period at its end.
type Problem struct {
	// Format is the sentence, as a format of the package fmt. Names, errors and other texts
	// that can be long are in Args. The status shortens each of them on its own, so that the
	// rest of the sentence and the other texts stay.
	Format string
	Args   []any
}

// String returns the whole sentence.
func (p Problem) String() string { return fmt.Sprintf(p.Format, p.Args...) }

// QueueReport is the state of the connection for one queue.
type QueueReport struct {
	Queue Queue
	// DemandKnown means that the pool has the demand of the queue from the provider. It is
	// false before the first report, and after the provider gave the demand up because the
	// CI system did not answer for long. The status then shows no number of waiting jobs.
	DemandKnown bool
	// Connected means that the last attempt to ask for jobs succeeded, or that a session is
	// open.
	Connected bool
	// Answered is when the CI system last answered, or zero if it never did.
	Answered time.Time
	// Failing is since when all attempts fail, and Failure is why the last one did. They are
	// empty if it succeeded or if there was none yet. Queues that fail for the same reason
	// should have the same Failure, because the status groups them by it.
	Failing time.Time
	Failure string
	// NextAttempt is when the provider tries again, or for the first time. It is zero if it
	// does not wait.
	NextAttempt time.Time
}

// Pool is the view that a Provider has of the machines shared by all queues.
type Pool interface {
	// SetDemand reports how many jobs the queue has for onejob in total, both
	// waiting and running. It replaces the previous value, so that a missed or
	// repeated update corrects itself. It may be too low for a moment, but not for
	// a minute. A queue that is gone has a demand of 0.
	SetDemand(queue Queue, jobs int)

	// Capacity returns how many jobs the queue may hold in total, both waiting
	// and running. Other queues share the same machines, so this is a hint for
	// CI systems that ask for a limit and not a reservation. The pool enforces
	// the limits by itself.
	Capacity(queue Queue) int
}

// Runner is a prepared runner that has not started yet.
type Runner struct {
	// Script is a Bash script that runs the runner in the foreground until its
	// job is done. It usually contains credentials: send it over stdin, and
	// never log it or pass it as an argument.
	Script string
}
