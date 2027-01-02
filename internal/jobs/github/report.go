package github

import (
	"context"
	"errors"
	"time"

	"github.com/jimeh/onejob/internal/jobs"
)

// observation is what the worker of a queue saw last. It is only for Report. See
// jobs.QueueReport for the fields.
type observation struct {
	connected bool
	answered  time.Time
	failing   time.Time
	failure   string
	next      time.Time // can be in the past
}

var _ jobs.Reporter = (*Provider)(nil)

// Report implements jobs.Reporter. Its cost only grows with what is served.
func (p *Provider) Report() jobs.Report {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	var r jobs.Report
	silent := p.silentSince()
	for _, s := range p.serving {
		for set := range p.images {
			id := jobs.Queue{RunnerSet: set, Name: s.name}
			report := jobs.QueueReport{Queue: id, DemandKnown: p.reported[id]}
			if q := s.queues[set]; q != nil { // Making one here would be too slow.
				report.Connected, report.Answered = q.seen.connected, q.seen.answered
				report.Failing, report.Failure = q.seen.failing, q.seen.failure
				if q.seen.next.After(now) {
					report.NextAttempt = q.seen.next
				}
			}
			r.Queues = append(r.Queues, report)
		}
	}
	if !silent.IsZero() && now.Sub(silent) > pollTimeout {
		r.Unreachable = silent
	}
	if !p.listFailing.IsZero() {
		r.Problems = append(r.Problems, jobs.Problem{
			Format: "cannot get the repositories from GitHub: %s", Args: []any{p.listFailure},
		})
	}
	r.Problems = append(r.Problems, p.oldImages(now)...)
	return r
}

// silentSince returns since when GitHub has not answered although it should have. That only
// counts once every worker has had its turn, because those before may all be ones that GitHub
// refuses. It is zero if there is nothing to wait for, and can be in the future. It needs the
// lock.
func (p *Provider) silentSince() time.Time {
	var since time.Time
	for _, s := range p.serving {
		for set := range p.images {
			q := s.queues[set]
			if q == nil || q.turn.IsZero() {
				return time.Time{} // Its worker is about to start.
			}
			if q.turn.After(since) {
				since = q.turn
			}
		}
	}
	if len(p.serving) == 0 {
		since = p.listFailing // Only the list of repositories can show whether GitHub works.
	}
	if !since.IsZero() && p.answered.After(since) {
		return p.answered
	}
	return since
}

// noteListFailure does nothing if ctx is canceled, because the list can be about another
// account then.
func (p *Provider) noteListFailure(ctx context.Context, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if ctx.Err() != nil {
		return
	}
	p.listFailure = err.Error()
	if p.listFailing.IsZero() {
		p.listFailing = time.Now()
	}
}

func (w *worker) observe(update func(*observation)) {
	w.provider.mu.Lock()
	defer w.provider.mu.Unlock()
	update(&w.seen)
}

func (w *worker) setTurn(at time.Time) {
	w.provider.mu.Lock()
	defer w.provider.mu.Unlock()
	w.turn = at
}

// setDemand reports the demand of the queue to the pool.
func (w *worker) setDemand(demand int) {
	w.pool.SetDemand(w.id, demand)
	w.provider.mu.Lock()
	defer w.provider.mu.Unlock()
	w.provider.reported[w.id] = true
}

// dropDemand takes the demand of the queue back from the pool.
func (w *worker) dropDemand() {
	w.provider.mu.Lock()
	delete(w.provider.reported, w.id)
	w.provider.mu.Unlock()
	w.pool.SetDemand(w.id, 0)
}

// hasReported returns whether the pool has a demand from this worker, or from the one
// before it.
func (w *worker) hasReported() bool {
	w.provider.mu.Lock()
	defer w.provider.mu.Unlock()
	return w.provider.reported[w.id]
}

// noteAnswer notes that GitHub opened a session or answered a poll.
func (w *worker) noteAnswer() {
	w.answered = time.Now()
	w.observe(func(o *observation) {
		*o = observation{connected: true, answered: w.answered}
		w.provider.answered = w.answered
	})
}

// noteFailure notes that an attempt failed. If ctx was canceled, the worker was stopped,
// which is no failure.
func (w *worker) noteFailure(ctx context.Context, err error) {
	w.observe(func(o *observation) {
		o.connected = false
		if ctx.Err() != nil {
			return
		}
		o.failure = err.Error()
		if e, ok := errors.AsType[*callError](err); ok {
			o.failure = e.text // The wait differs for each queue, and next has it.
		}
		if o.failing.IsZero() {
			o.failing = time.Now()
		}
	})
}
