package krystal

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/jimeh/onejob/internal/compute"
	"github.com/jimeh/onejob/internal/compute/vm"
)

const typeVirtualMachine = "VirtualMachine"

// List implements vm.Driver.
func (d *Driver) List(ctx context.Context) ([]vm.Machine, error) {
	ids, err := d.machineIDs(ctx)
	if err != nil {
		return nil, err
	}
	machines := make(map[string]vm.Machine, len(ids))
	for _, id := range ids {
		m, err := d.machine(ctx, id)
		switch {
		case isGone(err), isTrashed(err), errors.Is(err, errNotOurs):
			continue
		case err != nil:
			return nil, err
		}
		machines[id] = m.Machine
	}

	// The trash comes last, so that a machine that moves there meanwhile is found.
	trashed, err := d.trashed(ctx)
	if err != nil {
		return nil, err
	}
	maps.Copy(machines, trashed)
	return slices.Collect(maps.Values(machines)), nil
}

// trashed returns the machines in the trash by ID, so that their deletion can be
// completed. The trash only has their IDs. If this process has not seen a machine
// before, only the list of disks still shows a name of it, which is its host name.
func (d *Driver) trashed(ctx context.Context) (map[string]vm.Machine, error) {
	const operation = "list trash"
	objects, err := list[trashObject](ctx, d, operation, "trash_objects", "trash_objects", nil)
	if err != nil {
		return nil, err
	}
	machines := make(map[string]vm.Machine)
	found := func(id, name string) {
		d.noteSeen(id, name)
		machines[id] = vm.Machine{
			ID:    id,
			Name:  name,
			State: compute.StateStopped,
			// The real time is not available, and does not matter for a machine that
			// is stopped.
			CreatedAt: time.Now(),
		}
	}
	unknown := make(map[string]bool)
	for _, o := range objects {
		if o.ObjectID == "" || o.ObjectType == "" {
			return nil, fmt.Errorf("krystal: %s: %w", operation, errAnswer)
		}
		if o.ObjectType != typeVirtualMachine {
			continue
		}
		if name := d.note(o.ObjectID).name; name != "" {
			found(o.ObjectID, name)
		} else {
			unknown[o.ObjectID] = true
		}
	}
	if len(unknown) == 0 {
		return machines, nil
	}

	type disk struct {
		Attachment nullable[struct {
			VirtualMachine *struct {
				ID   string `json:"id"`
				FQDN string `json:"fqdn"`
			} `json:"virtual_machine"`
		}] `json:"virtual_machine_disk"`
	}
	const listDisks = "list disks"
	disks, err := list[disk](ctx, d, listDisks, "disks", "disk", nil)
	if err != nil {
		return nil, err
	}
	for _, disk := range disks {
		attachment := disk.Attachment.value
		if disk.Attachment.present && attachment == nil {
			continue
		}
		// A machine that cannot be recognized would stay in the trash unnoticed.
		if attachment == nil || attachment.VirtualMachine == nil || attachment.VirtualMachine.ID == "" ||
			unknown[attachment.VirtualMachine.ID] && attachment.VirtualMachine.FQDN == "" {
			return nil, fmt.Errorf("krystal: %s: %w", listDisks, errAnswer)
		}
		v := attachment.VirtualMachine
		hostname, _, _ := strings.Cut(v.FQDN, ".")
		if unknown[v.ID] && compute.IsName(d.cfg.Name, hostname) {
			found(v.ID, hostname)
		}
	}
	return machines, nil
}
