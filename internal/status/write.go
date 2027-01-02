package status

import (
	"bytes"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/jimeh/onejob/internal/age"
)

// Write writes a status as text for people.
func Write(w io.Writer, s *Status) error {
	var b bytes.Buffer
	fmt.Fprintf(&b, "%s\n", s.header())
	label := s.SetLabel()
	waiting := s.waiting()

	table(&b, []string{"COMPUTE", "MACHINES", "STATE"}, s.Compute, func(c Compute) []string {
		machines := fmt.Sprint(c.Machines)
		if c.Max != nil {
			machines = fmt.Sprintf("%d of %d", c.Machines, *c.Max)
		}
		return []string{c.Name.String(), machines, s.computeState(c)}
	})
	table(&b, []string{"RUNNER SET", "WAITING", "RUNNING", "IDLE", "QUEUES"}, s.RunnerSets, func(r RunnerSet) []string {
		queues := "-"
		if r.Queues != nil && r.ConnectedQueues != nil {
			queues = fmt.Sprintf("%d of %d connected", *r.ConnectedQueues, *r.Queues)
		}
		return []string{
			label(r.Jobs, r.Name), waiting(r), fmt.Sprint(r.Running), fmt.Sprint(r.Idle), queues,
		}
	})
	table(&b, []string{"MACHINE", "RUNNER SET", "QUEUE", "STATE", "AGE"}, s.Machines, func(m Machine) []string {
		set := "-"
		if m.RunnerSet != "" {
			set = label(m.Jobs, m.RunnerSet)
		}
		old := "-"
		if !m.CreatedAt.IsZero() {
			old = s.since(m.CreatedAt)
		}
		return []string{m.Name.String(), set, m.queue(), Text(m.State).String(), old}
	})

	b.WriteString("\nPROBLEMS\n")
	for _, p := range s.Problems {
		fmt.Fprintf(&b, "  %s\n", p.Text)
	}
	if len(s.Problems) == 0 {
		b.WriteString("  none\n")
	}
	_, err := b.WriteTo(w)
	return err
}

// waiting returns a function for the number of waiting jobs of a runner set. It has a plus
// sign if the number of some of its queues is not known.
func (s *Status) waiting() func(RunnerSet) string {
	type key struct{ jobs, set Text }
	partial := map[key]bool{}
	for _, q := range s.Queues {
		if q.Connected != nil && q.Waiting == nil {
			partial[key{q.Jobs, q.RunnerSet}] = true
		}
	}
	return func(r RunnerSet) string {
		switch {
		case r.Waiting == nil:
			return "unknown"
		case partial[key{r.Jobs, r.Name}]:
			return fmt.Sprintf("%d+", *r.Waiting)
		}
		return fmt.Sprint(*r.Waiting)
	}
}

func (s *Status) since(t time.Time) string { return age.Text(s.Time.Sub(t)) }

func (s *Status) header() string {
	switch {
	case !s.StoppingSince.IsZero():
		return "onejob is stopping since " + s.since(s.StoppingSince) + " and waits for calls in progress"
	case !s.Reload.RefusedAt.IsZero():
		return "onejob is running since " + s.since(s.StartedAt) + ", config refused " +
			s.since(s.Reload.RefusedAt) + " ago"
	case !s.Reload.LastSuccessAt.IsZero():
		return "onejob is running since " + s.since(s.StartedAt) + ", config reloaded " +
			s.since(s.Reload.LastSuccessAt) + " ago"
	}
	return "onejob is running since " + s.since(s.StartedAt)
}

func (s *Status) computeState(c Compute) string {
	var parts []string
	switch c.State {
	case StateOK:
	case StateWaiting:
		parts = append(parts, "waiting for the first list")
	case StateFailing:
		parts = append(parts, "cannot be listed")
	default: // one that a later version has added
		parts = append(parts, Text(c.State).String())
	}
	if c.Paused {
		parts = append(parts, "paused")
	}
	if c.Removed {
		parts = append(parts, "removed")
	} else if !c.Used {
		parts = append(parts, "not used")
	}
	switch {
	case c.Removable:
		parts = append(parts, "can be removed")
	case c.RemovableAt.After(s.Time):
		parts = append(parts, "can be removed in "+age.Text(c.RemovableAt.Sub(s.Time)))
	case !c.RemovableAt.IsZero():
		parts = append(parts, "can be removed after the next list")
	}
	if len(parts) == 0 {
		return StateOK
	}
	return strings.Join(parts, ", ")
}

func (m Machine) queue() string {
	if m.Queue != "" {
		return m.Queue.String()
	}
	switch m.State {
	case StateChecking, StateStarting, StateRunning, StateUncertain:
		return "unknown"
	}
	return "-"
}

func table[T any](b *bytes.Buffer, columns []string, rows []T, cells func(T) []string) {
	b.WriteString("\n")
	w := tabwriter.NewWriter(b, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(w, strings.Join(columns, "\t")) // A buffer never fails.
	for _, row := range rows {
		_, _ = fmt.Fprintln(w, strings.Join(cells(row), "\t"))
	}
	_ = w.Flush()
	if len(rows) == 0 {
		b.WriteString("  none\n")
	}
}
