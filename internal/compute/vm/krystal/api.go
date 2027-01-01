package krystal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/krystal/go-katapult"

	"github.com/jimeh/onejob/internal/compute"
	"github.com/jimeh/onejob/internal/compute/vm"
)

const (
	// Krystal does not say when a request that exceeded the limit can be repeated.
	// The longest delay keeps callers from using up the limit with repetitions.
	firstDelay = 5 * time.Second
	maxDelay   = 40 * time.Second
)

const (
	pathMachine      = "virtual_machines/virtual_machine"
	pathBuild        = "virtual_machines/builds/virtual_machine_build"
	pathTrashObject  = "trash_objects/trash_object"
	pathTask         = "tasks/task"
	pathOrganization = "organizations/organization/"
)

// These annotations are on every machine of onejob. A new version must find the
// machines of an older one, so they must stay compatible.
const (
	// annotationConfig holds the tag of the compute config, so that the API can
	// filter the list. It does not prove that a machine belongs to it.
	annotationConfig = "onejob"
	// annotationName holds the requested name. Unlike the host name, it stays the
	// same if someone renames the machine.
	annotationName = "onejob-name"
	// annotationInstallation holds the tag of the installation. Machines of older
	// versions do not have it.
	annotationInstallation = "onejob-installation"
)

// These types leave out the user data and the initial root password, so that they
// cannot end up in a log.
type (
	object struct {
		ID string `json:"id"`
	}
	virtualMachine struct {
		ID          string           `json:"id"`
		State       string           `json:"state"`
		CreatedAt   int64            `json:"created_at"`
		Group       nullable[object] `json:"group"`
		IPAddresses []struct {
			Address string `json:"address"`
		} `json:"ip_addresses"`
	}
	annotation struct {
		Key   string `json:"key"`
		Value string `json:"value"`
	}
	build struct {
		ID             string  `json:"id"`
		State          string  `json:"state"`
		VirtualMachine *object `json:"virtual_machine"`
	}
	trashObject struct {
		ID         string `json:"id"`
		ObjectID   string `json:"object_id"`
		ObjectType string `json:"object_type"`
	}
	task struct {
		ID     string `json:"id"`
		Status string `json:"status"`
	}
)

// nullable tells a value that Krystal says is null from one that is missing.
type nullable[T any] struct {
	present bool
	value   *T // nil if it is null
}

// UnmarshalJSON implements json.Unmarshaler. It is only called for a value that is
// present.
func (n *nullable[T]) UnmarshalJSON(data []byte) error {
	n.present = true
	return json.Unmarshal(data, &n.value)
}

var (
	errAnswer  = errors.New("unexpected answer")
	errNotOurs = errors.New("the machine does not belong to this compute config")
)

// strangerError is errNotOurs for a machine with a name of this compute config.
type strangerError struct {
	name         string
	installation string // empty if the machine has none
}

func (e *strangerError) Error() string { return errNotOurs.Error() }
func (e *strangerError) Unwrap() error { return errNotOurs }

// apiError is an answer of Krystal that says that a request failed.
type apiError struct {
	status  int
	code    string // empty if the answer had none
	message string
	// detail is not part of the message, because it can quote the request.
	detail json.RawMessage
}

func (e *apiError) Error() string {
	if e.code == "" {
		return fmt.Sprintf("%s with status %d", errAnswer, e.status)
	}
	return fmt.Sprintf("%d %s%s", e.status, e.code, e.message)
}

func newAPIError(resp *katapult.Response) *apiError {
	e := &apiError{status: resp.StatusCode}
	if resp.Error == nil {
		return e
	}
	e.code, e.detail = resp.Error.Code, resp.Error.Detail

	if e.code == "scope_not_granted" {
		var detail struct {
			Scopes []string `json:"scopes"`
		}
		if json.Unmarshal(e.detail, &detail) == nil && len(detail.Scopes) > 0 {
			e.message = ": " + strings.Join(detail.Scopes, ", ")
		}
		return e
	}
	hidden := false
	for _, reason := range e.reasons() {
		if isSafe(reason) {
			e.message += ": " + reason
		} else {
			hidden = true
		}
	}
	if hidden {
		e.message += ": a reason is not shown, because it could quote the request"
	}
	return e
}

// reasons returns why Krystal rejected the request for a machine. It returns none
// if one of them cannot be read.
func (e *apiError) reasons() []string {
	switch e.code {
	case "invalid_spec_xml":
		var detail struct {
			Errors string `json:"errors"`
		}
		if json.Unmarshal(e.detail, &detail) == nil && detail.Errors != "" {
			return []string{detail.Errors}
		}
	case "validation_error":
		var detail struct {
			Errors []string `json:"errors"`
		}
		if json.Unmarshal(e.detail, &detail) == nil && !slices.Contains(detail.Errors, "") {
			return detail.Errors
		}
	}
	return nil
}

