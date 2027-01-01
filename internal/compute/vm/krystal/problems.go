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
	// began is when the attempt began that found it. A request that Krystal accepted after
	// that can disprove it, even if the attempt only ended later.
	began time.Time
	// at is when it was found, unless the check is soon repeated.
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
	add := func(f finding) {
		if known[f.cause] || d.disproved(f) {
			return
		}
		known[f.cause] = true
		text := f.text
		if !f.at.IsZero() {
			text += " (checked " + age.Text(time.Since(f.at)) + " ago)"
		}
		problems = append(problems, text)
	}
	if d.groups != nil {
		add(*d.groups)
	}
	for _, c := range d.checks {
		for _, f := range c.findings {
			add(f)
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

// disproved reports whether Krystal accepted a request for a machine since the attempt
// began, and could not have done that if the finding were true. It needs the lock.
func (d *Driver) disproved(f finding) bool {
	if len(f.variants) == 0 {
		return !f.began.After(d.accepted)
	}
	return slices.ContainsFunc(f.variants, func(variant string) bool {
		return !f.began.After(d.acceptedFor[variant])
	})
}

// noteGroups keeps why the groups are not ready. The error is nil if they are, and the
// attempt to prepare them began at that time.
func (d *Driver) noteGroups(began time.Time, err error) {
	var found *finding
	if err != nil {
		err = d.explain(err)
		found = &finding{
			cause: causeOf(err), text: "the groups are not ready: " + err.Error(), began: began, at: time.Now(),
		}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.groups = found
}

// noteFindings replaces what a check found before.
func (d *Driver) noteFindings(c *check, findings []finding) {
	d.mu.Lock()
	defer d.mu.Unlock()
	c.findings = findings
}

// noteAccepted notes that Krystal has accepted the request for a machine of a variant. See
// disproved.
func (d *Driver) noteAccepted(variant string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.accepted = time.Now()
	d.acceptedFor[variant] = d.accepted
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
