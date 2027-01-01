package krystal

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jimeh/onejob/internal/age"
	"github.com/jimeh/onejob/internal/compute"
)

// maxNames is how many names a problem has at most.
const maxNames = 3

// finding is what a check found to be wrong.
type finding struct {
	cause string // the same for findings that the operator would solve together
	text  string
	// at is when it was found, if the check is not repeated.
	at time.Time
	// variants are the only ones that it is about. There are none if it is about all
	// machines.
	variants []string
}

var _ compute.Reporter = (*Driver)(nil)

// Problems implements compute.Reporter.
func (d *Driver) Problems() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	var problems []string
	known := make(map[string]bool)
	add := func(cause, text string) {
		if !known[cause] {
			problems = append(problems, text)
		}
		known[cause] = true
	}
	if d.groups != nil {
		add(causeOf(d.groups), "the groups are not ready: "+d.groups.Error())
	}
	for _, c := range d.checks {
		for _, f := range c.findings {
			text := f.text
			if !f.at.IsZero() {
				text += " (checked " + age.Text(time.Since(f.at)) + " ago)"
			}
			add(f.cause, text)
		}
	}
	if n := len(d.strangers); n > 0 {
		names := strings.Join(d.strangers[:min(n, maxNames)], ", ")
		if n > maxNames {
			names += fmt.Sprintf(" and %d more", n-maxNames)
		}
		problems = append(problems, fmt.Sprintf("there are machines that onejob does not delete, because "+
			"another installation or another SSH key made them (%d): %s", n, names))
	}
	return problems
}

// causeOf returns the same text for errors of several operations with one cause, such as
// a wrong token.
func causeOf(err error) string {
	if answer, ok := errors.AsType[*apiError](err); ok {
		return answer.Error()
	}
	return err.Error()
}

// noteGroups keeps why the groups are not ready. The error is nil if they are.
func (d *Driver) noteGroups(err error) {
	if err != nil {
		err = d.explain(err)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.groups = err
}

// noteFindings replaces what a check found before.
func (d *Driver) noteFindings(c *check, findings []finding) {
	d.mu.Lock()
	defer d.mu.Unlock()
	c.findings = findings
}

// noteAccepted forgets everything that cannot be true, because Krystal has accepted the
// request for a machine of a variant.
func (d *Driver) noteAccepted(variant string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.groups = nil
	for _, c := range d.checks {
		c.findings = slices.DeleteFunc(c.findings, func(f finding) bool {
			return len(f.variants) == 0 || slices.Contains(f.variants, variant)
		})
	}
}

// noteStrangers keeps the names of the machines that warnAbout is about.
func (d *Driver) noteStrangers(strangers map[string][]string) {
	var names []string
	if d.cfg.Group == "" {
		for _, some := range strangers {
			names = append(names, some...)
		}
	}
	slices.Sort(names)
	d.mu.Lock()
	defer d.mu.Unlock()
	d.strangers = names
}