// isSafe reports whether a reason is one that is known not to quote the user data. Some
// quote a permalink or an ID.
func isSafe(reason string) bool {
	return slices.ContainsFunc([]string{
		"Could not find suitable ", // such as a package
		"Could not find network ",
		"Could not find virtual machine group ",
		"Network is not available in data center",
		"Name has already been taken",
		"Resource must exist",
		"cloud-init user data can be no longer than ",
		"Hostname (",
	}, func(prefix string) bool { return strings.HasPrefix(reason, prefix) })
}

// isAnswer reports whether Krystal answered with that status and code.
func isAnswer(err error, status int, code string) bool {
	e, ok := errors.AsType[*apiError](err)
	return ok && e.status == status && e.code == code
}

// isRefusal reports whether Krystal answered that the request failed. A request beyond
// the limit is none, because it can succeed later.
func isRefusal(err error) bool {
	_, ok := errors.AsType[*apiError](err)
	return ok && !isTooMany(err)
}

// isTooMany reports whether the request exceeded the limit of requests.
func isTooMany(err error) bool {
	e, ok := errors.AsType[*apiError](err)
	return ok && e.status == http.StatusTooManyRequests
}

// isMissingScope reports whether the token does not allow the request.
func isMissingScope(err error) bool {
	return isAnswer(err, http.StatusForbidden, "scope_not_granted")
}

// isGone reports whether a machine does not exist, and isTrashed whether it is in
// the trash.
func isGone(err error) bool {
	return isAnswer(err, http.StatusNotFound, "virtual_machine_not_found")
}

func isTrashed(err error) bool {
	return isAnswer(err, http.StatusNotAcceptable, "object_in_trash")
}

func get(path string, query url.Values) *katapult.Request {
	return katapult.NewRequest(http.MethodGet,
		&url.URL{Path: "/core/v1/" + path, RawQuery: query.Encode()}, nil)
}

func change(method, path string, body any) *katapult.Request {
	return katapult.NewRequest(method, &url.URL{Path: "/core/v1/" + path}, body)
}

// call sends a request and decodes the answer. The operation is for the error.
func (d *Driver) call(
	ctx context.Context, operation string, req *katapult.Request, answer any,
) error {
	_, err := d.callAt(ctx, operation, req, answer)
	return err
}

// callAt is like call and also returns the time that send returns.
//
// A request is only repeated if it exceeded the limit of requests, because it
// certainly had no effect then.
func (d *Driver) callAt(
	ctx context.Context, operation string, req *katapult.Request, answer any,
) (time.Time, error) {
	for delay := firstDelay; ; delay = min(2*delay, maxDelay) {
		at, err := d.send(ctx, operation, req, answer)
		if !isTooMany(err) {
			return at, err
		}
		if ended := wait(ctx, delay); ended != nil {
			return time.Time{}, fmt.Errorf("%w: %w", err, ended)
		}
	}
}

// send sends a request once. It returns the time of the answer by the clock of Krystal,
// or the zero Time if the answer does not show it.
//
// It sends no change of a group once another driver has taken over. It notes every change
// of a security group, before and after the request, because nobody knows when in between
// it was made. It counts even if the answer is lost.
func (d *Driver) send(
	ctx context.Context, operation string, req *katapult.Request, answer any,
) (time.Time, error) {
	if req.Method != http.MethodGet {
		security := strings.Contains(req.URL.Path, pathSecurityGroups)
		if security || strings.Contains(req.URL.Path, pathMachineGroups) {
			if err := d.beginChange(security); err != nil {
				return time.Time{}, err
			}
		}
		if security {
			defer d.noteChange()
		}
	}
	resp, err := d.client.Do(ctx, req, answer)
	switch {
	case resp == nil:
		// The request may have reached Krystal or not.
	case resp.StatusCode/100 != 2:
		err = newAPIError(resp)
	case err != nil:
		err = errAnswer // The cause could quote the answer.
	}
	switch {
	case err == nil:
		at, _ := http.ParseTime(resp.Header.Get("Date"))
		return at, nil
	case ctx.Err() != nil:
		// The error does not always show that this is the reason.
		return time.Time{}, fmt.Errorf("krystal: %s: %w: %w", operation, ctx.Err(), err)
	}
	return time.Time{}, fmt.Errorf("krystal: %s: %w", operation, err)
}

// wait returns an error if the context ends first.
func wait(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
	return ctx.Err()
}

