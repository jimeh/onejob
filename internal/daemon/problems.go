package daemon

import (
	"cmp"
	"fmt"
	"slices"
	"time"

	"github.com/jimeh/onejob/internal/age"
	"github.com/jimeh/onejob/internal/pool"
	"github.com/jimeh/onejob/internal/status"
)

// The codes of problems. Programs use them, so they must stay the same.
const (
	codeReload      = "reload_refused"
	codeListing     = "compute_not_listed"
	codeCompute     = "compute_problem"
	codeUnreachable = "jobs_unreachable"
	codeJobs        = "jobs_problem"
	codeQueues      = "queues_failing"
	codeWaiting     = "jobs_waiting"
	codeRemoved     = "compute_removed"
	codeHealth      = "health_address"
)

// machineCodes has the code of each kind of trouble with a machine.
var machineCodes = map[pool.Trouble]string{
	pool.NotDeleted: "machine_not_deleted",
	pool.NoSet:      "machine_without_runner_set",
	pool.NotCreated: "machine_unclear",
	pool.NotReady:   "machine_not_ready",
	pool.NotChecked: "machine_not_checked",
	pool.NotRemoved: "runner_not_removed",
}

// maxNames is how many names a sentence has at most.
const maxNames = 3

// say returns a sentence. All sentences come from here, because every string in args may be
// from somewhere else and is cut on its own. The sentence then always has what failed and
// the cause. A part that is a sentence already is not cut again.
func say(format string, args ...any) status.Sentence {
	parts := slices.Clone(args)
	for i, part := range parts {
		if text, ok := part.(string); ok {
			parts[i] = status.Text(text)
		}
	}
	return status.Sentence(fmt.Sprintf(format, parts...))
}

// findProblems returns what an operator should know, one sentence each. setLabel returns
// the name of a runner set.
func (s *snapshot) findProblems(setLabel func(jobs, name status.Text) string) []status.Problem {
	label := func(jobs, name string) status.Sentence {
		return status.Sentence(setLabel(status.Text(jobs), status.Text(name)))
	}
	var problems []status.Problem
	add := func(code, format string, args ...any) {
		p := status.Problem{Code: code, Text: say(format, args...)}
		if !slices.Contains(problems, p) { // Two targets can have the same compute config.
			problems = append(problems, p)
		}
	}

	for _, problem := range s.daemon.refusal {
		add(codeReload, "the config was refused %s ago, and the old one stays in use: %s", s.ago(s.daemon.refused), problem)
	}
	services := slices.SortedFunc(slices.Values(s.pool.Services), func(a, b pool.ServiceStatus) int {
		return cmp.Compare(a.Name, b.Name)
	})
	for _, c := range services {
		if state, since := s.listing(c); state == status.StateFailing {
			add(codeListing, "compute config %q cannot be listed since %s%s", c.Name, s.ago(since), because(c.Failure))
		}
	}
	for _, name := range sortedNames(s.problems) {
		for _, problem := range s.problems[name] {
			add(codeCompute, "compute config %q: %s", name, problem)
		}
	}
	for _, name := range sortedNames(s.reports) {
		r := s.reports[name]
		if !r.Unreachable.IsZero() {
			add(codeUnreachable, "jobs provider %q has no answer since %s", name, s.ago(r.Unreachable))
		}
		for _, problem := range r.Problems {
			add(codeJobs, "jobs provider %q: %s", name, say(problem.Format, problem.Args...))
		}
	}
	s.queueProblems(label, add)

	for _, r := range slices.SortedStableFunc(slices.Values(s.pool.Reasons), func(a, b pool.Reason) int {
		return cmp.Or(cmp.Compare(a.Jobs, b.Jobs), cmp.Compare(a.Set, b.Set), cmp.Compare(a.Queue, b.Queue))
	}) {
		add(codeWaiting, "jobs of %s wait: %s", label(r.Jobs, r.Set), s.explain(r))
	}
	for _, c := range services {
		if c.Removed && c.Machines > 0 {
			add(codeRemoved, "compute config %q was removed, but still has %s that onejob does not find after a restart",
				c.Name, count(c.Machines, "machine"))
		}
	}
	for _, m := range slices.SortedFunc(slices.Values(s.pool.Machines), func(a, b pool.MachineStatus) int {
		return cmp.Compare(a.Name, b.Name)
	}) {
		if code := machineCodes[m.Trouble]; code != "" {
			add(code, "%s", s.trouble(m))
		}
	}
	if s.health != "" {
		add(codeHealth, "the health check does not work: %s", s.health)
	}
	return problems
}

