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
	// underway is set once this call knows that the deletion only needs more time.
	// Unlike the reason, it stays set.
	var underway bool
	for {
		m, err := d.machine(ctx, id)
		switch {
		case isGone(err):
			return nil
		case isTrashed(err) && d.note(id).name == "":
			// The answer does not show whose it is. Someone can have taken it over.
			return fmt.Errorf("krystal: %w", errNotOurs)
		case isTrashed(err):
			var purge task
			purge, reason, err = d.purge(ctx, id, err)
			if purge.ID != "" {
				underway = true
				reason, err = d.awaitPurge(ctx, purge)
			}
		case err == nil:
			reason, err = d.building(ctx, m)
			switch {
			case err != nil || reason != "":
			case deleted:
				reason = "its deletion has no effect yet"
			default:
				err = d.trash(ctx, id)
				deleted = true
				underway = underway || err == nil
			}
		}
		if err == nil && reason != "" {
			underway = true
			err = wait(ctx, pollInterval)
			deleted = false
		}
		switch {
		case err == nil:
		case !underway || !errors.Is(err, ctx.Err()) || isRefusal(err):
			return err
		case reason != "":
			return fmt.Errorf("krystal: cannot delete the machine yet: %s: %w: %w",
				reason, compute.ErrDeleting, err)
		default:
			return fmt.Errorf("%w: %w", compute.ErrDeleting, err)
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

// purge requests to delete the machine for good, given the answer that it is in the
// trash. It returns the task that does it, or a reason why there is none yet.
func (d *Driver) purge(ctx context.Context, id string, inTrash error) (task, string, error) {
	answer, _ := errors.AsType[*apiError](inTrash)
	var detail struct {
		TrashObject *trashObject `json:"trash_object"`
	}
	if json.Unmarshal(answer.detail, &detail) != nil {
		return task{}, "", fmt.Errorf("krystal: get machine: %w", errAnswer)
	}
	o := detail.TrashObject
	if o == nil {
		return task{}, "its trash object is not known", nil
	}
	if o.ID == "" || o.ObjectID != id || o.ObjectType != typeVirtualMachine {
		return task{}, "", errors.New("krystal: the trash object is not the one of the machine")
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
		return task{}, "the purge was not accepted", nil
	case err != nil:
		return task{}, "", err
	case purged.Task.ID == "":
		return task{}, "", fmt.Errorf("krystal: %s: %w", operation, errAnswer)
	}
	return purged.Task, "", nil
}

// awaitPurge waits until the task has ended. It returns a reason if the task failed,
// which it does while the machine still stops.
func (d *Driver) awaitPurge(ctx context.Context, t task) (string, error) {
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
	if t.Status == "failed" {
		return "the purge has failed", nil
	}
	return "", nil
}
