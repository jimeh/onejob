package krystal

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
)

// The delay between two rounds of checks doubles from the first to the second.
const (
	firstCheckDelay = 10 * time.Second
	maxCheckDelay   = 5 * time.Minute
)

// checkTimeout limits each run of a check, so that one that gets no answer does not hold
// up the others. It is enough for prepare, which may have to wait for another attempt. If
// it is over before reportGroups has looked again, the next run does.
const checkTimeout = 2 * prepareTimeout

// settingError says that a setting is certainly wrong.
type settingError struct {
	setting string // its name in the config file
	value   string
	problem string
}

func (e *settingError) Error() string {
	return fmt.Sprintf("krystal: %s, check %s = %q", e.problem, e.setting, e.value)
}

// variantsError is a settingError that is only about some variants.
type variantsError struct {
	*settingError
	variants []string
}

func (e *variantsError) Unwrap() error { return e.settingError }

// check is something that Prepare does until the outcome is certain.
type check struct {
	run func(context.Context) []error
	// optional names the setting that nobody checks if the token lacks the scope for
	// it. That is fine, because only the check needs the scope. It is empty if the
	// driver cannot work without the scope.
	optional string
	warning  string // the last one that was logged
	// groups is set for the check of the groups. Every attempt to prepare them says what is
	// wrong, so the check has no findings of its own.
	groups bool
	// findings are those of the last run. The lock of the driver guards them.
	findings []finding
}

// Prepare makes the groups of the driver and checks the settings, so that the log shows
// what is wrong before a job needs a machine. It returns once every outcome is certain,
// ctx is canceled or another driver has taken over. Nothing depends on it: Create prepares
// the groups too.
func (d *Driver) Prepare(ctx context.Context) {
	checks := []*check{
		{run: single(d.reportGroups), groups: true},
		{run: single(d.checkDataCenter)},
		{run: single(d.checkNetwork)},
	}
	if d.cfg.Group != "" {
		checks = append(checks, &check{run: single(d.checkMachineGroup), optional: "group"})
	}
	if len(d.cfg.Variants) > 0 {
		checks = append(checks,
			&check{run: d.checkPackages, optional: "variants.NAME.package"},
			&check{run: d.checkDiskTemplates, optional: "variants.NAME.disk_template"})
	}

	d.mu.Lock()
	d.checks = checks
	d.mu.Unlock()

	logged := make(map[string]bool)
	for delay := firstCheckDelay; ; delay = min(2*delay, maxCheckDelay) {
		var again []*check
		for _, c := range checks {
			began := time.Now()
			limited, cancel := context.WithTimeout(ctx, checkTimeout)
			errs := c.run(limited)
			cancel()
			var findings []finding
			for _, err := range errs {
				if ctx.Err() != nil || d.superseded() != nil {
					return
				}
				found, certain := d.report(c, err, logged)
				if !certain {
					again = append(again, c)
				}
				if found != nil && !c.groups {
					found.began = began
					findings = append(findings, *found)
				}
			}
			d.noteFindings(c, findings)
		}
		checks = again
		if len(checks) == 0 || wait(ctx, delay) != nil {
			return
		}
	}
}

func single(run func(context.Context) error) func(context.Context) []error {
	return func(ctx context.Context) []error {
		if err := run(ctx); err != nil {
			return []error{err}
		}
		return nil
	}
}

// explain returns an error that names the setting, if that is certainly wrong.
func (d *Driver) explain(err error) error {
	if isAnswer(err, http.StatusNotFound, "organization_not_found") {
		return &settingError{"organization", d.cfg.Organization, "there is no organization with this ID"}
	}
	return err
}

// report logs why a check failed, and returns what it found unless that is no problem.
// The outcome is not certain if another attempt can have another one. Each error is only
// logged once for all checks.
func (d *Driver) report(c *check, err error, logged map[string]bool) (found *finding, certain bool) {
	err = d.explain(err)
	cause := causeOf(err)
	once := func(text string, args ...any) {
		if !logged[cause] {
			d.cfg.Logger.Error(text, args...)
		}
		logged[cause] = true
	}
	wrong, isWrong := errors.AsType[*settingError](err)
	switch {
	case isWrong:
		once("a setting is wrong, and no machine can be created with it",
			"setting", wrong.setting, "value", wrong.value, "problem", wrong.problem)
		found = &finding{cause: cause, text: err.Error(), at: time.Now()}
		if e, ok := errors.AsType[*variantsError](err); ok {
			found.variants = e.variants
		}
	case !isPermanent(err):
		if text := err.Error(); text != c.warning {
			c.warning = text
			d.cfg.Logger.Warn("cannot check the settings yet, and will try again", "error", err)
		}
		// One for all checks is enough, because most fail together.
		return &finding{
			cause: "not certain", text: "cannot check all settings yet, and will try again: " + err.Error(),
		}, false
	case c.optional != "" && isMissingScope(err):
		d.cfg.Logger.Info("a setting is not checked, because the token lacks a scope that only the check needs",
			"setting", c.optional, "error", err)
	default:
		once("Krystal refused a request", "error", err)
		found = &finding{cause: cause, text: "Krystal refused a request: " + err.Error(), at: time.Now()}
	}
	return found, true
}