// list is pages for a list of the organization.
func list[T any](
	ctx context.Context, d *Driver, operation, path, key string, query url.Values,
) ([]T, error) {
	if query == nil {
		query = url.Values{}
	}
	query.Set("organization[id]", d.cfg.Organization)
	return pages[T](ctx, d, operation, pathOrganization+path, key, query)
}

// pages returns all pages of a list, which is under the key in the answers. It fails
// if there are not as many entries as the first page said, or if that did not say how
// many there are. An entry that disappears meanwhile can move another one to a page
// that was read before. That stays unnoticed only if one is added too.
func pages[T any](
	ctx context.Context, d *Driver, operation, path, key string, query url.Values,
) ([]T, error) {
	query.Set("per_page", "100")
	var all []T
	var total int
	for page := 1; ; page++ {
		query.Set("page", strconv.Itoa(page))
		var answer map[string]json.RawMessage
		err := d.call(ctx, operation, get(path, query), &answer)
		if err != nil {
			return nil, err
		}
		var items []T
		var pagination katapult.Pagination
		// Without the list, it would look as if there was nothing.
		if json.Unmarshal(answer[key], &items) != nil || items == nil ||
			json.Unmarshal(answer["pagination"], &pagination) != nil {
			return nil, fmt.Errorf("krystal: %s: %w", operation, errAnswer)
		}
		if page == 1 {
			total = pagination.Total
		}
		all = append(all, items...)
		if page < pagination.TotalPages {
			continue
		}
		if len(all) != total {
			return nil, fmt.Errorf("krystal: %s: got %d entries instead of %d",
				operation, len(all), total)
		}
		return all, nil
	}
}

// machineIDs returns the machines that may belong to the compute config, without
// those in the trash.
func (d *Driver) machineIDs(ctx context.Context) ([]string, error) {
	const operation = "list machines"
	found, err := list[object](ctx, d, operation, "virtual_machines", "virtual_machines",
		url.Values{
			"annotations[][key]":   {annotationConfig},
			"annotations[][value]": {compute.ConfigTag(d.cfg.Name)},
		})
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(found))
	for _, machine := range found {
		if machine.ID == "" {
			return nil, fmt.Errorf("krystal: %s: %w", operation, errAnswer)
		}
		ids = append(ids, machine.ID)
	}
	return ids, nil
}

// machine is a machine and how old it was when Krystal answered.
type machine struct {
	vm.Machine
	age time.Duration
}

// young reports whether the machine may still be building.
func (m machine) young() bool { return m.age < buildTime }

// machine returns a machine, or errNotOurs if it does not belong to the compute
// config.
func (d *Driver) machine(ctx context.Context, id string) (machine, error) {
	const operation = "get machine"
	var answer struct {
		VirtualMachine virtualMachine `json:"virtual_machine"`
		Annotations    []annotation   `json:"annotations"`
	}
	began := time.Now()
	at, err := d.callAt(ctx, operation,
		get(pathMachine, url.Values{"virtual_machine[id]": {id}}), &answer)
	if err != nil {
		return machine{}, err
	}
	v := answer.VirtualMachine
	// Without a creation time, the pool would delete the machine for its age.
	if v.ID != id || v.State == "" || v.CreatedAt <= 0 ||
		!v.Group.present || v.Group.value != nil && v.Group.value.ID == "" ||
		answer.Annotations == nil {
		return machine{}, fmt.Errorf("krystal: %s: %w", operation, errAnswer)
	}
	var name, installation string
	for _, a := range answer.Annotations {
		switch a.Key {
		case annotationName:
			name = a.Value
		case annotationInstallation:
			installation = a.Value
		}
	}
	if !d.owns(v, name, installation) {
		d.disown(id)
		err := errNotOurs
		if compute.IsName(d.cfg.Name, name) {
			err = &strangerError{name, installation}
		}
		return machine{}, fmt.Errorf("krystal: %w", err)
	}
	d.noteSeen(id, name)
	if at.IsZero() {
		at = began
	}
	return d.convert(v, name, began, at), nil
}

func (d *Driver) build(ctx context.Context, id string) (build, error) {
	const operation = "get build"
	var answer struct {
		Build build `json:"virtual_machine_build"`
	}
	err := d.call(ctx, operation, get(pathBuild, url.Values{"virtual_machine_build[id]": {id}}), &answer)
	if err != nil {
		return build{}, err
	}
	b := answer.Build
	if b.ID != id || b.State == "" || b.VirtualMachine != nil && b.VirtualMachine.ID == "" {
		return build{}, fmt.Errorf("krystal: %s: %w", operation, errAnswer)
	}
	return b, nil
}
