package krystal

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/krystal/go-katapult/buildspec"

	"github.com/jimeh/onejob/internal/compute"
	"github.com/jimeh/onejob/internal/compute/vm"
)

const (
	createTimeout = 90 * time.Second
	// appearTime is how long a machine may need until it is in the list. It took up
	// to 51 seconds. A machine that is requested later would only be deleted.
	appearTime = 60 * time.Second
)

// CreateTimeout implements vm.Driver.
func (d *Driver) CreateTimeout() time.Duration { return createTimeout }

// Create implements vm.Driver. It returns once the machine is in the list, which
// is before it boots.
func (d *Driver) Create(ctx context.Context, req vm.CreateRequest) (vm.Machine, error) {
	spec, err := d.spec(req)
	if err == nil {
		err = d.checkSecurityGroup(ctx)
	}
	if err != nil {
		return vm.Machine{}, notCreated(err)
	}
	id, err := d.requestBuild(ctx, req.Name, spec)
	if err != nil {
		return vm.Machine{}, err
	}
	d.noteBuild(req.Name, id)
	return d.awaitMachine(ctx, id, req.Name)
}

func notCreated(err error) error {
	return fmt.Errorf("%w: %w", err, compute.ErrNotCreated)
}

// spec returns the XML document that describes the machine.
func (d *Driver) spec(req vm.CreateRequest) (string, error) {
	variant, ok := d.cfg.Variants[req.Variant]
	switch {
	case !ok:
		return "", fmt.Errorf("krystal: unknown variant %q", req.Variant)
	case !compute.IsName(d.cfg.Name, req.Name):
		return "", fmt.Errorf("krystal: %q is not a name for a machine of this compute config", req.Name)
	case strings.TrimSpace(req.UserData) == "":
		// The document would not have any, and nobody could reach the machine.
		return "", errors.New("krystal: the user data is blank")
	}
	spec := buildspec.VirtualMachineSpec{
		DataCenter:   &buildspec.DataCenter{Permalink: d.cfg.DataCenter},
		Resources:    &buildspec.Resources{Package: &buildspec.Package{Permalink: variant.Package}},
		DiskTemplate: &buildspec.DiskTemplate{Permalink: variant.DiskTemplate},
		CloudInit:    &buildspec.CloudInit{UserData: req.UserData},
		Group:        &buildspec.Group{ID: d.cfg.Group},
		Name:         req.Name,
		// The host name is what identifies the machine. Krystal keeps it unique and
		// also shows it for a machine in the trash.
		Hostname: req.Name,
		NetworkInterfaces: []*buildspec.NetworkInterface{{
			Network: &buildspec.Network{Permalink: d.cfg.Network},
			IPAddressAllocations: []*buildspec.IPAddressAllocation{
				{Type: buildspec.NewIPAddressAllocation, Version: buildspec.IPv4},
				{Type: buildspec.NewIPAddressAllocation, Version: buildspec.IPv6},
			},
		}},
	}
	document, err := spec.XML()
	if err != nil {
		return "", errors.New("krystal: cannot encode the build spec")
	}
	return string(document), nil
}

// checkSecurityGroup returns an error if the virtual machine group has no security
// group, because its machines would be open to the internet until they have loaded
// a firewall of their own.
func (d *Driver) checkSecurityGroup(ctx context.Context) error {
	type securityGroup struct {
		Associations []string `json:"associations"`
	}
	groups, err := list[securityGroup](ctx, d,
		"list security groups", "security_groups", "security_groups", nil)
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(groups, func(g securityGroup) bool {
		return slices.Contains(g.Associations, d.cfg.Group)
	}) {
		return errors.New("krystal: the virtual machine group has no security group")
	}
	return nil
}

