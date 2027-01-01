package krystal

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jimeh/onejob/internal/compute"
)

const (
	// prepareTimeout limits one attempt to prepare the groups, with the delays after
	// too many requests.
	prepareTimeout = 30 * time.Second
	// preparedFor is how long a success without a change counts, so that machines that
	// are created together do not each need the requests.
	preparedFor = 10 * time.Second
	// settleTime is how long a change of a security group may need to be in force. It
	// took up to 23 seconds.
	settleTime = 30 * time.Second
)

const (
	pathMachineGroups     = "virtual_machine_groups"
	pathMachineGroup      = pathMachineGroups + "/virtual_machine_group"
	pathSecurityGroups    = "security_groups"
	pathSecurityGroup     = pathSecurityGroups + "/security_group"
	pathSecurityGroupRule = pathSecurityGroups + "/rules/security_group_rule"
)

// prepared is the result of an attempt to prepare the groups.
type prepared struct {
	group string // the ID of the virtual machine group
	err   error
	// began is when the attempt had its turn.
	began, ended time.Time
	// changed means that the attempt changed the security group. Nobody has looked yet
	// whether that had an effect.
	changed bool
}

type securityGroup struct {
	ID           string   `json:"id"`
	Name         string   `json:"name"`
	Inbound      *bool    `json:"allow_all_inbound"`
	Outbound     *bool    `json:"allow_all_outbound"`
	Associations []string `json:"associations"`
}

type securityGroupRule struct {
	ID        string   `json:"id,omitempty"`
	Direction string   `json:"direction"`
	Protocol  string   `json:"protocol"`
	Action    string   `json:"action"`
	Ports     string   `json:"ports"`
	Targets   []string `json:"targets"`
}

// groupName returns the name of both groups that the driver makes. It finds them by
// that name, so the format must stay compatible.
func (d *Driver) groupName() string {
	return "onejob-" + compute.ConfigTag(d.cfg.Name) + "-" + d.cfg.Installation
}

// prepare makes sure that there is a virtual machine group for new machines and that a
// security group protects it. Only one attempt runs at a time. A caller that had to
// wait gets the result of an attempt that ended meanwhile, also if it failed. But if it
// failed after its own caller had no time left, the next caller makes another attempt.
//
// It fails once another driver has taken over, also if that happens meanwhile. A new driver
// first waits for the requests for machines that the old one was sending, because those must
// not come between a change of the security group and the moment when it is in force.
//
// A success is not enough to request a machine, see readyGroup.
func (d *Driver) prepare(ctx context.Context) (prepared, error) {
	began := time.Now()
	select {
	case d.preparing <- struct{}{}:
		defer func() { <-d.preparing }()
	case <-ctx.Done():
		return prepared{}, fmt.Errorf("krystal: waiting for the groups: %w", ctx.Err())
	}
	if err := d.superseded(); err != nil {
		return prepared{}, err
	}
	if err := d.awaitOldRequests(ctx); err != nil {
		return prepared{}, err
	}
	if last := d.prepared; last.ended.After(began) ||
		last.err == nil && !last.changed && time.Since(last.ended) < preparedFor {
		return last, last.err
	}

	limited, cancel := context.WithTimeout(ctx, prepareTimeout)
	defer cancel()
	p := prepared{group: d.cfg.Group, began: time.Now()}
	_, before := d.lastChange()
	if p.group != "" {
		p.err = d.checkAssociation(limited)
	} else {
		p.group, p.err = d.makeGroups(limited)
		if isMissingScope(p.err) {
			// Krystal also names scopes that are only enough to look for the groups.
			p.err = fmt.Errorf("%w; without a group in the config, the token needs the scopes "+
				"virtual_machine_groups and security_groups", p.err)
		}
	}
	_, after := d.lastChange()
	p.ended, p.changed = time.Now(), after != before
	d.prepared = p
	if p.err != nil && ctx.Err() != nil {
		d.prepared = prepared{} // The failure says nothing about the groups.
	} else {
		d.noteGroups(p.began, p.err)
	}
	return p, p.err
}

// readyGroup returns the ID of the virtual machine group once a machine may be requested
// in it. It waits until the last change of the security group is in force. After that, it
// looks at the groups again, because the change may not have been made, or another call
// may have found something else meanwhile. It also looks again if the attempt that made
// the change took so long that there is nothing left to wait.
func (d *Driver) readyGroup(ctx context.Context) (string, error) {
	for {
		p, err := d.prepare(ctx)
		if err != nil {
			return "", err
		}
		at, _ := d.lastChange()
		left := settleTime - time.Since(at)
		if left <= 0 && !p.changed {
			return p.group, nil
		}
		if err := wait(ctx, left); err != nil {
			return "", fmt.Errorf("krystal: waiting for the security group to be in force: %w", err)
		}
	}
}

