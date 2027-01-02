package github

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/actions/scaleset"
)

// These are the answers of GitHub that need something else than another attempt.
// The first three are certain: GitHub names the reason. All other errors with
// the same status, such as a 404 of a proxy, are not among them.
var (
	errRunnerExists   = errors.New("a runner of this name exists")
	errRunnerNotFound = errors.New("the runner does not exist")
	errRunnerHasJob   = errors.New("the runner has a job")
	errConflict       = errors.New("conflict")
	errRateLimit      = errors.New("rate limit")
)

// callError replaces the errors of the library. Those can contain credentials:
// the URL of the message queue, and what is left of an answer that could not be
// decoded.
type callError struct {
	text string // without the wait
	// reason is the end of the text, which does not say what was tried.
	reason string
	// kind is one of the errors above, the error of the context, or nil.
	kind error
	// wait is how long GitHub wants to get no requests after errRateLimit. It is
	// 0 if GitHub did not say.
	wait time.Duration
	// refused is true if another attempt soon is not worth its requests, because
	// GitHub does not let the App use the repository or organization.
	refused bool
}

func (e *callError) Error() string {
	if errors.Is(e.kind, errRateLimit) && e.wait > 0 {
		return e.text + ", try again after " + e.wait.String()
	}
	return e.text
}
func (e *callError) Unwrap() error { return e.kind }

// withoutWait returns the error without the time that is another one in each answer.
func (e *callError) withoutWait() *callError {
	quiet := *e
	quiet.wait = 0
	return &quiet
}

// pause returns how long GitHub should get no more requests of the same kind, or 0
// if the error does not tell.
func (e *callError) pause() time.Duration {
	switch {
	case errors.Is(e, errRateLimit) && e.wait > 0:
		return min(e.wait, maxDelay)
	case errors.Is(e, errRateLimit):
		return rateLimitDelay
	case e.refused:
		return refusedDelay
	}
	return 0
}

// statusError is the status of an answer to a request that does not go through
// the library. Such a request is not about one queue.
type statusError int

func (e statusError) Error() string { return "HTTP " + strconv.Itoa(int(e)) }

// call calls the library, or sends a request without it. A timeout of 0 leaves only
// the limit of ctx. The text says what fails in an error, and must not contain
// anything else.
//
// The library can wait for a token that another call requests, without looking at
// ctx. The call then goes on without its caller, but it cannot send anything.
func call[T any](
	ctx context.Context,
	timeout time.Duration,
	what string,
	f func(context.Context) (T, error),
) (T, error) {
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	type result struct {
		value T
		err   error
	}
	done := make(chan result, 1)
	go func() {
		value, err := f(ctx)
		done <- result{value, err}
	}()

	var r result
	select {
	case r = <-done:
	case <-ctx.Done():
		r.err = ctx.Err()
	}
	if r.err != nil {
		var none T
		return none, newCallError(ctx, what, r.err)
	}
	return r.value, nil
}

var statusPattern = regexp.MustCompile(`status="([0-9]{3})`)

func newCallError(ctx context.Context, what string, err error) error {
	wait, kind := classify(ctx, err)
	var status int
	other, isOther := errors.AsType[statusError](err)
	if isOther {
		status = int(other)
	} else if match := statusPattern.FindStringSubmatch(err.Error()); match != nil {
		status, _ = strconv.Atoi(match[1])
	}
	network, isNetwork := errors.AsType[*url.Error](err)

	refused := false
	reason := "unexpected answer"
	switch {
	case errors.Is(kind, context.Canceled), errors.Is(kind, context.DeadlineExceeded),
		errors.Is(kind, errRateLimit):
		reason = kind.Error()
	case status >= 300:
		reason = "HTTP " + strconv.Itoa(status)
		switch status {
		case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound,
			http.StatusUnprocessableEntity: // for a token of a repository that is gone
			refused = !isOther
			reason += ", check the client ID and the private key, that the GitHub App is installed on " +
				"the repository or account and has the permissions it needs, and that the name in the " +
				"config is right"
		}
	case isNetwork:
		// Go puts what it got from the other side, or from a URL, in quotation marks.
		reason, _, _ = strings.Cut(network.Err.Error(), `"`)
		reason = strings.TrimSpace(reason)
	}
	return &callError{
		text: "github: cannot " + what + ": " + reason, reason: reason, kind: kind, wait: wait, refused: refused,
	}
}

// classify returns the kind of a callError and its wait. The first two come first,
// because an answer that was limited or cut off does not prove anything about a
// runner, whatever else it says.
func classify(ctx context.Context, err error) (wait time.Duration, kind error) {
	limit, limited := errors.AsType[*scaleset.RateLimitError](err)
	switch {
	case ctx.Err() != nil:
		return 0, ctx.Err()
	case limited:
		return limit.RetryAfter, errRateLimit
	case errors.Is(err, scaleset.RunnerExistsError):
		return 0, errRunnerExists
	case errors.Is(err, scaleset.RunnerNotFoundError):
		return 0, errRunnerNotFound
	case errors.Is(err, scaleset.JobStillRunningError):
		return 0, errRunnerHasJob
	case errors.Is(err, scaleset.ConflictError):
		return 0, errConflict
	}
	return 0, nil
}
