package github

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/actions/scaleset"

	"github.com/jimeh/onejob/internal/jobs"
)

const (
	// callTimeout limits each call of a worker except the two below.
	callTimeout = 30 * time.Second
	// pollTimeout leaves time for a second attempt, because the library gives up
	// the first one after 2 minutes. GitHub answers after 50 seconds if there is
	// nothing new.
	pollTimeout = 150 * time.Second
	// closeTimeout is short, because onejob waits for it when it stops.
	closeTimeout = 5 * time.Second

	minBackoff = time.Second
	maxBackoff = time.Minute
	// conflictDelay is the time between two attempts while GitHub still has the
	// session of a process that was killed.
	conflictDelay = 10 * time.Second
	// rateLimitDelay is used if GitHub does not say how long to wait.
	rateLimitDelay = time.Minute
	maxDelay       = time.Hour

	// keepDemand is how long the demand of a queue is trusted without an answer
	// from GitHub.
	keepDemand = 5 * time.Minute
)

// Run implements jobs.Provider. It works only once, because the workers of a second
// call could take back the demand that those of the first one reported.
func (p *Provider) Run(ctx context.Context, pool jobs.Pool) error {
	if p.started.Swap(true) {
		return errors.New("github: Run was called before")
	}
	var workers sync.WaitGroup
	for _, q := range p.queues {
		workers.Go(func() { (&worker{queue: q, pool: pool}).run(ctx) })
	}
	workers.Wait()
	return ctx.Err()
}

// worker reports the demand of one queue. Nothing else does.
type worker struct {
	*queue
	pool jobs.Pool
	// answered is when GitHub last opened a session or answered a poll.
	answered time.Time
	// reported is true while the pool has a demand from this worker.
	reported bool
	backoff  time.Duration
}

func (w *worker) run(ctx context.Context) {
	for ctx.Err() == nil {
		session, err := w.open(ctx)
		conflict := errors.Is(err, errConflict)
		if err == nil {
			err = w.listen(ctx, session)
		}
		if session != nil {
			// If this fails, GitHub refuses the next session for a while.
			_, _ = call(context.WithoutCancel(ctx), closeTimeout, "close the session",
				func(ctx context.Context) (struct{}, error) { return struct{}{}, session.Close(ctx) })
		}
		if ctx.Err() != nil {
			return
		}

		delay := conflictDelay
		if !conflict {
			delay = w.nextDelay(err)
		}
		w.log.Warn("cannot get jobs from GitHub", "error", err, "delay", delay)
		w.wait(ctx, delay)
	}
}

// open opens a session and reports its demand. After an error, there is a session
// to close if it is not nil.
func (w *worker) open(ctx context.Context) (*scaleset.MessageSessionClient, error) {
	scaleSet, err := w.scaleSet(ctx, callTimeout)
	if err != nil {
		return nil, err
	}
	if scaleSet == nil {
		scaleSet, err = call(ctx, callTimeout, "create the scale set",
			func(ctx context.Context) (*scaleset.RunnerScaleSet, error) {
				return w.client.CreateRunnerScaleSet(ctx, &scaleset.RunnerScaleSet{
					Name:          w.id.RunnerSet,
					RunnerGroupID: runnerGroup,
					// The image decides the version of the runner.
					RunnerSetting: scaleset.RunnerSetting{DisableUpdate: true},
				})
			})
		if err != nil {
			return nil, err
		}
	}
	session, err := call(ctx, callTimeout, "open a session",
		func(ctx context.Context) (*scaleset.MessageSessionClient, error) {
			return w.client.MessageSessionClient(ctx, scaleSet.ID, "onejob")
		})
	if err != nil {
		return nil, err
	}
	statistics := session.Session().Statistics
	if statistics == nil {
		return session, errors.New("github: the session has no statistics")
	}
	w.log.Info("listening for jobs")
	w.answered = time.Now()
	w.reported = true
	w.pool.SetDemand(w.id, statistics.TotalAssignedJobs)
	return session, nil
}

// listen polls until something fails.
func (w *worker) listen(ctx context.Context, session *scaleset.MessageSessionClient) error {
	last := 0
	for {
		// GitHub does not show the jobs above this number. One more than the pool can
		// take lets it see that a job waits.
		capacity := w.pool.Capacity(w.id) + 1
		message, err := call(ctx, pollTimeout, "poll for jobs",
			func(ctx context.Context) (*scaleset.RunnerScaleSetMessage, error) {
				return session.GetMessage(ctx, last, capacity)
			})
		if err != nil {
			return err
		}
		w.answered = time.Now()
		if message != nil {
			if err := w.handle(ctx, session, message); err != nil {
				return err
			}
			last = message.MessageID
		}
		w.backoff = 0
	}
}

func (w *worker) handle(
	ctx context.Context,
	session *scaleset.MessageSessionClient,
	message *scaleset.RunnerScaleSetMessage,
) error {
	// GitHub documents that jobs can be offered like this. It was never seen.
	if offered := message.JobAvailableMessages; len(offered) > 0 {
		ids := make([]int64, len(offered))
		for i, job := range offered {
			ids[i] = job.RunnerRequestID
		}
		_, err := call(ctx, callTimeout, "acquire jobs",
			func(ctx context.Context) ([]int64, error) { return session.AcquireJobs(ctx, ids) })
		if err != nil {
			return err
		}
	}
	if message.Statistics != nil {
		w.pool.SetDemand(w.id, message.Statistics.TotalAssignedJobs)
	}
	_, err := call(ctx, callTimeout, "acknowledge a message",
		func(ctx context.Context) (struct{}, error) {
			return struct{}{}, session.DeleteMessage(ctx, message.MessageID)
		})
	return err
}

func (w *worker) nextDelay(err error) time.Duration {
	w.backoff = min(max(minBackoff, 2*w.backoff), maxBackoff)
	if e, ok := errors.AsType[*callError](err); ok && errors.Is(e, errRateLimit) {
		limit := e.wait
		if limit == 0 {
			limit = rateLimitDelay
		}
		return min(max(limit, w.backoff), maxDelay)
	}
	return w.backoff
}

// wait also gives up the demand when it gets too old. Until then it is kept,
// because the pool deletes machines at once when it falls. But a repository that
// never answers again must not hold machines forever. The next session reports
// the demand again. A worker that never had a session has nothing to give up.
func (w *worker) wait(ctx context.Context, delay time.Duration) {
	end := time.Now().Add(delay)
	if old := w.answered.Add(keepDemand); w.reported && !old.After(end) {
		if !sleepUntil(ctx, old) {
			return
		}
		w.reported = false
		w.pool.SetDemand(w.id, 0)
	}
	sleepUntil(ctx, end)
}

// sleepUntil returns false if ctx ended first.
func sleepUntil(ctx context.Context, end time.Time) bool {
	select {
	case <-time.After(time.Until(end)):
		return true
	case <-ctx.Done():
		return false
	}
}
