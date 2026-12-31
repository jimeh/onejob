package krystal

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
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

func testConfig() Config {
	return Config{
		Name:         configName,
		Token:        tokenCanary,
		Organization: "org_test",
		Group:        groupID,
		DataCenter:   "test-01",
		Network:      "test-01-public",
		Variants:     map[string]Variant{"small": {Package: "pkg-small", DiskTemplate: "ubuntu"}},
	}
}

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

	mu             sync.Mutex
	vms            []*fakeVM
	securityGroups []any
	otherTrash     []any
	tasks          map[string]*fakeTask
	requests       []request
	specs          []buildspec.VirtualMachineSpec
	leaked         int // disks and addresses that a deletion left behind
	refused        int // requests beyond the limit
}

func newCloud(t *testing.T) (*cloud, *Driver) {
	t.Helper()
	c := &cloud{
		t:        t,
		pageSize: 100,
		intercept: make(map[string]func(int, exchange, *http.Request) (
			*http.Response, error)),
		securityGroups: []any{map[string]any{"id": "sg_test", "associations": []string{groupID}}},
		tasks:          make(map[string]*fakeTask),
	}
	return c, c.driver()
}

// driver returns another driver, as after a restart.
func (c *cloud) driver() *Driver {
	c.t.Helper()
	d, err := newDriver(testConfig(), c)
	if err != nil {
		c.t.Fatal(err)
	}
	return d
}

// annotations returns those of a machine that was created with the name.
func annotations(name string) map[string]string {
	return map[string]string{"onejob": compute.ConfigTag(configName), "onejob-name": name}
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
}

// RoundTrip implements http.RoundTripper.
func (c *cloud) RoundTrip(req *http.Request) (*http.Response, error) {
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
func (c *cloud) serve(op string, req *http.Request, body []byte) *http.Response {
	c.mu.Lock()
	defer c.mu.Unlock()
	resp := c.operate(op, req, body)
	if !c.noDate {
		resp.Header.Set("Date", time.Now().Add(c.ahead).UTC().Format(http.TimeFormat))
	}
	return resp
}

func (c *cloud) operate(op string, req *http.Request, body []byte) *http.Response {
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
		return c.page(op, req, "security_groups", c.securityGroups)
	}
	panic("unknown operation " + op)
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

func (c *cloud) create(body []byte) *http.Response {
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
	if want := annotations(spec.Name); len(req.Annotations) != 2 || !maps.Equal(got, want) {
		c.t.Errorf("create: annotations = %v, want %v", req.Annotations, want)
	}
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
	if query.Get("organization[id]") != "org_test" || query.Get("per_page") != "100" {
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