// requestBuild requests a machine and returns the ID of its build. A request whose
// answer was lost is not repeated, because that could create two machines.
func (d *Driver) requestBuild(ctx context.Context, name, spec string) (string, error) {
	inTime := ctx
	if deadline, ok := ctx.Deadline(); ok {
		var cancel context.CancelFunc
		inTime, cancel = context.WithDeadline(ctx, deadline.Add(-appearTime))
		defer cancel()
	}
	if err := inTime.Err(); err != nil {
		return "", notCreated(fmt.Errorf("krystal: no time left to create a machine: %w", err))
	}

	type annotation struct {
		Key   string `json:"key"`
		Value string `json:"value"`
	}
	key, value := d.annotation()
	body := struct {
		Organization object       `json:"organization"`
		XML          string       `json:"xml"`
		Annotations  []annotation `json:"annotations"`
	}{object{d.cfg.Organization}, spec, []annotation{{key, value}}}
	var answer struct {
		Build object `json:"virtual_machine_build"`
	}
	const operation = "create machine"
	_, err := d.callUntil(ctx, inTime, operation, change(http.MethodPost,
		pathOrganization+"virtual_machines/build_from_spec", body), &answer)
	switch {
	case err != nil && refused(err, name):
		return "", notCreated(err)
	case err != nil:
		return "", err
	case answer.Build.ID == "":
		return "", fmt.Errorf("krystal: %s: %w", operation, errAnswer)
	}
	return answer.Build.ID, nil
}

// refusals are the codes by status with which the API refuses to build a machine,
// according to its documentation. A validation error can also mean that there is a
// machine.
var refusals = map[int][]string{
	http.StatusBadRequest: {"missing_api_token", "invalid_spec_xml"},
	http.StatusForbidden: {
		"unauthorized_network_for_api_token", "invalid_api_token", "invalid_capabilities_token",
		"scope_not_granted", "organization_suspended", "organization_not_activated",
		"permission_denied",
	},
	http.StatusNotFound: {"organization_not_found"},
}

// refused reports whether the error proves that there is no machine with the name.
// The build is a task, so other answers do not prove that it was not started.
func refused(err error, name string) bool {
	answer, ok := errors.AsType[*apiError](err)
	switch {
	case !ok:
		return false
	case answer.status == http.StatusTooManyRequests:
		return true
	case isAnswer(err, http.StatusUnprocessableEntity, "validation_error"):
		// If the host name is in use, there may be a machine with it.
		reasons := answer.reasons()
		return len(reasons) > 0 && !slices.ContainsFunc(reasons, func(reason string) bool {
			return strings.Contains(strings.ToLower(reason), strings.ToLower(name))
		})
	}
	return slices.Contains(refusals[answer.status], answer.code)
}

// errBuildFailed means that a build will never have a machine.
var errBuildFailed = errors.New("the build of the machine ended without one")

// awaitMachine waits until the machine of a build is in the list. A request that
// fails does not end it, because the machine appears anyway.
func (d *Driver) awaitMachine(ctx context.Context, buildID, name string) (vm.Machine, error) {
	var id string // of the machine, once it is known
	last := errors.New("its build was not read yet")
	for {
		if err := wait(ctx, pollInterval); err != nil {
			return vm.Machine{}, fmt.Errorf(
				"krystal: the new machine has not appeared: %w: %w", err, last)
		}
		m, err := d.findMachine(ctx, buildID, &id)
		if err == nil && m.Name != name {
			err = fmt.Errorf("krystal: it has another name: %w", errNotOurs)
		}
		if err == nil {
			return m.Machine, nil
		}
		if errors.Is(err, errBuildFailed) {
			return vm.Machine{}, fmt.Errorf("krystal: %w", err)
		}
		// A request that was cut off only says that the time is over.
		if _, answered := errors.AsType[*apiError](err); answered || ctx.Err() == nil {
			last = err
		}
	}
}

// findMachine returns the machine of a build if it is in the list. It keeps the ID
// of the machine, so that the build is not read again.
func (d *Driver) findMachine(ctx context.Context, buildID string, id *string) (machine, error) {
	if *id == "" {
		b, err := d.build(ctx, buildID)
		switch {
		case err != nil:
			return machine{}, err
		case b.State == "failed", b.State == "complete" && b.VirtualMachine == nil:
			return machine{}, fmt.Errorf("%w, as %s", errBuildFailed, b.State)
		case b.VirtualMachine == nil:
			return machine{}, errors.New("its build has not made it yet")
		}
		*id = b.VirtualMachine.ID
	}
	ids, err := d.machineIDs(ctx)
	if err != nil {
		return machine{}, err
	}
	if !slices.Contains(ids, *id) {
		return machine{}, errors.New("it is not in the list yet")
	}
	return d.machine(ctx, *id)
}
