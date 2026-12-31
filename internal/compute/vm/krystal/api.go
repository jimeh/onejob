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

// These types leave out the user data and the initial root password, so that they
// cannot end up in a log.
type (
	object struct {
		ID string `json:"id"`
	}
	virtualMachine struct {
		ID          string           `json:"id"`
		Hostname    string           `json:"hostname"`
		State       string           `json:"state"`
		CreatedAt   int64            `json:"created_at"`
		Group       nullable[object] `json:"group"`
		IPAddresses []struct {
			Address string `json:"address"`
		} `json:"ip_addresses"`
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

// isSafe reports whether a reason is one that is known not to quote the user data.
func isSafe(reason string) bool {
	return slices.ContainsFunc([]string{
		"Could not find suitable ", // such as a package
		"cloud-init user data can be no longer than ",
		"Hostname (",
	}, func(prefix string) bool { return strings.HasPrefix(reason, prefix) })
}

// isAnswer reports whether Krystal answered with that status and code.
func isAnswer(err error, status int, code string) bool {
	e, ok := errors.AsType[*apiError](err)
	return ok && e.status == status && e.code == code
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
	_, err := d.callUntil(ctx, ctx, operation, req, answer)
	return err
}

// callUntil is like call, but does not repeat the request after repeat has ended.
// It returns the time of the answer by the clock of Krystal, or the zero Time if
// the answer does not show it.
//
// A request is only repeated if it exceeded the limit of requests, because it
// certainly had no effect then.
func (d *Driver) callUntil(
	ctx, repeat context.Context, operation string, req *katapult.Request, answer any,
) (time.Time, error) {
	for delay := firstDelay; ; delay = min(2*delay, maxDelay) {
		resp, err := d.client.Do(ctx, req, answer)
		switch {
		case resp == nil:
			// The request may have reached Krystal or not.
		case resp.StatusCode/100 != 2:
			err = newAPIError(resp)
		case err != nil:
			err = errAnswer // The cause could quote the answer.
		}
		if resp != nil && resp.StatusCode == http.StatusTooManyRequests &&
			wait(repeat, delay) == nil {
			continue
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
}

// wait returns an error if the context ends first.
func wait(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
	return ctx.Err()
}

// list returns all pages of a list of the organization, which is under the key in
// the answers. It fails if the length of the list changes meanwhile, because an
// entry could then move to a page that was read before. It does not notice if one
// is added and another one removed.
func list[T any](
	ctx context.Context, d *Driver, operation, path, key string, query url.Values,
) ([]T, error) {
	if query == nil {
		query = url.Values{}
	}
	query.Set("organization[id]", d.cfg.Organization)
	query.Set("per_page", "100")
	var all []T
	var total int
	for page := 1; ; page++ {
		query.Set("page", strconv.Itoa(page))
		var answer map[string]json.RawMessage
		err := d.call(ctx, operation, get(pathOrganization+path, query), &answer)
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
		if pagination.Total != total {
			return nil, fmt.Errorf("krystal: %s: the list changed while it was read", operation)
		}
		all = append(all, items...)
		// The number of pages can be missing.
		if pagination.TotalPages > 0 && page >= pagination.TotalPages ||
			pagination.TotalPages == 0 && len(items) == 0 {
			return all, nil
		}
	}
}

// annotation marks the machines of the compute config, so that the API can filter
// the list. It does not prove that a machine belongs to it.
func (d *Driver) annotation() (key, value string) {
	return "onejob", compute.ConfigTag(d.cfg.Name)
}

// machineIDs returns the machines that may belong to the compute config, without
// those in the trash.
func (d *Driver) machineIDs(ctx context.Context) ([]string, error) {
	const operation = "list machines"
	key, value := d.annotation()
	found, err := list[object](ctx, d, operation, "virtual_machines", "virtual_machines",
		url.Values{"annotations[][key]": {key}, "annotations[][value]": {value}})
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
	}
	began := time.Now()
	at, err := d.callUntil(ctx, ctx, operation,
		get(pathMachine, url.Values{"virtual_machine[id]": {id}}), &answer)
	if err != nil {
		return machine{}, err
	}
	v := answer.VirtualMachine
	// Without a creation time, the pool would delete the machine for its age.
	if v.ID != id || v.Hostname == "" || v.State == "" || v.CreatedAt <= 0 ||
		!v.Group.present || v.Group.value != nil && v.Group.value.ID == "" {
		return machine{}, fmt.Errorf("krystal: %s: %w", operation, errAnswer)
	}
	if !d.owns(v) {
		return machine{}, fmt.Errorf("krystal: %w", errNotOurs)
	}
	if at.IsZero() {
		at = began
	}
	return d.convert(v, began, at), nil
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
