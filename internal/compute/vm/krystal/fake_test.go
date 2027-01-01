package krystal

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/krystal/go-katapult/buildspec"

	"github.com/jimeh/onejob/internal/compute"
)

// These must never show up in an error.
const (
	tokenCanary    = "canary-token"
	userDataCanary = "canary-user-data"
	passwordCanary = "canary-password"
)

const (
	configName = "one"
	groupID    = "vmg_test"
)

var (
	installation      = compute.InstallationTag([]byte("ours"))
	otherInstallation = compute.InstallationTag([]byte("theirs"))
)

func testConfig() Config {
	return Config{
		Name:           configName,
		Token:          tokenCanary,
		Organization:   "org_test",
		Installation:   installation,
		Group:          groupID,
		AllowedSources: []netip.Prefix{netip.MustParsePrefix("203.0.113.10/32")},
		Port:           22,
		DataCenter:     "test-01",
		Network:        "test-01-public",
		Variants:       map[string]Variant{"small": {Package: "pkg-small", DiskTemplate: "ubuntu"}},
	}
}

// automatic returns the config of a driver that makes its groups.
func automatic() Config {
	cfg := testConfig()
	cfg.Group = ""
	return cfg
}

// wantedRule is what the config asks for, as text has it.
const wantedRule = "inbound TCP allow 22 [203.0.113.10/32]"

func newName() string {
	return compute.NewName(compute.ConfigTag(configName), compute.SetTag("ci", "set"))
}

// How long a new machine of the fake needs, counted from the request.
const (
	existsAfter   = 20 * time.Second
	builtAfter    = 50 * time.Second
	allocateAfter = 53 * time.Second
	startedAfter  = 70 * time.Second
	purgeTime     = 9 * time.Second
	// diskGoneFirst is how long a machine still exists after its disk was purged.
	diskGoneFirst = 6 * time.Second
	// stopTime is how long a machine needs to stop after it was deleted.
	stopTime = 30 * time.Second
)

// fakeVM is a virtual machine of the fake. One that was built changes its state
// by itself, until a test sets one.
type fakeVM struct {
	id, hostname, group string
	annotations         map[string]string
	state               string    // empty if it follows from the time of the request
	requested           time.Time // zero if a test added it
	created             time.Time
	foreign             bool      // onejob did not create it
	running             bool      // it had power when it was deleted
	deleted             time.Time // when it was moved to the trash
	gone                time.Time // when its purge ends
}

// postpone makes a machine that was just requested appear that much later.
func (v *fakeVM) postpone(delay time.Duration) {
	v.requested, v.created = v.requested.Add(delay), v.created.Add(delay)
}

func (v *fakeVM) powerState() string {
	age := time.Since(v.requested)
	switch {
	case v.state != "":
		return v.state
	case age < allocateAfter:
		return "stopped"
	case age < startedAfter:
		return "allocating"
	}
	return "started"
}

func (v *fakeVM) exists() bool {
	return !time.Now().Before(v.created) && (v.gone.IsZero() || time.Now().Before(v.gone))
}

func (v *fakeVM) hasDisk() bool {
	return v.exists() && (v.gone.IsZero() || time.Now().Before(v.gone.Add(-diskGoneFirst)))
}

type fakeGroup struct {
	id, name string
	created  time.Time
}

// fakeSecurityGroup is a security group. Its rules are by ID.
type fakeSecurityGroup struct {
	id, name          string
	inbound, outbound bool
	associations      []string
	rules             map[string]securityGroupRule
	changed           time.Time
}

// text returns a rule as text.
func (r securityGroupRule) text() string {
	return fmt.Sprintf("%s %s %s %s %s", r.Direction, r.Protocol, r.Action, r.Ports, r.Targets)
}

type fakeTask struct {
	ends   time.Time
	result string
}

// request is a request that the fake received.
type request struct {
	op string
	at time.Time
}

type exchange func() (*http.Response, error)

