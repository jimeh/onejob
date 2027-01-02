package ssh

import (
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	gossh "golang.org/x/crypto/ssh"

	"github.com/jimeh/onejob/internal/access"
	"github.com/jimeh/onejob/internal/compute"
	"github.com/jimeh/onejob/internal/jobs"
)

// newKey returns a key in the format of the configuration.
func newKey(t *testing.T) string {
	t.Helper()
	_, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	text, err := marshalKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return string(text)
}

// newProvider returns a provider with a key of its own.
func newProvider(t *testing.T) *Provider {
	t.Helper()
	p, err := New(Config{Key: newKey(t), AllowedSources: everyone})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// listen passes every connection to serve. It returns a machine at that address,
// and makes the provider use its port.
func listen(t *testing.T, p *Provider, serve func(net.Conn)) access.Machine {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close() //nolint:errcheck // the client sees the end either way
				serve(conn)
			}()
		}
	}()
	address := netip.MustParseAddrPort(l.Addr().String())
	p.port = address.Port()
	return access.Machine{Name: "machine", Address: address.Addr()}
}

// server is an SSH server that answers every command in the same way.
type server struct {
	hostKey gossh.Signer
	deny    bool // nobody can log in
	deaf    bool // does not read stdin
	answer  string
	stderr  string
	exit    int // -1 closes the connection instead
	// command is called with every command, before the answer.
	command func()

	logins, commands atomic.Int32
}

func (s *server) serve(conn net.Conn) {
	config := &gossh.ServerConfig{
		PublicKeyCallback: func(gossh.ConnMetadata, gossh.PublicKey) (*gossh.Permissions, error) {
			if s.deny {
				return nil, errors.New("denied")
			}
			return nil, nil
		},
		AuthLogCallback: func(gossh.ConnMetadata, string, error) { s.logins.Add(1) },
	}
	config.AddHostKey(s.hostKey)
	_, channels, requests, err := gossh.NewServerConn(conn, config)
	if err != nil {
		return
	}
	go gossh.DiscardRequests(requests)
	for c := range channels {
		channel, requests, err := c.Accept()
		if err != nil {
			return
		}
		for r := range requests {
			_ = r.Reply(r.Type == "exec", nil)
			s.commands.Add(1)
			if s.command != nil {
				s.command()
			}
			if !s.deaf {
				_, _ = io.Copy(io.Discard, channel)
			}
			_, _ = io.WriteString(channel.Stderr(), s.stderr)
			_, _ = io.WriteString(channel, s.answer)
			if s.exit < 0 {
				return
			}
			_, _ = channel.SendRequest("exit-status", false,
				gossh.Marshal(struct{ Status uint32 }{uint32(s.exit)}))
			_ = channel.Close()
		}
	}
}

// useHostKey makes the server the machine with that name.
func (s *server) useHostKey(t *testing.T, p *Provider, name string) {
	t.Helper()
	key, err := p.hostKey(name)
	if err != nil {
		t.Fatal(err)
	}
	s.hostKey, err = gossh.NewSignerFromSigner(key)
	if err != nil {
		t.Fatal(err)
	}
}

func TestWrongHost(t *testing.T) {
	for name, tt := range map[string]struct {
		use  func(*testing.T, *Provider, *server)
		want error
	}{
		"the machine": {use: func(t *testing.T, p *Provider, s *server) {
			s.useHostKey(t, p, "machine")
		}},
		"another machine": {want: errHostKey, use: func(t *testing.T, p *Provider, s *server) {
			s.useHostKey(t, p, "machine-2")
		}},
		"a machine of another onejob": {want: errHostKey, use: func(t *testing.T, _ *Provider, s *server) {
			other := newProvider(t)
			s.useHostKey(t, other, "machine")
		}},
		"no Ed25519 key": {want: errHostKey, use: func(t *testing.T, _ *Provider, s *server) {
			key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
			if err != nil {
				t.Fatal(err)
			}
			s.hostKey, err = gossh.NewSignerFromSigner(key)
			if err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			s := &server{answer: "idle\n"}
			p := newProvider(t)
			tt.use(t, p, s)
			m := listen(t, p, s.serve)

			if _, err := p.Check(t.Context(), m); !errors.Is(err, tt.want) {
				t.Errorf("Check: error = %v, want %v", err, tt.want)
			}
			err := p.Start(t.Context(), m, "queue", jobs.Runner{Script: "script"})
			if !errors.Is(err, tt.want) {
				t.Errorf("Start: error = %v, want %v", err, tt.want)
			}
			logins, commands := s.logins.Load(), s.commands.Load()
			if reached := logins > 0 && commands == 2; reached != (tt.want == nil) {
				t.Errorf("%d attempts to log in, %d commands", logins, commands)
			}
			if tt.want != nil && logins+commands > 0 {
				t.Errorf("%d attempts to log in, %d commands, want none", logins, commands)
			}
		})
	}
}

