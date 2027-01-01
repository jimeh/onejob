package daemon

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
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

// findProblems returns what an operator should know, one sentence each. The label is the
// name of a runner set.
func (s *snapshot) findProblems(label func(jobs, name status.Text) string) []status.Problem {
	var problems []status.Problem
	add := func(code, format string, args ...any) {
		p := status.Problem{Code: code, Text: status.Text(fmt.Sprintf(format, args...))}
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
		if !r.Unreachable.IsZero() && s.daemon.stopping.IsZero() { // See active.
			add(codeUnreachable, "jobs provider %q has no answer since %s", name, s.ago(r.Unreachable))
		}
		for _, problem := range r.Problems {
			add(codeJobs, "jobs provider %q: %s", name, problem)
		}
	}
	s.queueProblems(label, add)

	for _, r := range slices.SortedStableFunc(slices.Values(s.pool.Reasons), func(a, b pool.Reason) int {
		return cmp.Or(cmp.Compare(a.Jobs, b.Jobs), cmp.Compare(a.Set, b.Set), cmp.Compare(a.Queue, b.Queue))
	}) {
		add(codeWaiting, "jobs of %s wait: %s", label(status.Text(r.Jobs), status.Text(r.Set)), s.explain(r))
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

func because(failure string) string {
	if failure == "" {
		return ""
	}
	return ": " + failure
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
	label func(jobs, name status.Text) string, add func(code, format string, args ...any),
) {
	type group struct {
		names []string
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
			g.names = append(g.names, fmt.Sprintf("%s (%s)", q.Queue.Name,
				label(status.Text(name), status.Text(q.Queue.RunnerSet))))
		}
		for _, failure := range sortedNames(groups) {
			g := groups[failure]
			slices.Sort(g.names)
			add(codeQueues, "%s cannot get jobs since %s: %s", list(g.names), s.ago(g.since), failure)
		}
	}
}

// list returns the first names, and how many others there are.
func list(names []string) string {
	text := strings.Join(names[:min(len(names), maxNames)], ", ")
	if len(names) > maxNames {
		text += fmt.Sprintf(" and %d more", len(names)-maxNames)
	}
	return text
}

// explain returns why jobs wait, as the second half of a sentence.
func (s *snapshot) explain(r pool.Reason) string {
	target := r.Compute + "/" + r.Variant
	switch r.Cause {
	case pool.SetUnlisted:
		return fmt.Sprintf("compute config %q was not listed yet%s", r.Compute, because(r.Failure))
	case pool.SetUnchecked:
		return "a machine that was found was not checked yet"
	case pool.SetFull:
		return "the runner set has as many machines as its max allows"
	case pool.SetPaused:
		return "all compute configs of the runner set are paused"
	case pool.TargetPaused:
		return fmt.Sprintf("compute config %q is paused", r.Compute)
	case pool.TargetFailing:
		return fmt.Sprintf("compute config %q cannot be listed since %s", r.Compute, s.ago(r.Since))
	case pool.TargetFull:
		return fmt.Sprintf("compute config %q is full", r.Compute)
	case pool.TargetRests:
		return fmt.Sprintf("target %s failed %s ago, and is not used for up to %s%s",
			target, s.ago(r.Since), s.left(r.Until), because(r.Failure))
	case pool.TargetAvoided:
		return fmt.Sprintf("target %s failed %s ago, and is avoided for up to %s while there is another one%s",
			target, s.ago(r.Since), s.left(r.Until), because(r.Failure))
	case pool.QueueFailed:
		return fmt.Sprintf("no runner could be prepared for %s, and the next attempt is in %s%s",
			r.Queue, s.left(r.Until), because(r.Failure))
	}
	return string(r.Cause)
}

// trouble returns a sentence about a machine.
func (s *snapshot) trouble(m pool.MachineStatus) string {
	since := s.ago(m.Since)
	switch m.Trouble {
	case pool.NotDeleted:
		return fmt.Sprintf("machine %s cannot be deleted since %s%s", m.Name, since, because(m.Failure))
	case pool.NotReady:
		return fmt.Sprintf("machine %s is not ready since %s%s", m.Name, since, because(m.Failure))
	case pool.NotChecked:
		return fmt.Sprintf("machine %s cannot be checked since %s, see the log", m.Name, since)
	case pool.NotRemoved:
		return fmt.Sprintf("the runner of machine %s cannot be removed since %s%s", m.Name, since, because(m.Failure))
	case pool.NoSet:
		return fmt.Sprintf("machine %s belongs to no runner set of the config, so it stays until it stops or is too old", m.Name)
	case pool.NotCreated:
		return fmt.Sprintf("it is not clear whether machine %s exists, because its creation failed %s ago%s",
			m.Name, since, because(m.Failure))
	case pool.NoTrouble:
	}
	return ""
}
