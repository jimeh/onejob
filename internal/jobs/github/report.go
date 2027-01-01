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
	// asked is when the worker began its first attempt. It is zero while none of this queue
	// has asked GitHub, so that its silence until then does not count.
	asked     time.Time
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
	// first is when a worker first asked, and last is the last answer to one.
	var first, last time.Time
	for _, s := range p.serving {
		for set := range p.images {
			report := jobs.QueueReport{Queue: jobs.Queue{RunnerSet: set, Name: s.name}}
			if q := s.queues[set]; q != nil { // Making one here would be too slow.
				report.Connected, report.Answered = q.seen.connected, q.seen.answered
				report.Failing, report.Failure = q.seen.failing, q.seen.failure
				if q.seen.next.After(now) {
					report.NextAttempt = q.seen.next
				}
				if asked := q.seen.asked; !asked.IsZero() {
					if first.IsZero() || asked.Before(first) {
						first = asked
					}
					if at := q.seen.answered; !at.Before(asked) && at.After(last) {
						last = at
					}
				}
			}
			r.Queues = append(r.Queues, report)
		}
	}
	silent := first
	if last.After(first) {
		silent = last
	}
	switch {
	case len(r.Queues) == 0:
		r.Unreachable = p.listFailing
	case !first.IsZero() && now.Sub(silent) > pollTimeout:
		r.Unreachable = silent
	}
	if !p.listFailing.IsZero() {
		r.Problems = append(r.Problems, "cannot get the repositories from GitHub: "+p.listFailure)
	}
	return r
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

// noteAttempt notes that the worker asks GitHub now.
func (w *worker) noteAttempt() {
	w.observe(func(o *observation) {
		if o.asked.IsZero() {
			o.asked = time.Now()
		}
	})
}

// noteAnswer notes that GitHub opened a session or answered a poll.
func (w *worker) noteAnswer() {
	w.answered = time.Now()
	w.observe(func(o *observation) {
		*o = observation{asked: o.asked, connected: true, answered: w.answered}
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