func TestAnswers(t *testing.T) {
	const secret = "remote-output"
	for name, tt := range map[string]struct {
		server *server
		status compute.Status
		want   error
	}{
		"idle":    {server: &server{answer: "idle\n"}, status: compute.Status{Ready: true}},
		"booting": {server: &server{answer: "booting\n"}},
		"queue": {
			server: &server{answer: "queue\na\n b\n\x00"},
			status: compute.Status{Ready: true, Queue: "a\n b\n"},
		},
		"note": {
			server: &server{answer: "note\na\n b\n\x00idle\n"},
			status: compute.Status{Ready: true, Note: "a\n b\n"},
		},
		"note as long as allowed": {
			server: &server{answer: "note\n" + strings.Repeat("x", compute.MaxNote) + "\x00idle\n"},
			status: compute.Status{Ready: true, Note: strings.Repeat("x", compute.MaxNote)},
		},
		"note too long": {
			server: &server{answer: "note\n" + strings.Repeat("x", compute.MaxNote+1) + "\x00idle\n"},
			status: compute.Status{Ready: true},
		},
		"note with a NUL byte":    {server: &server{answer: "note\na\x00b\x00idle\n"}, status: compute.Status{Ready: true}},
		"note cannot be read":     {server: &server{answer: "note\n\x00idle\n"}, status: compute.Status{Ready: true}},
		"note cut off":            {server: &server{answer: "note\n" + secret}, want: errAnswer},
		"note without idle":       {server: &server{answer: "note\n" + secret + "\x00"}, want: errAnswer},
		"note without its end":    {server: &server{answer: "note\n" + secret + "idle\n"}, want: errAnswer},
		"something after a note":  {server: &server{answer: "note\n" + secret + "\x00idle\nx"}, want: errAnswer},
		"something before a note": {server: &server{answer: "hello\nnote\n" + secret + "\x00idle\n"}, want: errAnswer},
		// A startup file of the shell can print something in front of every answer.
		"complete queue after idle":       {server: &server{answer: "idle\nqueue\nname\x00"}, want: errAnswer},
		"complete queue after note":       {server: &server{answer: "note\nqueue\nname\x00"}, want: errAnswer},
		"queue of several lines and idle": {server: &server{answer: "idle\nqueue\na\nidle\n\x00"}, want: errAnswer},
		"queue of several lines and note": {server: &server{answer: "note\nqueue\na\nidle\n\x00"}, want: errAnswer},
		"queue cut off after note":        {server: &server{answer: "note\nqueue\na\nidle\n"}, want: errAnswer},
		"queue after idle":                {server: &server{answer: "idle\nqueue\nname"}, want: errAnswer},
		"queue after booting":             {server: &server{answer: "booting\nqueue\nname"}, want: errAnswer},
		"incomplete line":                 {server: &server{answer: "idle"}, want: errAnswer},
		"queue without a name":            {server: &server{answer: "queue\n\x00"}, want: errAnswer},
		"queue cut off":                   {server: &server{answer: "queue\na\n b\n"}, want: errAnswer},
		"nothing":                         {server: &server{}, want: errAnswer},
		"something else":                  {server: &server{answer: secret}, want: errAnswer},
		"forged exit status":              {server: &server{answer: "failed\n" + secret}, want: errAnswer},
		"output but no status":            {server: &server{answer: "failed\n\n" + secret}, want: errAnswer},
		"too much":                        {server: &server{answer: "queue\n" + strings.Repeat("x", maxOutput) + "\x00"}, want: errAnswer},
		"too much on stderr": {
			server: &server{answer: "idle\n", stderr: strings.Repeat("x", maxOutput+1)}, want: errAnswer,
		},
		"as much as allowed on stderr": {
			server: &server{answer: "idle\n", stderr: strings.Repeat("x", maxOutput)},
			status: compute.Status{Ready: true},
		},
		"refused":               {server: &server{answer: secret, exit: 14}, want: exitSuperseded},
		"unknown exit code":     {server: &server{answer: secret, exit: 1}, want: exitError(1)},
		"connection lost":       {server: &server{answer: "idle\n", exit: -1}, want: errLost},
		"login denied":          {server: &server{deny: true}, want: errLogin},
		"not ready for a Start": {server: &server{exit: 15}, want: exitNotReady},
	} {
		t.Run(name, func(t *testing.T) {
			p := newProvider(t)
			tt.server.useHostKey(t, p, "machine")
			m := listen(t, p, tt.server.serve)
			status, err := p.Check(t.Context(), m)
			if !errors.Is(err, tt.want) {
				t.Fatalf("error = %v, want %v", err, tt.want)
			}
			if err != nil && strings.Contains(err.Error(), secret) {
				t.Errorf("error %q contains the output of the machine", err)
			}
			if status != tt.status {
				t.Errorf("status = %+v, want %+v", status, tt.status)
			}
		})
	}
}

