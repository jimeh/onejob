package krystal

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/krystal/go-katapult/buildspec"

	"github.com/jimeh/onejob/internal/compute"
	"github.com/jimeh/onejob/internal/compute/vm"
)

const userData = "#cloud-config\nwrite_files:\n\t- content: '<a> & \"b\" ü'\n"

func createRequest() vm.CreateRequest {
	return vm.CreateRequest{Name: newName(), Variant: "small", UserData: userData}
}

func TestCreate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, d := newCloud(t)
		// The machine is in the list later than in the build.
		c.intercept["list"] = first(2, 200, `{"virtual_machines":[],"pagination":{"total_pages":1}}`)
		start := time.Now()
		req := createRequest()
		m, err := d.Create(limit(t, d.CreateTimeout()), req)
		if err != nil {
			t.Fatal(err)
		}
		if m.ID != "vm_1" || m.Name != req.Name || m.State != compute.StatePending ||
			!m.CreatedAt.Equal(start.Add(existsAfter)) {
			t.Errorf("Create = %+v", m)
		}
		if got := time.Since(start); got != 40*time.Second {
			t.Errorf("Create took %v, want 40s", got)
		}

		spec := c.specs[0]
		if spec.CloudInit == nil || spec.CloudInit.UserData != userData {
			t.Errorf("the user data has changed: %+v", spec.CloudInit)
		}
		if spec.Name != req.Name || spec.Hostname != req.Name || spec.Group.ID != groupID ||
			spec.DataCenter.Permalink != "test-01" || spec.Resources.Package.Permalink != "pkg-small" ||
			spec.DiskTemplate.Permalink != "ubuntu" {
			t.Errorf("spec = %+v", spec)
		}
		if len(spec.NetworkInterfaces) != 1 ||
			spec.NetworkInterfaces[0].Network.Permalink != "test-01-public" {
			t.Fatalf("network interfaces = %+v", spec.NetworkInterfaces)
		}
		var versions []buildspec.IPVersion
		for _, a := range spec.NetworkInterfaces[0].IPAddressAllocations {
			if a.Type != buildspec.NewIPAddressAllocation {
				t.Errorf("allocation = %+v, want a new address", a)
			}
			versions = append(versions, a.Version)
		}
		if len(versions) != 2 || versions[0] != buildspec.IPv4 || versions[1] != buildspec.IPv6 {
			t.Errorf("IP versions = %v, want 4 and 6", versions)
		}
	})
}

func TestCreateRefusesBadRequest(t *testing.T) {
	for name, change := range map[string]func(*vm.CreateRequest){
		"unknown variant":        func(r *vm.CreateRequest) { r.Variant = "huge" },
		"name of another config": func(r *vm.CreateRequest) { r.Name = otherConfig() },
		"blank user data":        func(r *vm.CreateRequest) { r.UserData = " \n" },
	} {
		t.Run(name, func(t *testing.T) {
			c, d := newCloud(t)
			req := createRequest()
			change(&req)
			if _, err := d.Create(t.Context(), req); !errors.Is(err, compute.ErrNotCreated) {
				t.Errorf("error = %v, want ErrNotCreated", err)
			}
			if got := c.count(""); got != 0 {
				t.Errorf("%d requests, want none", got)
			}
		})
	}
}

// Without a security group, the machine would be open to the internet.
func TestCreateChecksSecurityGroup(t *testing.T) {
	other := &fakeSecurityGroup{id: "sg_other", associations: []string{"vmg_other"}}
	ours := &fakeSecurityGroup{id: "sg_test", associations: []string{"vm_9", groupID}}
	for name, tt := range map[string]struct {
		groups  []*fakeSecurityGroup
		status  int // of the list, if it fails
		created bool
	}{
		"none":               {nil, 0, false},
		"of another group":   {[]*fakeSecurityGroup{other, other}, 0, false},
		"on the second page": {[]*fakeSecurityGroup{other, ours}, 0, true},
		"list fails":         {[]*fakeSecurityGroup{ours}, 503, false},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c, d := newCloud(t)
				c.pageSize = 1
				c.securityGroups = tt.groups
				if tt.status != 0 {
					c.intercept["security groups"] = always(tt.status, "")
				}
				_, err := d.Create(limit(t, createTimeout), createRequest())
				if created := err == nil; created != tt.created {
					t.Errorf("error = %v, want a machine: %v", err, tt.created)
				}
				if !tt.created && (!errors.Is(err, compute.ErrNotCreated) || c.count("create") != 0) {
					t.Errorf("error = %v with %d build requests", err, c.count("create"))
				}
			})
		})
	}
}