func (s *snapshot) ago(t time.Time) string { return age.Text(s.at.Sub(t)) }

// for how long something still lasts.
func (s *snapshot) left(t time.Time) string { return age.Text(t.Sub(s.at)) }

func because(failure string) status.Sentence {
	if failure == "" {
		return ""
	}
	return say(": %s", failure)
}

func count(n int, what string) string {
	if n == 1 {
		return "1 " + what
	}
	return fmt.Sprintf("%d %ss", n, what)
}

// queueProblems has one sentence for all queues of a jobs provider that fail for the same
// reason.
func (s *snapshot) queueProblems(
	label func(jobs, name string) status.Sentence, add func(code, format string, args ...any),
) {
	type group struct {
		names []status.Sentence
		since time.Time
	}
	for _, name := range sortedNames(s.reports) {
		groups := map[string]*group{}
		for _, q := range s.reports[name].Queues {
			if q.Failing.IsZero() {
				continue
			}
			g := groups[q.Failure]
			if g == nil {
				g = &group{since: q.Failing}
				groups[q.Failure] = g
			}
			if q.Failing.Before(g.since) {
				g.since = q.Failing
			}
			g.names = append(g.names, say("%s (%s)", q.Queue.Name, label(name, q.Queue.RunnerSet)))
		}
		for _, failure := range sortedNames(groups) {
			g := groups[failure]
			slices.Sort(g.names)
			add(codeQueues, "%s cannot get jobs since %s: %s", list(g.names), s.ago(g.since), failure)
		}
	}
}

// list returns the first names, and how many others there are.
func list(names []status.Sentence) status.Sentence {
	text := names[0]
	for _, name := range names[1:min(len(names), maxNames)] {
		text = say("%s, %s", text, name)
	}
	if len(names) > maxNames {
		text = say("%s and %d more", text, len(names)-maxNames)
	}
	return text
}

// explain returns why jobs wait, as the second half of a sentence.
func (s *snapshot) explain(r pool.Reason) status.Sentence {
	target := say("%s/%s", r.Compute, r.Variant)
	switch r.Cause {
	case pool.SetUnlisted:
		return say("compute config %q was not listed yet%s", r.Compute, because(r.Failure))
	case pool.SetUnchecked:
		return say("a machine that was found was not checked yet")
	case pool.SetFull:
		return say("the runner set has as many machines as its max allows")
	case pool.SetPaused:
		return say("all compute configs of the runner set are paused")
	case pool.TargetPaused:
		return say("compute config %q is paused", r.Compute)
	case pool.TargetFailing:
		return say("compute config %q cannot be listed since %s", r.Compute, s.ago(r.Since))
	case pool.TargetFull:
		return say("compute config %q is full", r.Compute)
	case pool.TargetRests:
		return say("target %s failed %s ago, and is not used for up to %s%s",
			target, s.ago(r.Since), s.left(r.Until), because(r.Failure))
	case pool.TargetAvoided:
		return say("target %s failed %s ago, and is avoided for up to %s while there is another one%s",
			target, s.ago(r.Since), s.left(r.Until), because(r.Failure))
	case pool.QueueFailed:
		return say("no runner could be prepared for %s, and the next attempt is in %s%s",
			r.Queue, s.left(r.Until), because(r.Failure))
	}
	return say("%s", string(r.Cause))
}

// trouble returns a sentence about a machine.
func (s *snapshot) trouble(m pool.MachineStatus) status.Sentence {
	since := s.ago(m.Since)
	switch m.Trouble {
	case pool.NotDeleted:
		return say("machine %s cannot be deleted since %s%s", m.Name, since, because(m.Failure))
	case pool.NotReady:
		return say("machine %s is not ready since %s%s", m.Name, since, because(m.Failure))
	case pool.NotChecked:
		return say("machine %s cannot be checked since %s, see the log", m.Name, since)
	case pool.NotRemoved:
		return say("the runner of machine %s cannot be removed since %s, so the machine stays, and a job on it goes on%s",
			m.Name, since, because(m.Failure))
	case pool.NoSet:
		return say("machine %s belongs to no runner set of the config, so it stays until it stops or is too old", m.Name)
	case pool.NotCreated:
		return say("it is not clear whether machine %s exists, because its creation failed %s ago%s",
			m.Name, since, because(m.Failure))
	case pool.NoTrouble:
	}
	return ""
}