func TestFailedSetupOutput(t *testing.T) {
	const failed = "ssh: the setup script failed with exit status 7"
	for name, tt := range map[string]struct{ output, want string }{
		"no line after the status": {output: "", want: failed},
		"no file":                  {output: "\n", want: failed},
		"empty lines":              {output: "\n\n\n \r\n", want: failed},
		"lines":                    {output: "\n\na\n\n  b\n", want: failed + ", its output ended with: a | b"},
		"many lines": {
			output: "\n1\n2\n3\n4\n5\n6\n7\n8\n9\n10\n11\n12",
			want:   failed + ", its output ended with: 3 | 4 | 5 | 6 | 7 | 8 | 9 | 10 | 11 | 12",
		},
		"a long line": {
			output: "\nx" + strings.Repeat("ab", 2000),
			want:   failed + ", its output ended with: " + strings.Repeat("ab", 500),
		},
		"cut in a character": {
			output: "\n" + strings.Repeat("ä", 600) + "b",
			want:   failed + ", its output ended with: " + strings.Repeat("ä", 499) + "b",
		},
		"not printable": {
			output: "\na\x1b[31mb\x00c\td\u202ee\u2028f\xffg\n\xc3",
			want:   failed + ", its output ended with: a [31mb c d e f g",
		},
	} {
		t.Run(name, func(t *testing.T) {
			p := newProvider(t)
			s := &server{answer: "failed\n7" + tt.output}
			s.useHostKey(t, p, "machine")
			_, err := p.Check(t.Context(), listen(t, p, s.serve))
			if err == nil || err.Error() != tt.want {
				t.Errorf("error = %v, want %s", err, tt.want)
			}
		})
	}
}

// The script has a credential, so nothing may keep it in memory after the call.
func TestTooMuchOutputBeforeScript(t *testing.T) {
	tooMuch := strings.Repeat("x", maxOutput+1)
	for name, s := range map[string]*server{
		"stdout": {deaf: true, answer: tooMuch},
		"stderr": {deaf: true, stderr: tooMuch},
	} {
		t.Run(name, func(t *testing.T) {
			// It fails the test if a goroutine is left that nothing can wake up.
			synctest.Test(t, func(t *testing.T) {
				p := newProvider(t)
				s.useHostKey(t, p, "machine")
				m := listen(t, p, s.serve)
				// More than the server accepts without reading it.
				script := strings.Repeat("x", 8<<20)
				err := p.Start(t.Context(), m, "queue", jobs.Runner{Script: script})
				if !errors.Is(err, errAnswer) {
					t.Errorf("error = %v, want %v", err, errAnswer)
				}
			})
		})
	}
}