// isPermanent reports whether the same request would certainly fail again. An answer
// without a code may come from something in between.
func isPermanent(err error) bool {
	e, ok := errors.AsType[*apiError](err)
	return ok && e.code != "" && e.status/100 == 4 &&
		e.status != http.StatusRequestTimeout && !isTooMany(err)
}

// reportGroups prepares the groups and logs that they are ready. After a change, it looks
// at them again at once. It does not wait until the change is in force.
func (d *Driver) reportGroups(ctx context.Context) error {
	p, err := d.prepare(ctx)
	if err == nil && p.changed {
		p, err = d.prepare(ctx)
	}
	switch {
	case err != nil:
		return err
	case p.changed:
		err := errors.New("krystal: a change of the security group had no effect")
		d.noteGroups(p.began, err)
		return err
	case d.cfg.Group == "":
		d.cfg.Logger.Info("the virtual machine group and the security group are ready",
			"name", d.groupName(), "virtual_machine_group", p.group)
	}
	return nil
}

func (d *Driver) checkDataCenter(ctx context.Context) error {
	var answer map[string]any // Something in between can answer with a page.
	err := d.call(ctx, "get data center", get("data_centers/data_center",
		url.Values{"data_center[permalink]": {d.cfg.DataCenter}}), &answer)
	if isAnswer(err, http.StatusNotFound, "data_center_not_found") {
		return &settingError{"data_center", d.cfg.DataCenter, "there is no data center with this permalink"}
	}
	return err
}

// permalink is null for some entries of a list, and then empty here.
type permalink struct {
	Permalink string `json:"permalink"`
}

func (d *Driver) checkNetwork(ctx context.Context) error {
	const operation = "list networks"
	var answer struct {
		Networks []struct {
			permalink
			DataCenter permalink `json:"data_center"`
		} `json:"networks"`
	}
	err := d.call(ctx, operation, get(pathOrganization+"available_networks",
		url.Values{"organization[id]": {d.cfg.Organization}}), &answer)
	if err != nil {
		return err
	}
	if answer.Networks == nil {
		return fmt.Errorf("krystal: %s: %w", operation, errAnswer)
	}
	var available []string
	for _, n := range answer.Networks {
		switch {
		case n.Permalink != d.cfg.Network:
			if n.Permalink != "" {
				available = append(available, n.Permalink)
			}
		case n.DataCenter.Permalink == "":
			return fmt.Errorf("krystal: %s: %w", operation, errAnswer)
		case n.DataCenter.Permalink != d.cfg.DataCenter:
			return &settingError{"network", d.cfg.Network, fmt.Sprintf(
				"the network is in the data center %q and not in %q", n.DataCenter.Permalink, d.cfg.DataCenter)}
		default:
			return nil
		}
	}
	return &settingError{"network", d.cfg.Network, fmt.Sprintf(
		"there is no public network with this permalink; available are %q", available)}
}

func (d *Driver) checkPackages(ctx context.Context) []error {
	found, err := pages[permalink](ctx, d, "list packages", "virtual_machine_packages",
		"virtual_machine_packages", url.Values{"organization[id]": {d.cfg.Organization}})
	if err != nil {
		return []error{err}
	}
	return d.missing(found, "package", func(v Variant) string { return v.Package })
}

func (d *Driver) checkDiskTemplates(ctx context.Context) []error {
	found, err := list[permalink](ctx, d, "list disk templates", "disk_templates", "disk_templates",
		url.Values{"include_universal": {"true"}})
	if err != nil {
		return []error{err}
	}
	return d.missing(found, "disk_template", func(v Variant) string { return v.DiskTemplate })
}

// missing returns an error for each permalink in that setting of the variants that was
// not found.
func (d *Driver) missing(found []permalink, setting string, of func(Variant) string) []error {
	settings := make(map[string][]string) // by the permalink that they have
	variants := make(map[string][]string) // in the same way
	for _, name := range slices.Sorted(maps.Keys(d.cfg.Variants)) {
		if value := of(d.cfg.Variants[name]); !slices.Contains(found, permalink{value}) {
			settings[value] = append(settings[value], "variants."+name+"."+setting)
			variants[value] = append(variants[value], name)
		}
	}
	var errs []error
	for _, value := range slices.Sorted(maps.Keys(settings)) {
		errs = append(errs, &variantsError{&settingError{
			strings.Join(settings[value], ", "), value,
			"there is no " + strings.ReplaceAll(setting, "_", " ") + " with this permalink",
		}, variants[value]})
	}
	return errs
}
