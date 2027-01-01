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
	// first is when a worker first asked. firstSound is the same without the queues that fail
	// although GitHub has answered another one since they last worked, because that can be
	// their own fault.
	var first, firstSound time.Time
	waiting := false // whether a worker has not asked yet
	for _, s := range p.serving {
		for set := range p.images {
			report := jobs.QueueReport{Queue: jobs.Queue{RunnerSet: set, Name: s.name}}
			q := s.queues[set] // Making one here would be too slow.
			if q == nil || q.seen.asked.IsZero() {
				waiting = true
			} else {
				first = earliest(first, q.seen.asked)
				if q.seen.failing.IsZero() || !q.seen.answered.Before(p.answered) {
					firstSound = earliest(firstSound, q.seen.asked)
				}
			}
			if q != nil {
				report.Connected, report.Answered = q.seen.connected, q.seen.answered
				report.Failing, report.Failure = q.seen.failing, q.seen.failure
				if q.seen.next.After(now) {
					report.NextAttempt = q.seen.next
				}
			}
			r.Queues = append(r.Queues, report)
		}
	}
	// The others only count if they are all that there is.
	if waiting || !firstSound.IsZero() {
		first = firstSound
	}
	silent := first
	if p.answered.After(first) {
		silent = p.answered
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

// earliest returns the earlier time. The first one is zero if there is none yet.
func earliest(a, b time.Time) time.Time {
	if a.IsZero() || b.Before(a) {
		return b
	}
	return a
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
		if w.app == w.provider.app { // An answer to the last App says nothing about this one.
			w.provider.answered = w.answered
		}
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
