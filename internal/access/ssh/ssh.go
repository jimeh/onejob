// Package ssh reaches machines over SSH.
//
// Cloud-init prepares a machine for it, see UserData. After that, onejob sends a
// Bash program with every call. The programs are in the directory machine.
package ssh

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	_ "embed"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	gossh "golang.org/x/crypto/ssh"

	"github.com/jimeh/onejob/internal/access"
	"github.com/jimeh/onejob/internal/compute"
	"github.com/jimeh/onejob/internal/jobs"
)

const (
	// connectTimeout limits connecting and logging in, so that a machine that
	// does not answer yet is not mistaken for a call that hangs.
	connectTimeout = 10 * time.Second
	// maxOutput limits what a machine can make onejob read, for stdout and stderr
	// each.
	maxOutput = 64 << 10
	// maxQueue keeps the name of a queue well below the limits for the arguments
	// of a command.
	maxQueue = 4 << 10
	// These limit the output of a failed setup in an error.
	maxSetupLines  = 10
	maxSetupOutput = 1000
)

// DefaultPort is the port of the SSH server if the config has none.
const DefaultPort = 22

//go:embed machine/common.sh
var commonProgram string

//go:embed machine/check.sh
var checkProgram string

//go:embed machine/start.sh
var startProgram string

// Config is the configuration of a Provider.
type Config struct {
	// Key is the private key of onejob, an Ed25519 key in the format of OpenSSH
	// without a passphrase. It is never logged.
	//
	// It must stay the same. With a new key, onejob cannot reach any machine that
	// already exists, and the compute provider may not recognize them as its own.
	Key string
	// AllowedSources are the addresses from which onejob reaches the machines.
	// The machines accept no other traffic from outside.
	//
	// It is required, and a family without a prefix has no open port. To open the
	// SSH port to everyone, use 0.0.0.0/0 and ::/0.
	AllowedSources []netip.Prefix
	// Port is the port of the SSH server on the machines. The default is DefaultPort.
	Port uint16
}

// Provider implements access.Provider over SSH.
type Provider struct {
	key    ed25519.PrivateKey
	signer gossh.Signer
	port   uint16
	// sources are the prefixes that may connect to the port.
	sources []netip.Prefix
	// token identifies this process in the claims on the machines.
	token string
	dial  func(ctx context.Context, network, address string) (net.Conn, error)
}

var _ access.Provider = (*Provider)(nil)

// New returns a provider that uses the key in cfg.
func New(cfg Config) (*Provider, error) {
	if len(cfg.AllowedSources) == 0 {
		return nil, errors.New("ssh: no allowed sources")
	}
	for _, source := range cfg.AllowedSources {
		if !source.IsValid() || source.Addr().Is4In6() {
			return nil, fmt.Errorf("ssh: allowed source %q is not an IPv4 or IPv6 prefix", source)
		}
		if source != source.Masked() {
			return nil, fmt.Errorf("ssh: allowed source %q has bits set after its length", source)
		}
	}
	key, err := parseKey(cfg.Key)
	if err != nil {
		return nil, err
	}
	signer, err := gossh.NewSignerFromSigner(key)
	if err != nil {
		return nil, fmt.Errorf("ssh: %w", err)
	}
	if cfg.Port == 0 {
		cfg.Port = DefaultPort
	}
	return &Provider{
		key:     key,
		signer:  signer,
		port:    cfg.Port,
		sources: slices.Clone(cfg.AllowedSources),
		token:   rand.Text(),
		dial:    new(net.Dialer).DialContext,
	}, nil
}

// Errors never contain what a machine sent, because a job can control it. The only
// exception is the output of a setup that failed, see lastOutput.
var (
	errUnreachable = errors.New("ssh: cannot connect to the machine")
	errHostKey     = errors.New("ssh: the host key is not the one of this machine")
	errLogin       = errors.New("ssh: cannot log in to the machine")
	errLost        = errors.New("ssh: lost the connection to the machine")
	errAnswer      = errors.New("ssh: unexpected answer from the machine")
)

// exitError is the exit code of a program on the machine.
type exitError int

const (
	exitBusy       exitError = 10
	exitNoQueue    exitError = 11
	exitIncomplete exitError = 12
	exitStarted    exitError = 13
	exitSuperseded exitError = 14
	exitNotReady   exitError = 15
	exitNoUnit     exitError = 16
)