// A machine that boots can fail in many ways before it proves who it is.
func TestNotReachable(t *testing.T) {
	check := func(t *testing.T, p *Provider, m access.Machine) {
		t.Helper()
		status, err := p.Check(t.Context(), m)
		port := fmt.Sprintf("port %d ", p.port)
		if err != nil || status.Ready || !strings.Contains(status.Reason, port) ||
			!strings.Contains(status.Reason, "allowed sources") {
			t.Errorf("Check = %+v, %v, want not ready, with the port and what to check", status, err)
		}
		if err := p.Start(t.Context(), m, "queue", jobs.Runner{}); !errors.Is(err, errUnreachable) {
			t.Errorf("Start: error = %v, want %v", err, errUnreachable)
		}
	}

	for name, serve := range map[string]func(net.Conn){
		"closed": func(net.Conn) {},
		"reset": func(conn net.Conn) {
			_ = conn.(*net.TCPConn).SetLinger(0) //nolint:errcheck // a wrong type should panic
		},
		"closed after the version": func(conn net.Conn) {
			_, _ = io.WriteString(conn, "SSH-2.0-test\r\n")
		},
	} {
		t.Run(name, func(t *testing.T) {
			p := newProvider(t)
			m := listen(t, p, serve)
			check(t, p, m)
		})
	}

	t.Run("refused", func(t *testing.T) {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		address := netip.MustParseAddrPort(l.Addr().String())
		if err := l.Close(); err != nil {
			t.Fatal(err)
		}
		p := newProvider(t)
		p.port = address.Port()
		check(t, p, access.Machine{Name: "machine", Address: address.Addr()})
	})

	t.Run("silent", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			p := newProvider(t)
			p.dial = func(context.Context, string, string) (net.Conn, error) {
				client, server := net.Pipe()
				go io.Copy(io.Discard, server) //nolint:errcheck // it ends with the client
				return client, nil
			}
			began := time.Now()
			check(t, p, access.Machine{Name: "machine"})
			if got := time.Since(began); got != 2*connectTimeout {
				t.Errorf("two calls took %s, want %s", got, 2*connectTimeout)
			}
		})
	})
}

func TestCancel(t *testing.T) {
	for name, prepare := range map[string]func(t *testing.T, p *Provider, reached func()) access.Machine{
		"dial": func(t *testing.T, p *Provider, reached func()) access.Machine {
			p.dial = func(ctx context.Context, _, _ string) (net.Conn, error) {
				reached()
				<-ctx.Done()
				return nil, ctx.Err()
			}
			return access.Machine{Name: "machine"}
		},
		"handshake": func(t *testing.T, p *Provider, reached func()) access.Machine {
			return listen(t, p, func(conn net.Conn) {
				reached()
				_, _ = io.Copy(io.Discard, conn) // until the client gives up
			})
		},
		"command": func(t *testing.T, p *Provider, reached func()) access.Machine {
			s := &server{command: func() {
				reached()
				<-t.Context().Done()
			}}
			s.useHostKey(t, p, "machine")
			return listen(t, p, s.serve)
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			p := newProvider(t)
			m := prepare(t, p, cancel)
			began := time.Now()
			_, err := p.Check(ctx, m)
			if !errors.Is(err, context.Canceled) {
				t.Errorf("error = %v, want %v", err, context.Canceled)
			}
			if got := time.Since(began); got >= connectTimeout {
				t.Errorf("returned after %s", got)
			}
		})
	}
}

// stuckConn is a connection that closing does not wake up. It behaves like an SSH
// client that hangs because of what a job made its machine send.
type stuckConn struct {
	net.Conn
	reading, release chan struct{}
}

func (c *stuckConn) Read([]byte) (int, error) {
	close(c.reading)
	<-c.release
	return 0, io.EOF
}

func (c *stuckConn) Write(p []byte) (int, error) { return len(p), nil }
func (c *stuckConn) Close() error                { return nil }
func (c *stuckConn) SetDeadline(time.Time) error { return nil }

func TestCancelStuckConnection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		conn := &stuckConn{reading: make(chan struct{}), release: make(chan struct{})}
		p := newProvider(t)
		p.dial = func(context.Context, string, string) (net.Conn, error) { return conn, nil }
		ctx, cancel := context.WithCancel(t.Context())
		result := make(chan error, 1)
		go func() {
			_, err := p.Check(ctx, access.Machine{Name: "machine"})
			result <- err
		}()

		<-conn.reading
		cancel()
		synctest.Wait()
		select {
		case err := <-result:
			if !errors.Is(err, context.Canceled) {
				t.Errorf("error = %v, want %v", err, context.Canceled)
			}
		default:
			t.Error("Check still waits for the connection")
		}
		close(conn.release)
	})
}

func TestQueueName(t *testing.T) {
	p := newProvider(t)
	p.dial = func(context.Context, string, string) (net.Conn, error) {
		t.Error("connected")
		return nil, errors.New("not reachable")
	}
	for name, queue := range map[string]string{
		"empty": "", "too long": strings.Repeat("x", maxQueue+1), "NUL byte": "a\x00b",
	} {
		if err := p.Start(t.Context(), access.Machine{}, queue, jobs.Runner{}); err == nil {
			t.Errorf("%s: error = %v", name, err)
		}
	}
}