// cloud is a Krystal Cloud in memory. It fails the test if the driver changes
// something that is not its own.
type cloud struct {
	t *testing.T
	// pageSize limits the pages. noTotal is the operation whose list leaves out
	// their number and that of the items.
	pageSize int
	noTotal  string
	// ahead is how far the clock of Krystal is ahead of the local one. noDate
	// leaves out the header that shows it.
	ahead  time.Duration
	noDate bool
	// perMinute limits the requests of all drivers in each minute, if it is set.
	perMinute int
	// hangs makes builds stay as they are.
	hangs bool
	// intercept runs in place of an operation. It gets the number of the request,
	// from 1, and a function that has the usual effect.
	intercept map[string]func(n int, next exchange, req *http.Request) (*http.Response, error)

	// log has what the drivers logged.
	log logs
	// rule is the only one that a security group of a driver may have when it builds a
	// machine.
	rule string

	mu             sync.Mutex
	vms            []*fakeVM
	groups         []*fakeGroup
	securityGroups []*fakeSecurityGroup
	ids            int // that were given to groups and rules
	otherTrash     []any
	tasks          map[string]*fakeTask
	requests       []request
	specs          []buildspec.VirtualMachineSpec
	leaked         int // disks and addresses that a deletion left behind
	refused        int // requests beyond the limit
}

// newCloud returns a cloud with a virtual machine group and a security group that someone
// made, and a driver that has the group in its config.
func newCloud(t *testing.T) (*cloud, *Driver) {
	t.Helper()
	c := emptyCloud(t)
	c.groups = []*fakeGroup{{id: groupID, name: "made by hand"}}
	c.securityGroups = []*fakeSecurityGroup{{
		id: "sg_test", name: "made by hand", outbound: true, associations: []string{groupID},
	}}
	return c, c.driver()
}

// newAutomatic returns a cloud without groups and a driver that makes its own.
func newAutomatic(t *testing.T) (*cloud, *Driver) {
	t.Helper()
	c := emptyCloud(t)
	return c, c.driverWith(automatic())
}

func emptyCloud(t *testing.T) *cloud {
	t.Helper()
	return &cloud{
		t:        t,
		rule:     wantedRule,
		pageSize: 100,
		intercept: make(map[string]func(int, exchange, *http.Request) (
			*http.Response, error)),
		tasks: make(map[string]*fakeTask),
	}
}

// driver returns another driver with the usual config, as after a restart.
func (c *cloud) driver() *Driver {
	c.t.Helper()
	return c.driverWith(testConfig())
}

func (c *cloud) driverWith(cfg Config) *Driver {
	c.t.Helper()
	cfg.Logger = slog.New(slog.NewTextHandler(&c.log, nil))
	d, err := newDriver(cfg, connection{c, cfg})
	if err != nil {
		c.t.Fatal(err)
	}
	return d
}

// annotations returns those of a machine that was created with the name.
func annotations(name string) map[string]string {
	return map[string]string{
		"onejob": compute.ConfigTag(configName), "onejob-name": name, "onejob-installation": installation,
	}
}

// add adds a machine of that age, which was created with that host name.
func (c *cloud) add(hostname, state string, age time.Duration) *fakeVM {
	c.mu.Lock()
	defer c.mu.Unlock()
	v := &fakeVM{
		id: fmt.Sprintf("vm_%d", len(c.vms)+1), hostname: hostname, group: groupID,
		annotations: annotations(hostname), state: state, created: time.Now().Add(-age),
	}
	c.vms = append(c.vms, v)
	return v
}

// count returns how many requests of that kind there were, or all without one.
func (c *cloud) count(op string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, r := range c.requests {
		if op == "" || r.op == op {
			n++
		}
	}
	return n
}

// times returns when the requests of that kind came, in seconds after start.
func (c *cloud) times(op string, start time.Time) []int {
	c.mu.Lock()
	defer c.mu.Unlock()
	var times []int
	for _, r := range c.requests {
		if r.op == op {
			times = append(times, int(r.at.Sub(start).Seconds()))
		}
	}
	return times
}

// wantLogged checks how many lines of the log have that text.
func (c *cloud) wantLogged(text string, want int) {
	c.t.Helper()
	got := 0
	for line := range strings.Lines(c.log.String()) {
		if strings.Contains(line, text) {
			got++
		}
	}
	if got != want {
		c.t.Errorf("the log has %q in %d lines, want %d:\n%s", text, got, want, &c.log)
	}
}

// writes returns how many requests changed a group.
func (c *cloud) writes() int {
	n := 0
	for op := range groupWrites {
		n += c.count(op)
	}
	return n
}

