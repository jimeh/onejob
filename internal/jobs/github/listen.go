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
	// callTimeout limits each request for the repositories, and each call of a
	// worker except the two below.
	callTimeout = 30 * time.Second
	// pollTimeout leaves time for a second attempt, because the library gives up
	// the first one after 2 minutes. GitHub answers after 50 seconds if there is
	// nothing new.
	pollTimeout = 150 * time.Second
	// closeTimeout is short, because onejob waits for it when it stops.
	closeTimeout = 5 * time.Second

	minBackoff = time.Second
	maxBackoff = time.Minute
	// maxRefusedBackoff is for a queue that GitHub refuses. Some never work, such
	// as those of a repository with Actions turned off, and all queues share the
	// requests of the installation.
	maxRefusedBackoff = 15 * time.Minute
	// refusedDelay is how long RemoveRunner sends no request for a queue after GitHub
	// refused one.
	refusedDelay = time.Minute
	// conflictDelay is the time between two attempts while GitHub still has the
	// session of a process that was killed.
	conflictDelay = 10 * time.Second
	// rateLimitDelay is used if GitHub does not say how long to wait.
	rateLimitDelay = time.Minute
	maxDelay       = time.Hour

	// groupCheckDelay is the time between two attempts to find out whether public
	// repositories can use the runner group.
	groupCheckDelay = 15 * time.Minute

	// keepDemand is how long the demand of a queue is trusted without an answer
	// from GitHub.
	keepDemand = 5 * time.Minute

	// startBurst workers can start at once, and then one in every startInterval.
	// Each needs new tokens from GitHub, which limits the requests per minute.
	startBurst    = 10
	startInterval = 3 * time.Second
)

// Run implements jobs.Provider. It works only once, because the workers of a second
// call could take back the demand that those of the first one reported.
func (p *Provider) Run(ctx context.Context, pool jobs.Pool) error {
	if p.started.Swap(true) {
		return errors.New("github: Run was called before")
	}
	w := &workers{provider: p, pool: pool, running: map[jobs.Queue]*running{}}
	if p.discover == "" {
		if p.organization != "" {
			p.log.Info("serving an organization", "organization", p.organization)
		}
		w.update(ctx)
		<-ctx.Done()
	} else {
		d := &discovery{
			Provider: p,
			api:      p.newAPI("", ""),
			absent:   map[string]bool{},
			numbers:  numbers{served: -1},
		}
		d.run(ctx, w)
	}
	for _, r := range w.running {
		<-r.done
	}
	return ctx.Err()
}

// workers has a worker for each queue that is served. Only the goroutine of Run
// uses it.
type workers struct {
	provider *Provider
	pool     jobs.Pool
	running  map[jobs.Queue]*running
	// lastStart is the last time that was given to a worker. It is in the past if
	// a part of startBurst is left.
	lastStart time.Time
}

type running struct {
	cancel context.CancelFunc
	done   chan struct{}
}

// update stops and starts workers so that they match what is served. A queue
// never has two workers, so its old demand cannot replace the new one, and the
// old session is closed before the next one opens.
func (w *workers) update(ctx context.Context) {
	wanted := w.provider.servedQueues()
	var stopped []jobs.Queue
	for id, r := range w.running {
		if !wanted[id] {
			r.cancel()
			stopped = append(stopped, id)
		}
	}
	for _, id := range stopped {
		<-w.running[id].done
	}
	if ctx.Err() != nil {
		return // The demand stays as it is when onejob stops.
	}
	for _, id := range stopped {
		delete(w.running, id)
		w.pool.SetDemand(id, 0)
	}
	for id := range wanted {
		if w.running[id] == nil {
			w.start(ctx, id)
		}
	}
}

