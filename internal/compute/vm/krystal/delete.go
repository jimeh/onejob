package krystal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"github.com/jimeh/onejob/internal/compute"
	"github.com/jimeh/onejob/internal/compute/vm"
)

// taskInterval is the time between two looks at a task.
const taskInterval = 5 * time.Second

// Delete implements vm.Driver. It moves the machine to the trash and then purges
// it there. Each round begins with what Krystal says about the machine, so that
// another call, or another process, can continue at every point.
func (d *Driver) Delete(ctx context.Context, id string) error {
	var reason string // why the machine still exists
	for {
		var next string // the reason to wait before the next round, if there is one
		m, err := d.machine(ctx, id)
		switch {
		case isGone(err):
			return nil
		case isTrashed(err):
			next, err = d.purge(ctx, id, err)
		case err == nil:
			next, err = d.building(ctx, m)
			if err == nil && next == "" {
				err = d.trash(ctx, id)
			}
		}
		if err == nil && next == "" {
			continue
		}
		if err == nil {
			reason = next
			err = wait(ctx, pollInterval)
		}
		switch {
		case err == nil:
		case ctx.Err() != nil && reason != "":
			return fmt.Errorf("krystal: cannot delete the machine yet: %s: %w", reason, err)
		default:
			return err
		}
	}
}

// building returns a reason if the machine may still be building. Its disk and an
// IP address would remain, and nothing shows whose they were.
func (d *Driver) building(ctx context.Context, m vm.Machine) (string, error) {
	n := d.note(m.Name)
	switch {
	case !n.young(m, time.Now()):
		return "", nil
	case m.State == compute.StatePending:
		return "it has not booted", nil
	case n.build == "":
		return "", nil
	}
	b, err := d.build(ctx, n.build)
	if err != nil {
		return "", err
	}
	switch b.State {
	case "draft", "pending", "building":
		return "its build has not ended", nil
	}
	return "", nil
}

func (d *Driver) trash(ctx context.Context, id string) error {
	return d.call(ctx, "delete machine", change(http.MethodDelete, pathMachine,
		map[string]object{"virtual_machine": {id}}), nil)
}

// purge deletes the machine for good, given the answer that it is in the trash. It
// returns a reason if that did not work yet. The task fails while the machine
// still stops.
func (d *Driver) purge(ctx context.Context, id string, inTrash error) (string, error) {
	answer, _ := errors.AsType[*apiError](inTrash)
	var detail struct {
		TrashObject *trashObject `json:"trash_object"`
	}
	if json.Unmarshal(answer.detail, &detail) != nil {
		return "", fmt.Errorf("krystal: get machine: %w", errAnswer)
	}
	o := detail.TrashObject
	if o == nil {
		return "its trash object is not known", nil
	}
	if o.ID == "" || o.ObjectID != id || o.ObjectType != typeVirtualMachine {
		return "", errors.New("krystal: the trash object is not the one of the machine")
	}

	const operation = "purge machine"
	var purged struct {
		Task task `json:"task"`
	}
	err := d.call(ctx, operation, change(http.MethodDelete, pathTrashObject,
		map[string]object{"trash_object": {o.ID}}), &purged)
	switch {
	case isAnswer(err, http.StatusNotAcceptable, "task_queueing_error"),
		isAnswer(err, http.StatusNotFound, "trash_object_not_found"):
		return "the purge was not accepted", nil
	case err != nil:
		return "", err
	case purged.Task.ID == "":
		return "", fmt.Errorf("krystal: %s: %w", operation, errAnswer)
	}
	status, err := d.awaitTask(ctx, purged.Task)
	if err != nil || status == "completed" {
		return "", err
	}
	return "the purge has " + status, nil
}

// awaitTask waits until the task has ended and returns its status.
func (d *Driver) awaitTask(ctx context.Context, t task) (string, error) {
	const operation = "get task"
	id := t.ID
	for t.Status != "completed" && t.Status != "failed" {
		if err := wait(ctx, taskInterval); err != nil {
			return "", fmt.Errorf("krystal: waiting for the purge of the machine: %w", err)
		}
		var answer struct {
			Task task `json:"task"`
		}
		err := d.call(ctx, operation, get(pathTask, url.Values{"task[id]": {id}}), &answer)
		if err != nil {
			return "", err
		}
		if t = answer.Task; t.Status == "" {
			return "", fmt.Errorf("krystal: %s: %w", operation, errAnswer)
		}
	}
	return t.Status, nil
}