// wantEmpty checks that nothing remains that costs money.
func (c *cloud) wantEmpty() {
	c.t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, v := range c.vms {
		if v.exists() {
			c.t.Errorf("%s still exists", v.id)
		}
	}
	if c.leaked > 0 {
		c.t.Errorf("%d machines left a disk behind", c.leaked)
	}
}

var operations = map[string]string{
	"POST organizations/organization/virtual_machines/build_from_spec": "create",
	"GET virtual_machines/builds/virtual_machine_build":                "build",
	"GET organizations/organization/virtual_machines":                  "list",
	"GET virtual_machines/virtual_machine":                             "get",
	"DELETE virtual_machines/virtual_machine":                          "delete",
	"GET organizations/organization/trash_objects":                     "trash",
	"DELETE trash_objects/trash_object":                                "purge",
	"GET tasks/task":                                                   "task",
	"GET organizations/organization/disks":                             "disks",
	"GET organizations/organization/security_groups":                   "security groups",
	"GET organizations/organization/virtual_machine_groups":            "groups",
	"GET virtual_machine_groups/virtual_machine_group":                 "group",
	"GET security_groups/security_group/rules":                         "rules",
	"GET data_centers/data_center":                                     "data center",
	"GET organizations/organization/available_networks":                "networks",
	"GET virtual_machine_packages":                                     "packages",
	"GET organizations/organization/disk_templates":                    "disk templates",
	"POST organizations/organization/virtual_machine_groups":           "create group",
	"POST organizations/organization/security_groups":                  "create security group",
	"PATCH security_groups/security_group":                             "update security group",
	"POST security_groups/security_group/rules":                        "create rule",
	"PATCH security_groups/rules/security_group_rule":                  "update rule",
	"DELETE security_groups/rules/security_group_rule":                 "delete rule",
}

// groupWrites are the operations that change a group.
var groupWrites = map[string]bool{
	"create group": true, "create security group": true, "update security group": true,
	"create rule": true, "update rule": true, "delete rule": true,
}

// connection is how one driver reaches the cloud.
type connection struct {
	*cloud
	cfg Config // of the driver
}

// RoundTrip implements http.RoundTripper.
func (c connection) RoundTrip(req *http.Request) (*http.Response, error) {
	if err := req.Context().Err(); err != nil {
		return nil, err
	}
	var body []byte
	if req.Body != nil {
		body, _ = io.ReadAll(req.Body)
		_ = req.Body.Close()
	}
	op, ok := operations[req.Method+" "+strings.TrimPrefix(req.URL.Path, "/core/v1/")]
	if !ok || req.URL.Host != "api.katapult.io" {
		c.t.Errorf("unexpected request: %s %s", req.Method, req.URL)
		return nil, errors.New("unexpected request")
	}
	if got := req.Header.Get("Authorization"); got != "Bearer "+tokenCanary {
		c.t.Errorf("%s: Authorization = %q", op, got)
	}
	if got := req.Header.Get("User-Agent"); got != "onejob" {
		c.t.Errorf("%s: User-Agent = %q", op, got)
	}

	c.mu.Lock()
	c.requests = append(c.requests, request{op, time.Now()})
	intercept := c.intercept[op]
	tooMany := c.exceeded()
	c.mu.Unlock()
	if tooMany {
		return refusal(429, "rate_limit_reached", nil), nil
	}
	next := func() (*http.Response, error) { return c.serve(op, req, body), nil }
	if intercept != nil {
		return intercept(c.count(op), next, req)
	}
	return next()
}

// exceeded reports whether the last request was beyond the limit.
func (c *cloud) exceeded() bool {
	minute, n := time.Now().Truncate(time.Minute), 0
	for _, r := range c.requests {
		if !r.at.Before(minute) {
			n++
		}
	}
	if c.perMinute == 0 || n <= c.perMinute {
		return false
	}
	c.refused++
	return true
}

// serve has the usual effect of an operation and returns its answer.
func (c connection) serve(op string, req *http.Request, body []byte) *http.Response {
	c.mu.Lock()
	defer c.mu.Unlock()
	resp := c.operate(op, req, body)
	if !c.noDate {
		resp.Header.Set("Date", time.Now().Add(c.ahead).UTC().Format(http.TimeFormat))
	}
	return resp
}

