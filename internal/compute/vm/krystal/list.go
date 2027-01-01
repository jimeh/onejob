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
	began := time.Now()
	ids, err := d.machineIDs(ctx)
	if err != nil {
		return nil, err
	}
	machines := make(map[string]vm.Machine, len(ids))
	strangers := make(map[string][]string) // names by installation
	for _, id := range ids {
		m, err := d.machine(ctx, id)
		if s, ok := errors.AsType[*strangerError](err); ok {
			strangers[s.installation] = append(strangers[s.installation], s.name)
		}
		switch {
		case isGone(err), isTrashed(err), errors.Is(err, errNotOurs):
			continue
		case err != nil:
			return nil, err
		}
		machines[id] = m.Machine
	}

	d.warnAbout(strangers)

	// The trash comes last, so that a machine that moves there meanwhile is found.
	trashed, err := d.trashed(ctx)
	if err != nil {
		return nil, err
	}
	maps.Copy(machines, trashed)
	// Every machine in the result was recognized since the beginning.
	d.forget(began)
	d.noteStrangers(strangers)
	return slices.Collect(maps.Values(machines)), nil
}

// warnAbout logs the machines that have a name of this compute config but belong to
// another installation, once an hour for each. With a group in the config, the group says
// which machines are ours, so others are nothing special.
func (d *Driver) warnAbout(strangers map[string][]string) {
	if d.cfg.Group != "" {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	now := time.Now()
	maps.DeleteFunc(d.warned, func(_ string, at time.Time) bool { return now.Sub(at) >= time.Hour })
	for installation, names := range strangers {
		if _, ok := d.warned[installation]; ok {
			continue
		}
		d.warned[installation] = now
		d.cfg.Logger.Warn("onejob does not delete these machines: they belong to another installation "+
			"with a compute config of this name, or are from before the SSH key or the group in the config changed",
			"installation", installation, "count", len(names), "machines", names)
	}
}

// trashed returns the machines in the trash by ID, so that their deletion can be
// completed. The trash only has their IDs. If this process does not know a machine,
// only the list of disks still shows a name of it, which is its host name.
func (d *Driver) trashed(ctx context.Context) (map[string]vm.Machine, error) {
	const operation = "list trash"
	objects, err := list[trashObject](ctx, d, operation, "trash_objects", "trash_objects", nil)
	if err != nil {
		return nil, err
	}
	var ids []string
	unknown := make(map[string]bool)
	for _, o := range objects {
		if o.ObjectID == "" || o.ObjectType == "" {
			return nil, fmt.Errorf("krystal: %s: %w", operation, errAnswer)
		}
		if o.ObjectType != typeVirtualMachine {
			continue
		}
		ids = append(ids, o.ObjectID)
		if d.note(o.ObjectID).name == "" {
			unknown[o.ObjectID] = true
		}
	}
	var hostNames map[string]string
	if len(unknown) > 0 {
		if hostNames, err = d.hostNames(ctx, unknown); err != nil {
			return nil, err
		}
	}

	machines := make(map[string]vm.Machine)
	for _, id := range ids {
		// Another call can have recognized the machine meanwhile.
		name := d.note(id).name
		if name == "" {
			name = hostNames[id]
		}
		if !compute.IsName(d.cfg.Name, name) {
			continue
		}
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
	return machines, nil
}

// hostNames returns the host names of those machines by ID, from the list of disks.
// A machine without a disk is left out.
func (d *Driver) hostNames(ctx context.Context, ids map[string]bool) (map[string]string, error) {
	type disk struct {
		Attachment nullable[struct {
			VirtualMachine *struct {
				ID   string `json:"id"`
				FQDN string `json:"fqdn"`
			} `json:"virtual_machine"`
		}] `json:"virtual_machine_disk"`
	}
	const operation = "list disks"
	disks, err := list[disk](ctx, d, operation, "disks", "disk", nil)
	if err != nil {
		return nil, err
	}
	names := make(map[string]string)
	for _, disk := range disks {
		attachment := disk.Attachment.value
		if disk.Attachment.present && attachment == nil {
			continue
		}
		// A machine that cannot be recognized would stay in the trash unnoticed.
		if attachment == nil || attachment.VirtualMachine == nil || attachment.VirtualMachine.ID == "" ||
			ids[attachment.VirtualMachine.ID] && attachment.VirtualMachine.FQDN == "" {
			return nil, fmt.Errorf("krystal: %s: %w", operation, errAnswer)
		}
		if v := attachment.VirtualMachine; ids[v.ID] {
			names[v.ID], _, _ = strings.Cut(v.FQDN, ".")
		}
	}
	return names, nil
}