// beginChange must come right before each request that changes a group. It returns an error
// if another driver has taken over, and otherwise notes a change of a security group.
func (d *Driver) beginChange(security bool) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.latest != d {
		return errSuperseded
	}
	if security {
		d.changed = time.Now()
		d.changes++
	}
	return nil
}

// noteChange notes that a change of the security group may be made right now.
func (d *Driver) noteChange() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.changed = time.Now()
	d.changes++
}

// lastChange returns when the last change was noted, and how many were.
func (d *Driver) lastChange() (time.Time, int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.changed, d.changes
}

// checkAssociation returns an error if the virtual machine group in the config has no
// security group, because its machines would be open to the internet until they have
// loaded a firewall of their own.
func (d *Driver) checkAssociation(ctx context.Context) error {
	groups, err := d.securityGroups(ctx)
	if err != nil {
		return err
	}
	if slices.ContainsFunc(groups, func(g securityGroup) bool {
		return slices.Contains(g.Associations, d.cfg.Group)
	}) {
		return nil
	}

	err = d.checkMachineGroup(ctx)
	if err == nil {
		return &settingError{
			"group", d.cfg.Group, "no security group is associated with the virtual machine group",
		}
	}
	if _, wrong := errors.AsType[*settingError](err); wrong {
		return err
	}
	unclear := &settingError{
		"group", d.cfg.Group,
		"no security group is associated with the virtual machine group, or its ID is wrong",
	}
	if !isMissingScope(err) {
		return fmt.Errorf("%s: %w", unclear, err)
	}
	return unclear
}

// checkMachineGroup returns a settingError if the virtual machine group in the config
// does not exist.
func (d *Driver) checkMachineGroup(ctx context.Context) error {
	var answer map[string]any // Something in between can answer with a page.
	err := d.call(ctx, "get virtual machine group", get(pathMachineGroup,
		url.Values{"virtual_machine_group[id]": {d.cfg.Group}}), &answer)
	if isAnswer(err, http.StatusNotFound, "virtual_machine_group_not_found") {
		return &settingError{"group", d.cfg.Group, "there is no virtual machine group with this ID"}
	}
	return err
}

// makeGroups finds the groups of the driver, and makes and repairs what is missing or
// wrong. It can end after every request, because the next attempt looks at everything
// again. A security group without a rule lets nothing in.
func (d *Driver) makeGroups(ctx context.Context) (string, error) {
	group, err := d.makeMachineGroup(ctx)
	if err != nil {
		return "", err
	}
	id, err := d.makeSecurityGroup(ctx, group)
	if err != nil {
		return "", err
	}
	return group, d.makeRule(ctx, id)
}

func (d *Driver) makeMachineGroup(ctx context.Context) (string, error) {
	type machineGroup struct {
		ID        string `json:"id"`
		Name      string `json:"name"`
		CreatedAt int64  `json:"created_at"`
	}
	const operation = "list virtual machine groups"
	var found struct {
		Groups []machineGroup `json:"virtual_machine_groups"`
	}
	err := d.call(ctx, operation, get(pathOrganization+pathMachineGroups,
		url.Values{"organization[id]": {d.cfg.Organization}}), &found)
	if err != nil {
		return "", err
	}
	// Without the list, it would look as if there was no group.
	if found.Groups == nil {
		return "", fmt.Errorf("krystal: %s: %w", operation, errAnswer)
	}
	ours := slices.DeleteFunc(found.Groups, func(g machineGroup) bool {
		return g.Name != d.groupName()
	})
	if len(ours) == 0 {
		return d.createObject(ctx, "virtual_machine_group", map[string]any{
			"name": d.groupName(), "segregate": false,
		})
	}
	// Krystal does not keep the name unique, so every attempt must choose the same one.
	oldest := slices.MinFunc(ours, func(a, b machineGroup) int {
		return cmp.Or(cmp.Compare(a.CreatedAt, b.CreatedAt), cmp.Compare(a.ID, b.ID))
	})
	if oldest.ID == "" {
		return "", fmt.Errorf("krystal: %s: %w", operation, errAnswer)
	}
	return oldest.ID, nil
}