func (c connection) operate(op string, req *http.Request, body []byte) *http.Response {
	if groupWrites[op] {
		return c.write(op, body)
	}
	query := req.URL.Query()
	switch op {
	case "create":
		return c.create(body)
	case "build":
		return c.build(query.Get("virtual_machine_build[id]"))
	case "list":
		key, value := query.Get("annotations[][key]"), query.Get("annotations[][value]")
		if key != "onejob" || value != compute.ConfigTag(configName) {
			c.t.Errorf("list has the filter %q = %q", key, value)
		}
		var found []any
		for _, v := range c.vms {
			if v.exists() && v.deleted.IsZero() && v.annotations[key] == value {
				found = append(found, map[string]any{"id": v.id, "hostname": v.hostname})
			}
		}
		return c.page(op, req, "virtual_machines", found)
	case "get":
		v, refusal := c.find(query.Get("virtual_machine[id]"))
		if refusal != nil {
			return refusal
		}
		list := []any{}
		for key, value := range v.annotations {
			list = append(list, map[string]any{"key": key, "value": value})
		}
		return answer(200, map[string]any{"virtual_machine": c.details(v), "annotations": list})
	case "delete":
		return c.delete(body)
	case "trash":
		found := slices.Clone(c.otherTrash)
		for _, v := range c.vms {
			if v.exists() && !v.deleted.IsZero() {
				found = append(found, v.trashObject(), map[string]any{
					"id": "trash_disk_" + v.id, "object_id": "disk_" + v.id, "object_type": "Disk",
				})
			}
		}
		return c.page(op, req, "trash_objects", found)
	case "purge":
		return c.purge(body)
	case "task":
		id := query.Get("task[id]")
		return answer(200, map[string]any{"task": c.tasks[id].details(id)})
	case "disks":
		found := []any{map[string]any{"id": "disk_unused", "virtual_machine_disk": nil}}
		for _, v := range c.vms {
			if v.hasDisk() {
				found = append(found, map[string]any{
					"id": "disk_" + v.id, "virtual_machine_disk": map[string]any{
						"virtual_machine": map[string]any{
							"id": v.id, "fqdn": v.hostname + ".test.example.com",
						},
					},
				})
			}
		}
		return c.page(op, req, "disk", found)
	case "security groups":
		found := []any{}
		for _, g := range c.securityGroups {
			found = append(found, map[string]any{
				"id": g.id, "name": g.name, "allow_all_inbound": g.inbound,
				"allow_all_outbound": g.outbound, "associations": append([]string{}, g.associations...),
			})
		}
		return c.page(op, req, "security_groups", found)
	case "groups":
		found := []any{}
		for _, g := range c.groups {
			found = append(found, map[string]any{"id": g.id, "name": g.name, "created_at": g.created.Unix()})
		}
		return answer(200, map[string]any{"virtual_machine_groups": found})
	case "group":
		if id := query.Get("virtual_machine_group[id]"); !c.hasGroup(id) {
			return refusal(404, "virtual_machine_group_not_found", nil)
		}
		return answer(200, map[string]any{})
	case "rules":
		found := []any{}
		if g := c.securityGroup(query.Get("security_group[id]")); g != nil {
			for _, id := range slices.Sorted(maps.Keys(g.rules)) {
				r := g.rules[id]
				r.ID = id
				found = append(found, r)
			}
		}
		return c.page(op, req, "security_group_rules", found)
	case "data center":
		if query.Get("data_center[permalink]") != "test-01" {
			return refusal(404, "data_center_not_found", nil)
		}
		return answer(200, map[string]any{})
	case "networks":
		network := func(permalink any, dataCenter string) any {
			return map[string]any{"permalink": permalink, "data_center": map[string]any{"permalink": dataCenter}}
		}
		return answer(200, map[string]any{"networks": []any{
			network(nil, "test-01"), network("test-02-public", "test-02"), network("test-01-public", "test-01"),
		}})
	case "packages":
		return c.page(op, req, "virtual_machine_packages", []any{
			map[string]any{"permalink": nil}, map[string]any{"permalink": "pkg-small"},
		})
	case "disk templates":
		if query.Get("include_universal") != "true" {
			c.t.Error("the list of disk templates does not include the universal ones")
		}
		return c.page(op, req, "disk_templates", []any{map[string]any{"permalink": "ubuntu"}})
	}
	panic("unknown operation " + op)
}

func (c *cloud) hasGroup(id string) bool {
	return slices.ContainsFunc(c.groups, func(g *fakeGroup) bool { return g.id == id })
}