// Only a refusal proves that there is no machine. No other request may be sent
// again, because there could be two then.
func TestCreateOutcome(t *testing.T) {
	const code = `{"error":{"code":"made_up","description":"Made up"}}`
	name := newName()
	withStatus := func(status int, body string) func(*http.Request) (*http.Response, error) {
		return func(*http.Request) (*http.Response, error) { return text(status, body), nil }
	}
	for label, tt := range map[string]struct {
		answer     func(*http.Request) (*http.Response, error)
		notCreated bool
	}{
		"400":              {withStatus(400, code), false},
		"401":              {withStatus(401, code), false},
		"403":              {withStatus(403, code), false},
		"404":              {withStatus(404, code), false},
		"406":              {withStatus(406, code), false},
		"409":              {withStatus(409, code), false},
		"422":              {withStatus(422, code), false},
		"400 without code": {withStatus(400, "{}"), false},
		"code of another status": {
			withStatus(403, `{"error":{"code":"organization_not_found"}}`), false,
		},
		"500":            {withStatus(500, code), false},
		"503":            {withStatus(503, code), false},
		"201 not JSON":   {withStatus(201, "<html>"), false},
		"201 without ID": {withStatus(201, "{}"), false},
		"redirect": {func(*http.Request) (*http.Response, error) {
			resp := text(307, "")
			resp.Header.Set("Location", "https://api.katapult.io/core/v1/elsewhere")
			return resp, nil
		}, false},
		"lost connection": {func(*http.Request) (*http.Response, error) {
			return nil, io.ErrUnexpectedEOF
		}, false},
		"no answer": {func(req *http.Request) (*http.Response, error) {
			<-req.Context().Done()
			return nil, req.Context().Err()
		}, false},
	} {
		t.Run(label, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c, d := newCloud(t)
				c.intercept["create"] = func(_ int, _ exchange, req *http.Request) (*http.Response, error) {
					return tt.answer(req)
				}
				req := createRequest()
				req.Name = name
				_, err := d.Create(limit(t, createTimeout), req)
				if err == nil || errors.Is(err, compute.ErrNotCreated) != tt.notCreated {
					t.Errorf("error = %v, want ErrNotCreated: %v", err, tt.notCreated)
				}
				if got := c.count("create"); got != 1 {
					t.Errorf("%d build requests, want 1", got)
				}
			})
		})
	}
}

// These are the refusals that the API documents for the build request.
func TestCreateRefused(t *testing.T) {
	name := newName()
	reasons := func(list string) string { return `{"errors":` + list + `}` }
	for label, tt := range map[string]struct {
		status     int
		code       string
		detail     string
		notCreated bool
	}{
		"no token":          {400, "missing_api_token", "{}", true},
		"invalid spec":      {400, "invalid_spec_xml", reasons(`"Made up"`), true},
		"network":           {403, "unauthorized_network_for_api_token", "{}", true},
		"invalid token":     {403, "invalid_api_token", "{}", true},
		"capabilities":      {403, "invalid_capabilities_token", "{}", true},
		"scope":             {403, "scope_not_granted", "{}", true},
		"suspended":         {403, "organization_suspended", "{}", true},
		"not activated":     {403, "organization_not_activated", "{}", true},
		"permission":        {403, "permission_denied", "{}", true},
		"organization":      {404, "organization_not_found", "{}", true},
		"validation":        {422, "validation_error", reasons(`["Too small","Too big"]`), true},
		"no detail":         {422, "validation_error", "null", false},
		"no reasons":        {422, "validation_error", reasons(`[]`), false},
		"reasons null":      {422, "validation_error", reasons(`null`), false},
		"a reason is null":  {422, "validation_error", reasons(`["Too small",null]`), false},
		"unreadable reason": {422, "validation_error", reasons(`["Too small",{"hostname":"in use"}]`), false},
		"name in use":       {422, "validation_error", reasons(`["Too small","Hostname (` + name + `) is in use"]`), false},
		"name escaped": {
			422, "validation_error",
			reasons(`["Hostname (` + strings.ReplaceAll(name, "-", `\u002d`) + `) is in use"]`), false,
		},
		"name in capitals": {
			422, "validation_error", reasons(`["Hostname (` + strings.ToUpper(name) + `) is in use"]`), false,
		},
	} {
		t.Run(label, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c, d := newCloud(t)
				c.intercept["create"] = always(tt.status,
					`{"error":{"code":"`+tt.code+`","detail":`+tt.detail+`}}`)
				req := createRequest()
				req.Name = name
				_, err := d.Create(limit(t, createTimeout), req)
				if err == nil || errors.Is(err, compute.ErrNotCreated) != tt.notCreated {
					t.Errorf("error = %v, want ErrNotCreated: %v", err, tt.notCreated)
				}
			})
		})
	}
}