func (e exitError) Error() string {
	switch e {
	case exitBusy:
		return "ssh: another call to the machine did not end in time"
	case exitNoQueue:
		return "ssh: the record of the queue is empty"
	case exitIncomplete:
		return "ssh: the machine did not get the whole script"
	case exitStarted:
		return "ssh: the machine already has a queue"
	case exitSuperseded:
		return "ssh: the machine is not claimed by this process"
	case exitNotReady:
		return "ssh: the setup of the machine did not succeed"
	case exitNoUnit:
		return "ssh: systemd did not start the runner"
	}
	return fmt.Sprintf("ssh: the program on the machine failed with exit status %d", int(e))
}

// Check implements access.Provider.
func (p *Provider) Check(ctx context.Context, m access.Machine) (compute.Status, error) {
	out, err := p.run(ctx, m, commonProgram+checkProgram, "",
		p.token, strconv.Itoa(compute.MaxNote+1)) // One byte more shows that a note is too long.
	if errors.Is(err, errUnreachable) {
		return compute.Status{Reason: fmt.Sprintf("cannot connect to port %d over SSH; if this lasts, "+
			"check that the allowed sources have the address of onejob as the machines see it, "+
			"and that the firewall of the compute service lets it through", p.port)}, nil
	}
	if err != nil {
		return compute.Status{}, err
	}

	word, rest, _ := strings.Cut(out, "\n")
	switch {
	// Nothing may follow these two. It could be a queue, after something that a
	// startup file of the shell printed.
	case out == "booting\n":
		return compute.Status{}, nil
	case out == "idle\n":
		return compute.Status{Ready: true}, nil
	case word == "note":
		// An answer about a queue ends with the NUL byte, so it never looks like this.
		if note, ok := strings.CutSuffix(rest, "\x00idle\n"); ok {
			if len(note) > compute.MaxNote || strings.Contains(note, "\x00") {
				note = ""
			}
			return compute.Status{Ready: true, Note: note}, nil
		}
	case word == "queue":
		// If the connection was lost, the start of the name could be another queue.
		if queue, ok := strings.CutSuffix(rest, "\x00"); ok && queue != "" {
			return compute.Status{Ready: true, Queue: queue}, nil
		}
	case word == "failed":
		line, output, _ := strings.Cut(rest, "\n")
		if status, err := strconv.Atoi(line); err == nil {
			text := fmt.Sprintf("ssh: the setup script failed with exit status %d", status)
			if output = lastOutput(output); output != "" {
				text += ", its output ended with: " + output
			}
			return compute.Status{}, errors.New(text)
		}
	}
	return compute.Status{}, errAnswer
}

// lastOutput returns the end of an output as one line that is short and safe to
// log.
func lastOutput(output string) string {
	// An invalid byte becomes a RuneError here.
	output = strings.Map(func(r rune) rune {
		if r == '\n' || r != utf8.RuneError && unicode.IsPrint(r) {
			return r
		}
		return ' '
	}, output)
	var lines []string
	for line := range strings.Lines(output) {
		if line = strings.TrimSpace(line); line != "" {
			lines = append(lines, line)
		}
	}
	output = strings.Join(lines[max(0, len(lines)-maxSetupLines):], " | ")
	// This can cut a character in half.
	return strings.ToValidUTF8(output[max(0, len(output)-maxSetupOutput):], "")
}

// Start implements access.Provider.
func (p *Provider) Start(ctx context.Context, m access.Machine, queue string, r jobs.Runner) error {
	if queue == "" || len(queue) > maxQueue || strings.Contains(queue, "\x00") {
		return errors.New("ssh: the name of the queue is empty, too long or has a NUL byte")
	}
	_, err := p.run(ctx, m, commonProgram+startProgram, r.Script,
		p.token, strconv.Itoa(len(r.Script)), queue)
	return err
}