func (c *cloud) securityGroup(id string) *fakeSecurityGroup {
	for _, g := range c.securityGroups {
		if g.id == id {
			return g
		}
	}
	return nil
}

// deleteGroup deletes a virtual machine group like someone else would.
func (c *cloud) deleteGroup(id string) {
	c.groups = slices.DeleteFunc(c.groups, func(g *fakeGroup) bool { return g.id == id })
	for _, g := range c.securityGroups {
		g.associations = slices.DeleteFunc(g.associations, func(a string) bool { return a == id })
	}
	for _, v := range c.vms {
		if v.group == id {
			v.group = ""
		}
	}
}

// write changes a group. It fails the test if that is not one of the driver.
func (c connection) write(op string, body []byte) *http.Response {
	var req struct {
		Organization  object
		SecurityGroup object          `json:"security_group"`
		Rule          object          `json:"security_group_rule"`
		Properties    json.RawMessage `json:"properties"`
	}
	var properties struct {
		Name         string
		Segregate    *bool
		Inbound      *bool `json:"allow_all_inbound"`
		Outbound     *bool `json:"allow_all_outbound"`
		Associations []string
		securityGroupRule
	}
	if err := json.Unmarshal(body, &req); err != nil {
		c.t.Errorf("%s: %v", op, err)
	}
	if req.Properties != nil {
		if err := json.Unmarshal(req.Properties, &properties); err != nil {
			c.t.Errorf("%s: %v", op, err)
		}
	}
	ours := "onejob-" + compute.ConfigTag(c.cfg.Name) + "-" + c.cfg.Installation
	if c.cfg.Group != "" {
		c.t.Errorf("%s, although the config has a group", op)
	}
	c.ids++

	if strings.HasPrefix(op, "create ") && op != "create rule" &&
		(req.Organization.ID != "org_test" || properties.Name != ours) {
		c.t.Errorf("%s: %s", op, body)
	}
	if op == "create group" {
		if properties.Segregate == nil || *properties.Segregate {
			c.t.Errorf("%s: %s, want it not to be segregated", op, body)
		}
		g := &fakeGroup{id: fmt.Sprintf("vmg_%d", c.ids), name: properties.Name, created: time.Now()}
		c.groups = append(c.groups, g)
		return answer(200, map[string]any{"virtual_machine_group": map[string]any{"id": g.id}})
	}

	var g *fakeSecurityGroup
	switch op {
	case "create security group":
		if slices.ContainsFunc(c.securityGroups, func(g *fakeSecurityGroup) bool { return g.name == properties.Name }) {
			return refusal(422, "validation_error", map[string]any{"errors": []string{"Name has already been taken"}})
		}
		g = &fakeSecurityGroup{id: fmt.Sprintf("sg_%d", c.ids), name: properties.Name}
	case "update security group", "create rule":
		g = c.securityGroup(req.SecurityGroup.ID)
	default:
		for _, candidate := range c.securityGroups {
			if _, ok := candidate.rules[req.Rule.ID]; ok {
				g = candidate
			}
		}
		if g == nil {
			return refusal(404, "security_group_rule_not_found", nil)
		}
	}
	if g == nil || g.name != ours {
		c.t.Errorf("%s: %s, which is not about a group of the driver", op, body)
		return refusal(404, "security_group_not_found", nil)
	}

	switch op {
	case "create security group", "update security group":
		if slices.ContainsFunc(properties.Associations, func(id string) bool { return !c.hasGroup(id) }) {
			return refusal(422, "validation_error", map[string]any{"errors": []string{"Resource must exist"}})
		}
		if op == "create security group" {
			c.securityGroups = append(c.securityGroups, g)
			g.rules = make(map[string]securityGroupRule)
		}
		g.inbound, g.outbound, g.associations = *properties.Inbound, *properties.Outbound, properties.Associations
	case "create rule":
		g.rules[fmt.Sprintf("rule_%d", c.ids)] = properties.securityGroupRule
	case "update rule":
		g.rules[req.Rule.ID] = properties.securityGroupRule
	case "delete rule":
		delete(g.rules, req.Rule.ID)
	}
	g.changed = time.Now()
	return answer(200, map[string]any{"security_group": map[string]any{"id": g.id}})
}

