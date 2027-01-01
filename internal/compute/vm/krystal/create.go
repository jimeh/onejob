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
	createTimeout = prepareTimeout + settleTime + appearTime
	// appearTime is how long a machine may need until it is in the list. It took up
	// to 69 seconds. A machine that is requested later would only be deleted.
	appearTime = 90 * time.Second
)

// CreateTimeout implements vm.Driver.
func (d *Driver) CreateTimeout() time.Duration { return createTimeout }

// Create implements vm.Driver. It returns once the machine is in the list, which
// is before it boots.
func (d *Driver) Create(ctx context.Context, req vm.CreateRequest) (vm.Machine, error) {
	spec, err := d.spec(req)
	if err != nil {
		return vm.Machine{}, notCreated(err)
	}
	// What comes before the machine must leave it enough time to appear.
	inTime := ctx
	if deadline, ok := ctx.Deadline(); ok {
		var cancel context.CancelFunc
		inTime, cancel = context.WithDeadline(ctx, deadline.Add(-appearTime))
		defer cancel()
	}
	id, err := d.requestBuild(ctx, inTime, req.Name, spec)
	if err != nil {
		return vm.Machine{}, err
	}
	d.noteAccepted(req.Variant)
	d.noteBuild(req.Name, id)
	return d.awaitMachine(ctx, id, req.Name)
}

func notCreated(err error) error {
	return fmt.Errorf("%w: %w", err, compute.ErrNotCreated)
}

// spec describes the machine, without its group.
func (d *Driver) spec(req vm.CreateRequest) (*buildspec.VirtualMachineSpec, error) {
	variant, ok := d.cfg.Variants[req.Variant]
	switch {
	case !ok:
		return nil, fmt.Errorf("krystal: unknown variant %q", req.Variant)
	case !compute.IsName(d.cfg.Name, req.Name):
		return nil, fmt.Errorf("krystal: %q is not a name for a machine of this compute config", req.Name)
	case strings.TrimSpace(req.UserData) == "":
		// The document would not have any, and nobody could reach the machine.
		return nil, errors.New("krystal: the user data is blank")
	}
	return &buildspec.VirtualMachineSpec{
		DataCenter:   &buildspec.DataCenter{Permalink: d.cfg.DataCenter},
		Resources:    &buildspec.Resources{Package: &buildspec.Package{Permalink: variant.Package}},
		DiskTemplate: &buildspec.DiskTemplate{Permalink: variant.DiskTemplate},
		CloudInit:    &buildspec.CloudInit{UserData: req.UserData},
		Name:         req.Name,
		// Krystal keeps the host name unique and also shows it for a machine in the
		// trash, unlike the annotations.
		Hostname: req.Name,
		NetworkInterfaces: []*buildspec.NetworkInterface{{
			Network: &buildspec.Network{Permalink: d.cfg.Network},
			IPAddressAllocations: []*buildspec.IPAddressAllocation{
				{Type: buildspec.NewIPAddressAllocation, Version: buildspec.IPv4},
				{Type: buildspec.NewIPAddressAllocation, Version: buildspec.IPv6},
			},
		}},
	}, nil
}

// requestBuild requests a machine and returns the ID of its build. It sends no request
// after inTime has ended. One that exceeded the limit of requests is repeated, but only
// after another look at the groups, because they can change during the delay.
func (d *Driver) requestBuild(
	ctx, inTime context.Context, name string, spec *buildspec.VirtualMachineSpec,
) (string, error) {
	for delay := firstDelay; ; delay = min(2*delay, maxDelay) {
		group, err := d.readyGroup(inTime)
		if err != nil {
			return "", notCreated(err)
		}
		if err := inTime.Err(); err != nil {
			return "", notCreated(fmt.Errorf("krystal: no time left to create a machine: %w", err))
		}
		spec.Group = &buildspec.Group{ID: group}
		id, err := d.sendBuild(ctx, name, spec)
		if !isTooMany(err) {
			return id, err
		}
		if ended := wait(inTime, delay); ended != nil {
			return "", fmt.Errorf("%w: %w", err, ended)
		}
	}
}

// sendBuild sends the request for a machine once. If the answer is lost, it must not be
// repeated, because that could create two machines.
func (d *Driver) sendBuild(
	ctx context.Context, name string, spec *buildspec.VirtualMachineSpec,
) (string, error) {
	document, err := spec.XML()
	if err != nil {
		return "", notCreated(errors.New("krystal: cannot encode the build spec"))
	}
	body := struct {
		Organization object       `json:"organization"`
		XML          string       `json:"xml"`
		Annotations  []annotation `json:"annotations"`
	}{object{d.cfg.Organization}, string(document), []annotation{
		{annotationConfig, compute.ConfigTag(d.cfg.Name)},
		{annotationName, name},
		{annotationInstallation, d.cfg.Installation},
	}}
	var answer struct {
		Build object `json:"virtual_machine_build"`
	}
	end, err := d.beginRequest()
	if err != nil {
		return "", notCreated(err)
	}
	defer end()
	const operation = "create machine"
	_, err = d.send(ctx, operation, change(http.MethodPost,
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
		d.noteBuild(*id, buildID)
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
