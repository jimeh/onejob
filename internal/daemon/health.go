package daemon

import (
	"context"
	"net"
	"net/http"
	"net/netip"
	"time"
)

const (
	// turnLimit is how long ago the pool may have ended a turn. It usually does that every
	// 10 seconds, and never waits for a service.
	turnLimit = time.Minute
	// outageLimit is how long a service may not work until onejob is not ready.
	outageLimit = 5 * time.Minute
	// collectLimit is how long a request for the health check waits for the state.
	collectLimit = 3 * time.Second
)

// health answers whether onejob works. Everyone may ask, so it says nothing else.
type health struct {
	// live must take no lock, because it has to answer if onejob hangs.
	live  func() bool
	ready func(context.Context) bool
}

func (h health) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var fine func(context.Context) bool
	switch r.URL.Path {
	case "/livez":
		fine = func(context.Context) bool { return h.live() }
	case "/readyz":
		fine = func(ctx context.Context) bool { return h.live() && h.ready(ctx) }
	default:
		reply(w, http.StatusNotFound, "not found")
		return
	}
	switch {
	case r.Method != http.MethodGet && r.Method != http.MethodHead:
		w.Header().Set("Allow", "GET, HEAD")
		reply(w, http.StatusMethodNotAllowed, "only GET and HEAD")
	case fine(r.Context()):
		reply(w, http.StatusOK, "ok")
	default:
		reply(w, http.StatusServiceUnavailable, "fail")
	}
}

// alive reports whether the pool still does its work, or whether onejob stops. The time of
// its last turn is zero before the first one has ended. How long a stop may take is up to
// the supervisor.
func alive(ctx context.Context, started, turned time.Time) bool {
	if turned.IsZero() {
		turned = started
	}
	return ctx.Err() != nil || time.Since(turned) < turnLimit
}

// newHealth returns the handler for a daemon that runs with ctx.
func (d *Daemon) newHealth(ctx context.Context, started time.Time) health {
	return health{
		live: func() bool { return alive(ctx, started, d.pool.LastTurn()) },
		ready: func(ctx context.Context) bool {
			ctx, cancel := context.WithTimeout(ctx, collectLimit)
			defer cancel()
			s, err := d.collector.get(ctx)
			return err == nil && s.ready()
		},
	}
}

// healthCheck runs the server for the health check. Only the goroutine of Run uses it.
type healthCheck struct {
	daemon  *Daemon
	handler health
	address netip.AddrPort // of the server, or not valid if there is none
	server  *server
}

// update makes the server listen where the config in use says. One that has the address
// already goes on.
func (h *healthCheck) update() {
	address := h.daemon.parts.config.HealthAddress
	if address == h.address {
		return
	}
	// The old one may keep the new one from listening, such as on 127.0.0.1 and 0.0.0.0.
	h.stop()
	h.address = address
	if address.IsValid() {
		h.server = h.daemon.startServer("the health check",
			func() (net.Listener, error) { return h.daemon.listenTCP(address) }, h.handler)
	}
	h.daemon.shown.update(func(f *facts) { f.health = h.server })
}

func (h *healthCheck) stop() {
	if h.server != nil {
		h.server.stop()
		h.server = nil
	}
}

// ready reports whether every service that onejob needs has worked lately. One that is
// not needed anymore does not count, also if it still has machines.
func (s *snapshot) ready() bool {
	for _, c := range s.pool.Services {
		if !c.NeededSince.IsZero() && s.active().Sub(latest(c.ListedAt, c.NeededSince)) >= outageLimit {
			return false
		}
	}
	for _, r := range s.reports {
		if !r.Unreachable.IsZero() && s.active().Sub(r.Unreachable) >= outageLimit {
			return false
		}
	}
	return true
}

func latest(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

// listenTCP listens only on the family of the address. Go would otherwise also open IPv6
// for 0.0.0.0.
func listenTCP(address netip.AddrPort) (net.Listener, error) {
	network := "tcp6"
	if address.Addr().Is4() {
		network = "tcp4"
	}
	return net.Listen(network, address.String())
}