// checkProtected fails the test if a new machine in the group could be reached by more
// than the config allows.
func (c connection) checkProtected(group string) {
	i := slices.IndexFunc(c.securityGroups, func(g *fakeSecurityGroup) bool {
		return !g.inbound && slices.Contains(g.associations, group)
	})
	if i < 0 || !c.hasGroup(group) {
		c.t.Errorf("a machine is created in the group %q, which has no security group", group)
		return
	}
	if c.cfg.Group != "" {
		return
	}
	g := c.securityGroups[i]
	if age := time.Since(g.changed); age < settleTime {
		c.t.Errorf("a machine is created %s after a change of its security group", age)
	}
	var rules []string
	for _, r := range g.rules {
		rules = append(rules, r.text())
	}
	if !slices.Equal(rules, []string{c.rule}) || !g.outbound {
		c.t.Errorf("a machine is created with the rules %q and outgoing traffic = %v, want only %q",
			rules, g.outbound, c.rule)
	}
}

func (c *cloud) details(v *fakeVM) map[string]any {
	var group any
	if v.group != "" {
		group = map[string]any{"id": v.group}
	}
	return map[string]any{
		"id": v.id, "hostname": v.hostname, "name": v.hostname, "state": v.powerState(),
		"created_at": v.created.Add(c.ahead).Unix(), "group": group,
		"ip_addresses": []any{
			map[string]any{"address": "2001:db8::1"},
			map[string]any{"address": "192.0.2.1"},
			map[string]any{"address": "192.0.2.2"},
		},
		"initial_root_password": passwordCanary,
		"cloud_init":            map[string]any{"user_data": userDataCanary},
	}
}

func (v *fakeVM) trashObject() map[string]any {
	return map[string]any{
		"id": "trash_" + v.id, "object_id": v.id, "object_type": "VirtualMachine",
	}
}

func (t *fakeTask) details(id string) map[string]any {
	status := "running"
	if !time.Now().Before(t.ends) {
		status = t.result
	}
	return map[string]any{"id": id, "status": status}
}

// find returns a machine, or the answer that there is none that can be used.
func (c *cloud) find(id string) (*fakeVM, *http.Response) {
	for _, v := range c.vms {
		switch {
		case v.id != id || !v.exists():
			continue
		case !v.deleted.IsZero():
			return nil, refusal(406, "object_in_trash", map[string]any{"trash_object": v.trashObject()})
		}
		return v, nil
	}
	return nil, refusal(404, "virtual_machine_not_found", nil)
}

func (c connection) create(body []byte) *http.Response {
	var req struct {
		Organization struct{ ID string }
		XML          string
		Annotations  []struct{ Key, Value string }
	}
	if err := json.Unmarshal(body, &req); err != nil {
		c.t.Errorf("create: %v", err)
	}
	if req.Organization.ID != "org_test" {
		c.t.Errorf("create: organization = %q", req.Organization.ID)
	}
	spec, err := buildspec.FromXML(strings.NewReader(req.XML))
	if err != nil {
		c.t.Errorf("create: %v", err)
	}
	got := make(map[string]string)
	for _, a := range req.Annotations {
		got[a.Key] = a.Value
	}
	want := annotations(spec.Name)
	want["onejob-installation"] = c.cfg.Installation
	if len(req.Annotations) != len(want) || !maps.Equal(got, want) {
		c.t.Errorf("create: annotations = %v, want %v", req.Annotations, want)
	}
	c.checkProtected(spec.Group.ID)
	c.specs = append(c.specs, *spec)
	v := &fakeVM{
		id: fmt.Sprintf("vm_%d", len(c.vms)+1), hostname: spec.Hostname, group: spec.Group.ID,
		annotations: got, requested: time.Now(), created: time.Now().Add(existsAfter),
	}
	c.vms = append(c.vms, v)
	return answer(201, map[string]any{
		"virtual_machine_build": map[string]any{"id": "build_" + v.id, "state": "draft"},
		"hostname":              v.hostname,
	})
}

func (c *cloud) buildState(v *fakeVM) string {
	switch age := time.Since(v.requested); {
	case age < existsAfter:
		return "pending"
	case age < builtAfter || c.hangs:
		return "building"
	}
	return "complete"
}

func (c *cloud) build(id string) *http.Response {
	for _, v := range c.vms {
		if "build_"+v.id != id {
			continue
		}
		var made any
		if !time.Now().Before(v.created) {
			made = map[string]any{"id": v.id}
		}
		return answer(200, map[string]any{"virtual_machine_build": map[string]any{
			"id": id, "state": c.buildState(v), "virtual_machine": made, "spec_xml": userDataCanary,
		}})
	}
	return refusal(404, "build_not_found", nil)
}