// makeSecurityGroup returns the ID of the security group, which then is associated with
// the virtual machine group and lets in nothing but what its rules say.
func (d *Driver) makeSecurityGroup(ctx context.Context, group string) (string, error) {
	groups, err := d.securityGroups(ctx)
	if err != nil {
		return "", err
	}
	properties := map[string]any{
		"allow_all_inbound": false, "allow_all_outbound": true, "associations": []string{group},
	}
	i := slices.IndexFunc(groups, func(g securityGroup) bool { return g.Name == d.groupName() })
	if i < 0 {
		properties["name"] = d.groupName()
		return d.createObject(ctx, "security_group", properties)
	}
	g := groups[i]
	if g.ID == "" || g.Inbound == nil || g.Outbound == nil || g.Associations == nil {
		return "", fmt.Errorf("krystal: list security groups: %w", errAnswer)
	}
	associated := slices.Contains(g.Associations, group)
	if associated && !*g.Inbound && *g.Outbound {
		return g.ID, nil
	}
	// The new associations replace all old ones.
	if !associated {
		g.Associations = append(g.Associations, group)
	}
	properties["associations"] = g.Associations
	return g.ID, d.call(ctx, "update security group", change(http.MethodPatch, pathSecurityGroup,
		map[string]any{"security_group": object{g.ID}, "properties": properties}), nil)
}

// createObject creates something in the organization and returns its ID. An attempt
// whose answer was lost is not repeated, because that could create two.
func (d *Driver) createObject(
	ctx context.Context, kind string, properties map[string]any,
) (string, error) {
	operation := "create " + strings.ReplaceAll(kind, "_", " ")
	var answer map[string]any
	err := d.call(ctx, operation, change(http.MethodPost, pathOrganization+kind+"s", map[string]any{
		"organization": object{d.cfg.Organization}, "properties": properties,
	}), &answer)
	if err != nil {
		return "", err
	}
	made, _ := answer[kind].(map[string]any)
	id, _ := made["id"].(string)
	if id == "" {
		return "", fmt.Errorf("krystal: %s: %w", operation, errAnswer)
	}
	return id, nil
}

// makeRule makes sure that the security group has exactly one rule, which lets the
// allowed sources connect over SSH.
func (d *Driver) makeRule(ctx context.Context, group string) error {
	const operation = "list security group rules"
	rules, err := pages[securityGroupRule](ctx, d, operation, pathSecurityGroup+"/rules",
		"security_group_rules", url.Values{"security_group[id]": {group}})
	if err != nil {
		return err
	}
	if slices.ContainsFunc(rules, func(r securityGroupRule) bool { return r.ID == "" }) {
		return fmt.Errorf("krystal: %s: %w", operation, errAnswer)
	}
	wanted := d.rule()
	if len(rules) == 0 {
		return d.call(ctx, "create security group rule", change(http.MethodPost, pathSecurityGroup+"/rules",
			map[string]any{"security_group": object{group}, "properties": wanted}), nil)
	}
	keep := slices.IndexFunc(rules, wanted.equals)
	if keep < 0 {
		keep = 0
		err := d.call(ctx, "update security group rule", change(http.MethodPatch, pathSecurityGroupRule,
			map[string]any{"security_group_rule": object{rules[keep].ID}, "properties": wanted}), nil)
		if err != nil {
			return err
		}
	}
	for i, r := range rules {
		if i == keep {
			continue
		}
		err := d.call(ctx, "delete security group rule", change(http.MethodDelete, pathSecurityGroupRule,
			map[string]object{"security_group_rule": {r.ID}}), nil)
		if err != nil && !isAnswer(err, http.StatusNotFound, "security_group_rule_not_found") {
			return err
		}
	}
	return nil
}

func (d *Driver) rule() securityGroupRule {
	targets := make([]string, 0, len(d.cfg.AllowedSources))
	for _, source := range d.cfg.AllowedSources {
		targets = append(targets, source.String())
	}
	return securityGroupRule{
		Direction: "inbound", Protocol: "TCP", Action: "allow",
		Ports: strconv.Itoa(int(d.cfg.Port)), Targets: normalized(targets),
	}
}

// equals reports whether another rule has the same effect as this one, whose targets are
// normalized.
func (r securityGroupRule) equals(other securityGroupRule) bool {
	return r.Direction == other.Direction && r.Protocol == other.Protocol && r.Action == other.Action &&
		r.Ports == other.Ports && slices.Equal(r.Targets, normalized(other.Targets))
}

// normalized returns the targets in a form that can be compared: sorted, without
// duplicates, and each address as a prefix. Krystal keeps them as they were written.
func normalized(targets []string) []string {
	targets = slices.Clone(targets)
	for i, target := range targets {
		if address, err := netip.ParseAddr(target); err == nil {
			targets[i] = netip.PrefixFrom(address, address.BitLen()).String()
		} else if prefix, err := netip.ParsePrefix(target); err == nil {
			targets[i] = prefix.String()
		}
	}
	slices.Sort(targets)
	return slices.Compact(targets)
}

func (d *Driver) securityGroups(ctx context.Context) ([]securityGroup, error) {
	return list[securityGroup](ctx, d,
		"list security groups", pathSecurityGroups, "security_groups", nil)
}