// go-katapult hides that the context has ended while it reads an error.
func TestCreateCanceledWhileReading(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, d := newCloud(t)
		ctx, cancel := context.WithCancel(t.Context())
		c.intercept["create"] = func(int, exchange, *http.Request) (*http.Response, error) {
			cancel()
			return text(400, `{"error":`), nil
		}
		_, err := d.Create(ctx, createRequest())
		if !errors.Is(err, context.Canceled) || errors.Is(err, compute.ErrNotCreated) {
			t.Errorf("error = %v, want only that it was canceled", err)
		}
	})
}

func TestCreateTooManyRequests(t *testing.T) {
	t.Run("accepted later", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			c, d := newCloud(t)
			c.intercept["create"] = first(2, 429, "")
			if _, err := d.Create(limit(t, createTimeout), createRequest()); err != nil {
				t.Error(err)
			}
			if len(c.vms) != 1 || c.count("create") != 3 {
				t.Errorf("%d machines after %d requests, want 1 after 3", len(c.vms), c.count("create"))
			}
		})
	})

	t.Run("no time left", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			c, d := newCloud(t)
			c.intercept["create"] = always(429, `{"error":{"code":"made_up"}}`)
			start := time.Now()
			_, err := d.Create(limit(t, createTimeout), createRequest())
			if !errors.Is(err, compute.ErrNotCreated) {
				t.Errorf("error = %v, want ErrNotCreated", err)
			}
			if got := c.times("create", start); len(got) != 4 || got[3] != 35 {
				t.Errorf("build requests after %v seconds, want 0, 5, 15 and 35", got)
			}
			if got := time.Since(start); got > createTimeout-appearTime {
				t.Errorf("Create took %v, although nothing more could be sent", got)
			}
		})
	})

	t.Run("no time left after the check", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			c, d := newCloud(t)
			c.intercept["security groups"] = first(3, 429, "")
			_, err := d.Create(limit(t, createTimeout), createRequest())
			if !errors.Is(err, compute.ErrNotCreated) || c.count("create") != 0 {
				t.Errorf("error = %v after %d build requests, want none", err, c.count("create"))
			}
		})
	})
}

// Once the build was accepted, a machine can appear whatever happens next.
func TestCreateAfterBuildRequest(t *testing.T) {
	const page = `"pagination":{"total_pages":1}}`
	for name, tt := range map[string]struct {
		op     string
		answer func(int, exchange, *http.Request) (*http.Response, error)
		want   string // part of the error, or empty if there is a machine
	}{
		"build fails": {"build", always(200,
			`{"virtual_machine_build":{"id":"build_vm_1","state":"failed"}}`), "failed"},
		"build ends without a machine": {"build", always(200,
			`{"virtual_machine_build":{"id":"build_vm_1","state":"complete"}}`), "complete"},
		"failed looks at the build": {"build", first(3, 500, ""), ""},
		"look that hangs": {"build", func(n int, next exchange, req *http.Request) (*http.Response, error) {
			if n == 1 {
				<-req.Context().Done()
				return nil, req.Context().Err()
			}
			return next()
		}, ""},
		"failed looks at the list":    {"list", first(2, 404, ""), ""},
		"failed looks at the machine": {"get", first(2, 503, ""), ""},
		"never in the list":           {"list", always(200, `{"virtual_machines":[],`+page), "not in the list"},
		"look is refused":             {"build", always(403, `{"error":{"code":"made_up"}}`), "403 made_up"},
		"too many looks":              {"build", always(429, ""), "429"},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c, d := newCloud(t)
				c.intercept[tt.op] = tt.answer
				_, err := d.Create(limit(t, createTimeout), createRequest())
				switch {
				case tt.want == "" && err != nil:
					t.Errorf("Create: %v", err)
				case tt.want != "" && (err == nil || !strings.Contains(err.Error(), tt.want)):
					t.Errorf("error = %v, want %q", err, tt.want)
				case errors.Is(err, compute.ErrNotCreated):
					t.Errorf("error = %v, although a machine may exist", err)
				}
				if got := c.count("create"); got != 1 {
					t.Errorf("%d build requests, want 1", got)
				}
			})
		})
	}
}

func TestCreateAnotherMachine(t *testing.T) {
	for name, change := range map[string]func(*fakeVM){
		"another installation": func(v *fakeVM) {
			v.group, v.annotations["onejob-installation"] = "vmg_other", otherInstallation
		},
		// The compute config may have a machine with that name too.
		"another name": func(v *fakeVM) { v.annotations["onejob-name"] = newName() },
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c, d := newCloud(t)
				c.intercept["create"] = func(_ int, next exchange, _ *http.Request) (*http.Response, error) {
					resp, err := next()
					change(c.vms[0])
					return resp, err
				}
				_, err := d.Create(limit(t, createTimeout), createRequest())
				if !errors.Is(err, errNotOurs) || !errors.Is(err, context.DeadlineExceeded) ||
					errors.Is(err, compute.ErrNotCreated) {
					t.Errorf("error = %v, want one that says that the machine is not ours", err)
				}
			})
		})
	}
}
