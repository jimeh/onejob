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
)

// taskInterval is the time between two looks at a task.
const taskInterval = 5 * time.Second

// Delete implements vm.Driver. It moves the machine to the trash and then purges
// it there. Each round begins with what Krystal says about the machine, so that
// another call can continue at every point. So can another process, once its List
// has found the machine.
func (d *Driver) Delete(ctx context.Context, id string) error {
	var reason string // why the machine still exists, if that takes time
	var deleted bool  // since the last wait
	for {
		m, err := d.machine(ctx, id)
		switch {
		case isGone(err):
			return nil
		case isTrashed(err) && d.note(id).name == "":
			// The answer does not show whose it is. Someone can have taken it over.
			return fmt.Errorf("krystal: %w", errNotOurs)
		case isTrashed(err):
			reason, err = d.purge(ctx, id, err)
		case err == nil:
			reason, err = d.building(ctx, m)
			switch {
			case err != nil || reason != "":
			case deleted:
				reason = "its deletion has no effect yet"
			default:
				err = d.trash(ctx, id)
				deleted = true
			}
		}
		if err == nil && reason != "" {
			err = wait(ctx, pollInterval)
			deleted = false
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
func (d *Driver) building(ctx context.Context, m machine) (string, error) {
	buildID := d.buildID(m)
	switch {
	case !m.young():
		return "", nil
	case m.State == compute.StatePending:
		return "it has not booted", nil
	case buildID == "":
		return "", nil
	}
	b, err := d.build(ctx, buildID)
	if err != nil {
		return "", err
	}
	ended := b.State == "complete" || b.State == "failed"
	if ended && b.VirtualMachine != nil && b.VirtualMachine.ID == m.ID {
		return "", nil
	}
	return "it is not certain that its build has ended", nil
}

// trash moves the machine to the trash. It is no error if another call was faster,
// because the next look at the machine shows what happened.
func (d *Driver) trash(ctx context.Context, id string) error {
	err := d.call(ctx, "delete machine", change(http.MethodDelete, pathMachine,
		map[string]object{"virtual_machine": {id}}), nil)
	if isGone(err) || isTrashed(err) {
		return nil
	}
	return err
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
