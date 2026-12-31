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
// completed. Only the list of disks still has their names.
func (d *Driver) trashed(ctx context.Context) (map[string]vm.Machine, error) {
	const operation = "list trash"
	objects, err := list[trashObject](ctx, d, operation, "trash_objects", "trash_objects", nil)
	if err != nil {
		return nil, err
	}
	inTrash := make(map[string]bool)
	for _, o := range objects {
		if o.ObjectID == "" || o.ObjectType == "" {
			return nil, fmt.Errorf("krystal: %s: %w", operation, errAnswer)
		}
		if o.ObjectType == typeVirtualMachine {
			inTrash[o.ObjectID] = true
		}
	}
	if len(inTrash) == 0 {
		return nil, nil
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
	machines := make(map[string]vm.Machine)
	for _, disk := range disks {
		attachment := disk.Attachment.value
		if disk.Attachment.present && attachment == nil {
			continue
		}
		// A machine that cannot be recognized would stay in the trash unnoticed.
		if attachment == nil || attachment.VirtualMachine == nil || attachment.VirtualMachine.ID == "" ||
			inTrash[attachment.VirtualMachine.ID] && attachment.VirtualMachine.FQDN == "" {
			return nil, fmt.Errorf("krystal: %s: %w", listDisks, errAnswer)
		}
		v := attachment.VirtualMachine
		hostname, _, _ := strings.Cut(v.FQDN, ".")
		if !inTrash[v.ID] || !compute.IsName(d.cfg.Name, hostname) {
			continue
		}
		machines[v.ID] = vm.Machine{
			ID:    v.ID,
			Name:  hostname,
			State: compute.StateStopped,
			// The real time is not available, and does not matter for a machine that
			// is stopped.
			CreatedAt: time.Now(),
		}
	}
	return machines, nil
}
