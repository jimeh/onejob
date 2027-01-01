package daemon

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"sync/atomic"
	"time"
)

const (
	// listenDelay is the time between two attempts to listen on an address.
	listenDelay = 10 * time.Second
	// maxConnections is how many a server has at a time. It closes others at once.
	maxConnections = 64
)

// server answers HTTP requests on one address until it is stopped. If it cannot listen
// there, it tries again and again. onejob goes on meanwhile, because its machines need it
// more than anyone needs an answer.
type server struct {
	log     *slog.Logger
	listen  func() (net.Listener, error)
	delay   time.Duration
	http    *http.Server
	problem atomic.Pointer[string]
	cancel  context.CancelFunc
	done    chan struct{}
}

// startServer listens before it returns, if that is possible. The name says what the
// server is for.
func (d *Daemon) startServer(name string, listen func() (net.Listener, error), h http.Handler) *server {
	ctx, cancel := context.WithCancel(context.Background())
	s := &server{
		log: d.log.With("for", name), listen: listen, delay: d.listenDelay, http: newHTTPServer(h),
		cancel: cancel, done: make(chan struct{}),
	}
	first := s.tryListen()
	go func() {
		defer close(s.done)
		s.run(ctx, first)
	}()
	return s
}

// newHTTPServer returns a server for requests without a body, from anyone who can reach
// it. It logs nothing about them.
func newHTTPServer(h http.Handler) *http.Server {
	var connections atomic.Int32
	s := &http.Server{
		Handler:                      h,
		ReadHeaderTimeout:            5 * time.Second,
		ReadTimeout:                  5 * time.Second,
		WriteTimeout:                 10 * time.Second,
		MaxHeaderBytes:               8 << 10,
		ErrorLog:                     slog.NewLogLogger(slog.DiscardHandler, 0),
		DisableGeneralOptionsHandler: true,
		ConnState: func(c net.Conn, state http.ConnState) {
			switch state {
			case http.StateNew:
				if connections.Add(1) > maxConnections {
					_ = c.Close()
				}
			case http.StateClosed, http.StateHijacked:
				connections.Add(-1)
			case http.StateActive, http.StateIdle:
			}
		},
	}
	s.SetKeepAlivesEnabled(false)
	return s
}

func (s *server) run(ctx context.Context, l net.Listener) {
	for {
		if l != nil {
			if err := s.http.Serve(l); ctx.Err() == nil {
				s.noteProblem(err)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(s.delay):
		}
		l = s.tryListen()
	}
}

// tryListen returns nil if it does not work now.
func (s *server) tryListen() net.Listener {
	l, err := s.listen()
	if err != nil {
		s.noteProblem(err)
		return nil
	}
	s.problem.Store(nil)
	s.log.Info("listening", "address", l.Addr())
	return l
}

// noteProblem logs an error, unless it is the same as the last one.
func (s *server) noteProblem(err error) {
	text := err.Error()
	if last := s.problem.Swap(&text); last == nil || *last != text {
		s.log.Error("cannot listen, and will try again", "error", err)
	}
}

// stop closes the address. It waits for no client.
func (s *server) stop() {
	s.cancel()
	_ = s.http.Close()
	<-s.done
}

// reply answers with one line of text. What it says must be fit for everyone.
func reply(w http.ResponseWriter, code int, text string) {
	setHeaders(w, "text/plain; charset=utf-8")
	w.WriteHeader(code)
	_, _ = io.WriteString(w, text+"\n") // The client is gone if this fails.
}

func setHeaders(w http.ResponseWriter, contentType string) {
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
}