// run runs a Bash program on the machine and returns its output. The error is
// errUnreachable if it failed before the host key was verified.
func (p *Provider) run(
	ctx context.Context,
	m access.Machine,
	program, stdin string,
	args ...string,
) (out string, err error) {
	defer func() {
		if err != nil && ctx.Err() != nil {
			out, err = "", ctx.Err()
		}
	}()

	deadline := time.Now().Add(connectTimeout)
	dialCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	address := netip.AddrPortFrom(m.Address, p.port).String()
	conn, err := p.dial(dialCtx, "tcp", address)
	if err != nil {
		return "", errUnreachable
	}
	defer conn.Close() //nolint:errcheck // nothing is left to send
	defer context.AfterFunc(ctx, func() { _ = conn.Close() })()

	if err := conn.SetDeadline(deadline); err != nil {
		return "", errUnreachable
	}
	command := "bash -c " + quote(program) + " onejob"
	for _, arg := range args {
		command += " " + quote(arg)
	}

	// Closing the connection normally ends this. But a job has root, so it can
	// replace the SSH server, and x/crypto can hang for good on what that sends.
	// The pool must not wait for it.
	type result struct {
		out string
		err error
	}
	done := make(chan result, 1)
	go func() {
		out, err := p.talk(conn, address, m.Name, command, stdin)
		done <- result{out, err}
	}()
	select {
	case r := <-done:
		return r.out, r.err
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

// talk logs in to the machine and runs a command. The deadline of the connection
// only applies to the login.
func (p *Provider) talk(conn net.Conn, address, name, command, stdin string) (string, error) {
	client, err := p.login(conn, address, name)
	if err != nil {
		return "", err
	}
	if err := conn.SetDeadline(time.Time{}); err != nil {
		return "", errLost
	}
	return execute(client, command, stdin)
}

// login proves that the machine at the other end is the one with that name, and
// then logs in. Addresses are reused, so another one may answer. It gets nothing
// from onejob, not even an attempt to log in.
func (p *Provider) login(conn net.Conn, address, name string) (*gossh.Client, error) {
	hostKey, err := p.hostKey(name)
	if err != nil {
		return nil, err
	}
	want, err := gossh.NewPublicKey(hostKey.Public())
	if err != nil {
		return nil, fmt.Errorf("ssh: %w", err)
	}

	var verified atomic.Bool
	c, channels, requests, err := gossh.NewClientConn(conn, address, &gossh.ClientConfig{
		User:              "root",
		Auth:              []gossh.AuthMethod{gossh.PublicKeys(p.signer)},
		HostKeyAlgorithms: []string{gossh.KeyAlgoED25519},
		HostKeyCallback: func(_ string, _ net.Addr, got gossh.PublicKey) error {
			if !bytes.Equal(got.Marshal(), want.Marshal()) {
				return errHostKey
			}
			verified.Store(true)
			return nil
		},
	})
	if err == nil {
		return gossh.NewClient(c, channels, requests), nil
	}

	negotiation, ok := errors.AsType[*gossh.AlgorithmNegotiationError](err)
	switch {
	case errors.Is(err, errHostKey), ok && negotiation.What == "host key":
		return nil, errHostKey
	case verified.Load():
		return nil, errLogin
	}
	return nil, errUnreachable
}

func execute(client *gossh.Client, command, stdin string) (string, error) {
	session, err := client.NewSession()
	if err != nil {
		return "", errLost
	}
	// Each stream is written by a goroutine of its own, so they share no buffer.
	stdout, stderr := limitedOutput{client: client}, limitedOutput{client: client}
	session.Stdin = strings.NewReader(stdin)
	session.Stdout, session.Stderr = &stdout, &stderr
	err = session.Run(command)
	if stdout.exceeded || stderr.exceeded {
		return "", errAnswer
	}
	if err != nil {
		if exit, ok := errors.AsType[*gossh.ExitError](err); ok {
			return "", exitError(exit.ExitStatus())
		}
		return "", errLost
	}
	return stdout.buf.String(), nil
}

// limitedOutput keeps up to maxOutput bytes. More than that closes the
// connection, because the program on the machine may never end.
type limitedOutput struct {
	client   *gossh.Client
	buf      bytes.Buffer
	exceeded bool
}

func (o *limitedOutput) Write(p []byte) (int, error) {
	if o.buf.Len()+len(p) > maxOutput {
		o.exceeded = true
		_ = o.client.Close()
		return 0, errAnswer
	}
	return o.buf.Write(p)
}

// quote makes a string one word for the shell.
func quote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