func (w *workers) start(ctx context.Context, id jobs.Queue) {
	q, err := w.provider.servedQueue(id)
	if err != nil {
		w.provider.log.Error("cannot serve a queue", "queue", id.Name, "runner_set", id.RunnerSet, "error", err)
		return
	}
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	w.running[id] = &running{cancel: cancel, done: done}
	begin := w.nextStart()
	go func() {
		defer close(done)
		defer cancel()
		if sleepUntil(ctx, begin) {
			(&worker{queue: q, pool: w.pool}).run(ctx)
		}
	}()
}

// nextStart returns when the next worker may start. Only first attempts are
// paced, so that queues that fail cannot hold up others.
func (w *workers) nextStart() time.Time {
	now := time.Now()
	w.lastStart = w.lastStart.Add(startInterval)
	if earliest := now.Add(-(startBurst - 1) * startInterval); w.lastStart.Before(earliest) {
		w.lastStart = earliest
	}
	if w.lastStart.Before(now) {
		return now
	}
	return w.lastStart
}

// worker reports the demand of one queue. Nothing else does while it runs.
type worker struct {
	*queue
	pool jobs.Pool
	// answered is when GitHub last opened a session or answered a poll.
	answered time.Time
	// reported is true while the pool has a demand from this worker.
	reported bool
	// check runs beside the sessions, and the first one starts it.
	check      sync.WaitGroup
	startCheck sync.Once
	backoff    backoff
}

func (w *worker) run(ctx context.Context) {
	defer w.check.Wait()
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
			delay = w.backoff.next(err)
		}
		w.log.Warn("cannot get jobs from GitHub", "error", err, "delay", delay)
		w.wait(ctx, delay)
	}
}

// open opens a session and reports its demand. After an error, there is a session
// to close if it is not nil.
func (w *worker) open(ctx context.Context) (*scaleset.MessageSessionClient, error) {
	group, err := w.groupID(ctx, callTimeout)
	if err != nil {
		return nil, err
	}
	if w.organization != "" {
		w.startCheck.Do(func() { w.check.Go(func() { w.checkGroup(ctx, group) }) })
	}
	scaleSet, err := w.scaleSet(ctx, callTimeout, group)
	if err != nil {
		return nil, err
	}
	if scaleSet == nil {
		scaleSet, err = call(ctx, callTimeout, "create the scale set",
			func(ctx context.Context) (*scaleset.RunnerScaleSet, error) {
				return w.client.CreateRunnerScaleSet(ctx, &scaleset.RunnerScaleSet{
					Name:          w.id.RunnerSet,
					RunnerGroupID: group,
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

// checkGroup warns if public repositories can use the runners. It does not keep them
// from doing so: an owner of the organization has allowed it on purpose, and can do
// that after any check. It tries until it knows or ctx ends.
//
// It does not use the client of the library, because a session would then have to wait
// while this waits for a token.
func (q *queue) checkGroup(ctx context.Context, group int) {
	for ctx.Err() == nil {
		public, err := q.groupIsPublic(ctx, group)
		if ctx.Err() != nil {
			return
		}
		if err == nil {
			if public {
				q.log.Warn("public repositories can use the runner group, so a workflow in a change that "+
					"a stranger proposes may run on a machine", "runner_group_id", group)
			}
			return
		}
		q.log.Warn("cannot find out whether public repositories can use the runner group", "error", err)
		delay := groupCheckDelay
		if e, ok := errors.AsType[*callError](err); ok {
			delay = max(delay, e.pause())
		}
		sleepUntil(ctx, time.Now().Add(delay))
	}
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

// backoff is the delay after the last error. It is 0 after a success.
type backoff time.Duration

// next returns how long to wait after another error.
func (b *backoff) next(err error) time.Duration {
	e, ok := errors.AsType[*callError](err)
	limit := maxBackoff
	if ok && e.refused {
		limit = maxRefusedBackoff
	}
	delay := min(max(minBackoff, 2*time.Duration(*b)), limit)
	*b = backoff(delay)
	if ok && errors.Is(e, errRateLimit) {
		return max(e.pause(), delay)
	}
	return delay
}

// wait also gives up the demand when it gets too old. Until then it is kept,
// because the pool soon deletes machines when it falls. But a repository that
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