func (c *cloud) delete(body []byte) *http.Response {
	var req struct {
		VirtualMachine struct{ ID string } `json:"virtual_machine"`
	}
	_ = json.Unmarshal(body, &req)
	v, refusal := c.find(req.VirtualMachine.ID)
	if refusal != nil {
		return refusal
	}
	if v.foreign {
		c.t.Errorf("the driver deleted %s, which is not its own", v.id)
	}
	if !v.requested.IsZero() && c.buildState(v) != "complete" {
		c.leaked++
	}
	v.running = v.powerState() == "started"
	v.deleted = time.Now()
	return answer(200, map[string]any{
		"trash_object": v.trashObject(), "virtual_machine": c.details(v),
	})
}

func (c *cloud) purge(body []byte) *http.Response {
	var req struct {
		TrashObject map[string]string `json:"trash_object"`
	}
	_ = json.Unmarshal(body, &req)
	for _, v := range c.vms {
		if v.deleted.IsZero() || !v.exists() || req.TrashObject["id"] != "trash_"+v.id {
			continue
		}
		if v.foreign {
			c.t.Errorf("the driver purged %s, which is not its own", v.id)
		}
		id, task := fmt.Sprintf("task_%d", len(c.tasks)+1), &fakeTask{time.Now(), "failed"}
		if !v.running || time.Since(v.deleted) >= stopTime {
			task = &fakeTask{time.Now().Add(purgeTime), "completed"}
			v.gone = task.ends
		}
		c.tasks[id] = task
		return answer(200, map[string]any{"task": map[string]any{"id": id, "status": "pending"}})
	}
	c.t.Errorf("the driver purged %v, which is not a machine of its own", req.TrashObject)
	return refusal(404, "trash_object_not_found", nil)
}

func (c *cloud) page(op string, req *http.Request, key string, items []any) *http.Response {
	query := req.URL.Query()
	if op != "rules" && query.Get("organization[id]") != "org_test" || query.Get("per_page") != "100" {
		c.t.Errorf("list of %s has the query %v", key, query)
	}
	var page int
	_, _ = fmt.Sscan(query.Get("page"), &page)
	pages := (len(items) + c.pageSize - 1) / c.pageSize
	from := min(max(page-1, 0)*c.pageSize, len(items))
	part := items[from:min(from+c.pageSize, len(items))]
	pagination := map[string]any{"current_page": page, "total_pages": pages, "total": len(items)}
	if c.noTotal == op {
		pagination["total_pages"], pagination["total"] = nil, nil
	}
	return answer(200, map[string]any{key: append([]any{}, part...), "pagination": pagination})
}

// logs is a log that several goroutines can write to.
type logs struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *logs) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *logs) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

func answer(status int, body any) *http.Response {
	data, err := json.Marshal(body)
	if err != nil {
		panic(err)
	}
	return text(status, string(data))
}

// refusal is the answer that a request failed.
func refusal(status int, code string, detail any) *http.Response {
	return answer(status, map[string]any{"error": map[string]any{
		"code": code, "description": "Made up", "detail": detail,
	}})
}

func text(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{},
		Body:       io.NopCloser(bytes.NewBufferString(body)),
	}
}

// always answers every request of a kind in the same way.
func always(status int, body string) func(int, exchange, *http.Request) (*http.Response, error) {
	return func(int, exchange, *http.Request) (*http.Response, error) {
		return text(status, body), nil
	}
}

// first answers the first requests of a kind in the same way, and the others as
// usual.
func first(count, status int, body string) func(int, exchange, *http.Request) (*http.Response, error) {
	return func(n int, next exchange, _ *http.Request) (*http.Response, error) {
		if n <= count {
			return text(status, body), nil
		}
		return next()
	}
}

// loseAnswer has the usual effect, but the driver does not get the answer.
func loseAnswer(_ int, next exchange, _ *http.Request) (*http.Response, error) {
	_, _ = next()
	return nil, io.ErrUnexpectedEOF
}

// hang never answers.
func hang(_ int, _ exchange, req *http.Request) (*http.Response, error) {
	<-req.Context().Done()
	return nil, req.Context().Err()
}
