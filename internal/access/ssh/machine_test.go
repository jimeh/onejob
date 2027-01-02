package ssh

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jimeh/onejob/internal/access"
	"github.com/jimeh/onejob/internal/compute"
	"github.com/jimeh/onejob/internal/jobs"
)

// These tests run real machines: containers with systemd, cloud-init and
// OpenSSH. The containers must not get --privileged or the network of the host,
// or cloud-init, systemd and the firewall can reach the host.

const (
	image = "onejob-ssh-test"
	// dockerImage also has Docker.
	dockerImage = "onejob-ssh-test-docker"
	// patience limits every wait. It is longer than any of them should take.
	patience = 90 * time.Second

	// runner is a script that waits for finishRunner. It reads its stdin, because
	// a real one may do that too.
	runner = `echo runner-began >/dev/console
cat >/dev/null
until [[ -e /run/finish ]]; do sleep 0.1; done
echo runner-finished >/dev/console
`
	// holdUnit is a setup script. It makes the program that starts a runner wait
	// after it created the unit, and before it records the queue.
	holdUnit = `cat >/usr/local/bin/systemd-run <<'END'
#!/bin/bash
/usr/bin/systemd-run "$@" || exit
echo "$PPID $$" >/run/held.new
mv /run/held.new /run/held
until [[ -e /run/release ]]; do sleep 0.1; done
END
chmod +x /usr/local/bin/systemd-run
`
)

// These build the images.
var (
	buildImage       = sync.OnceValue(func() error { return buildStage("machine", image) })
	buildDockerImage = sync.OnceValue(func() error { return buildStage("docker", dockerImage) })
)

func buildStage(stage, tag string) error {
	if out, err := exec.Command("docker", "version").CombinedOutput(); err != nil {
		return fmt.Errorf("docker is not available: %w\n%s", err, out)
	}
	out, err := exec.Command("docker", "build", "--target", stage, "--tag", tag, "testdata").CombinedOutput()
	if err != nil {
		return fmt.Errorf("%w: %w\n%s", errBuild, err, out)
	}
	return nil
}

// need builds an image, or skips the test without Docker.
func need(t *testing.T, build func() error) {
	t.Helper()
	if err := build(); err != nil {
		if os.Getenv("CI") == "" && !errors.Is(err, errBuild) {
			t.Skip(err)
		}
		t.Fatal(err)
	}
}

var errBuild = errors.New("cannot build the image")

// machine is a container that behaves like a new machine. It stops when it powers off,
// or at the end of the test.
type machine struct {
	access.Machine
	t       *testing.T
	config  Config
	console output
	stopped chan struct{}
}

// output collects what a process writes.
type output struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (o *output) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.buf.Write(p)
}

func (o *output) String() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.buf.String()
}

// boot starts a machine that accepts connections from everywhere.
func boot(t *testing.T, setup string) *machine {
	t.Helper()
	return bootWith(t, everyone, setup, "")
}

// bootWith starts a machine with the user data of a provider. The script prepare
// runs on it before systemd starts.
func bootWith(t *testing.T, sources []netip.Prefix, setup, prepare string, flags ...string) *machine {
	t.Helper()
	t.Parallel()
	need(t, buildImage)
	return bootImage(t, image, sources, setup, prepare, flags...)
}

// bootImage is bootWith for another image.
func bootImage(
	t *testing.T, image string, sources []netip.Prefix, setup, prepare string, flags ...string,
) *machine {
	t.Helper()
	m := newMachine(t, sources)
	userData, err := m.provider().UserData(m.Name, setup)
	if err != nil {
		t.Fatal(err)
	}
	m.run(image, userData, prepare, append(flags, "--rm")...)
	return m
}

func newMachine(t *testing.T, sources []netip.Prefix) *machine {
	t.Helper()
	return &machine{
		Machine: access.Machine{
			Name:    "onejob-test-" + strings.ToLower(rand.Text()[:12]),
			Address: netip.MustParseAddr("127.0.0.1"),
		},
		t:       t,
		config:  Config{Key: newKey(t), AllowedSources: sources},
		stopped: make(chan struct{}),
	}
}

// run starts the container.
func (m *machine) run(image, userData, prepare string, flags ...string) {
	t := m.t
	t.Helper()
	seed := t.TempDir()
	for name, content := range map[string]string{
		"user-data": userData,
		"meta-data": "instance-id: " + m.Name + "\n",
	} {
		if err := os.WriteFile(filepath.Join(seed, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	args := []string{
		"run", "--tty", "--name", m.Name,
		"--cap-add", "SYS_ADMIN", "--cap-add", "NET_ADMIN",
		"--security-opt", "apparmor=unconfined", "--security-opt", "seccomp=unconfined",
		"--cgroupns", "private", "--tmpfs", "/run", "--tmpfs", "/tmp",
		"--volume", seed + ":/var/lib/cloud/seed/nocloud:ro",
		"--publish", "127.0.0.1::22",
	}
	run := exec.Command("docker", append(append(args, flags...), image, prepare)...)
	run.Stdout, run.Stderr = &m.console, &m.console
	if err := run.Start(); err != nil {
		t.Fatal(err)
	}
	go func() {
		defer close(m.stopped)
		_ = run.Wait() // The exit code says nothing about the machine.
	}()
	t.Cleanup(func() {
		// It fails if the machine was removed already.
		_ = exec.Command("docker", "stop", "--time", "5", m.Name).Run()
		m.waitStopped()
		if t.Failed() {
			t.Logf("console:\n%s", &m.console)
		}
	})

	m.wait("the port", func() error {
		out, err := exec.Command("docker", "port", m.Name, "22/tcp").Output()
		if err != nil {
			return err
		}
		_, port, _ := strings.Cut(strings.TrimSpace(string(out)), ":")
		n, err := strconv.ParseUint(port, 10, 16)
		m.config.Port = uint16(n)
		return err
	})
}

// provider returns what a new process of onejob would use.
func (m *machine) provider() *Provider {
	m.t.Helper()
	p, err := New(m.config)
	if err != nil {
		m.t.Fatal(err)
	}
	return p
}

// wait repeats try until it succeeds.
func (m *machine) wait(what string, try func() error) {
	m.t.Helper()
	deadline := time.Now().Add(patience)
	for {
		err := try()
		if err == nil {
			return
		}
		select {
		case <-m.stopped:
			m.t.Fatalf("the machine stopped while waiting for %s: %v", what, err)
		case <-time.After(50 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			m.t.Fatalf("no sign of %s: %v", what, err)
		}
	}
}

func (m *machine) waitStopped() {
	m.t.Helper()
	select {
	case <-m.stopped:
	case <-time.After(patience):
		m.t.Fatal("the machine did not stop")
	}
}

func (m *machine) waitConsole(text string) {
	m.t.Helper()
	m.wait(text, func() error {
		if !strings.Contains(m.console.String(), text) {
			return errors.New("not on the console")
		}
		return nil
	})
}

// waitIdle checks the machine until it is ready.
func (m *machine) waitIdle(p *Provider) {
	m.t.Helper()
	m.wait("an idle machine", func() error {
		status, err := p.Check(m.t.Context(), m.Machine)
		if err != nil {
			m.t.Fatal(err)
		}
		if !status.Ready {
			return errors.New("not ready")
		}
		if status.Queue != "" {
			m.t.Fatalf("queue = %q, want none", status.Queue)
		}
		return nil
	})
}

// exec runs a Bash script on the machine, but not over SSH.
func (m *machine) exec(script string) (string, error) {
	out, err := exec.Command("docker", "exec", m.Name, "bash", "-c", script).CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("%w: %s", err, out)
	}
	return string(out), nil
}

func (m *machine) mustExec(script string) string {
	m.t.Helper()
	out, err := m.exec(script)
	if err != nil {
		m.t.Fatalf("%s: %v", script, err)
	}
	return out
}

func (m *machine) finishRunner() {
	m.t.Helper()
	m.mustExec("touch /run/finish")
	m.waitStopped()
	if !strings.Contains(m.console.String(), "runner-finished") {
		m.t.Error("the machine stopped before the runner finished")
	}
}

func (m *machine) wantCheck(p *Provider, want compute.Status, wantErr error) {
	m.t.Helper()
	got, err := p.Check(m.t.Context(), m.Machine)
	if got != want || !errors.Is(err, wantErr) {
		m.t.Errorf("Check = %+v, %v, want %+v, %v", got, err, want, wantErr)
	}
}

func (m *machine) start(p *Provider, queue, script string) error {
	return p.Start(m.t.Context(), m.Machine, queue, jobs.Runner{Script: script})
}

func (m *machine) mustStart(p *Provider, queue, script string) {
	m.t.Helper()
	if err := m.start(p, queue, script); err != nil {
		m.t.Fatal(err)
	}
	m.waitConsole("runner-began")
}

// wantUntouched fails the test if a Start left anything on the machine.
func (m *machine) wantUntouched() {
	m.t.Helper()
	got, err := m.exec(`ls /run/onejob
cat /var/lib/onejob/queue 2>/dev/null
systemctl show --property LoadState --value onejob-runner`)
	if want := "not-found\n"; err != nil || got != want {
		m.t.Errorf("staged scripts, queue and unit = %q, %v, want %q", got, err, want)
	}
	if strings.Contains(m.console.String(), "runner-began") {
		m.t.Error("the runner started")
	}
}

// hide returns a pattern for grep that matches the text, but not a command that
// contains the pattern.
func hide(text string) string { return "[" + text[:1] + "]" + text[1:] }

// longScript is a runner whose script does not fit into a held connection. Its
// first part already is a complete script.
var longScript = runner + strings.Repeat("# padding\n", 50_000)

// heldConn sends the first bytes that it gets, and holds back the rest until it
// is released.
type heldConn struct {
	net.Conn
	left     int
	released chan struct{}
	closed   chan struct{}
	close    func()
}

func (c *heldConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p[:min(c.left, len(p))])
	c.left -= n
	if err != nil || n == len(p) {
		return n, err
	}
	select {
	case <-c.released:
	case <-c.closed:
		return n, net.ErrClosed
	}
	rest, err := c.Conn.Write(p[n:])
	return n + rest, err
}

func (c *heldConn) Close() error {
	c.close()
	return c.Conn.Close()
}

// startHeld calls Start with longScript, and returns while the program on the
// machine waits for the rest of it. Closing release sends the rest.
func (m *machine) startHeld(ctx context.Context, p *Provider) (release chan struct{}, result chan error) {
	m.t.Helper()
	release, result = make(chan struct{}), make(chan error, 1)
	dial := p.dial
	p.dial = func(ctx context.Context, network, address string) (net.Conn, error) {
		conn, err := dial(ctx, network, address)
		if err != nil {
			return nil, err
		}
		closed := make(chan struct{})
		return &heldConn{
			Conn: conn, left: 100_000, released: release,
			closed: closed, close: sync.OnceFunc(func() { close(closed) }),
		}, nil
	}
	go func() {
		result <- p.Start(ctx, m.Machine, "old", jobs.Runner{Script: longScript})
	}()
	m.wait("the start of a script", func() error {
		_, err := m.exec(`[[ -n $(find /run/onejob -name 'script.*' -size +0) ]]`)
		return err
	})
	p.dial = dial
	if !m.running(p) {
		m.t.Fatal("the program does not run on the machine")
	}
	select {
	case err := <-result:
		m.t.Fatalf("Start returned before it was released: %v", err)
	default:
	}
	return release, result
}

// running reports whether a program that the provider sent still runs. Its token
// is one of the arguments.
func (m *machine) running(p *Provider) bool {
	m.t.Helper()
	return m.mustExec(`grep -l '`+hide(p.token)+`' /proc/[0-9]*/cmdline 2>/dev/null || true`) != ""
}

func (m *machine) waitEnded(p *Provider) {
	m.t.Helper()
	m.wait("the end of the program", func() error {
		if m.running(p) {
			return errors.New("still running")
		}
		return nil
	})
}

func TestMachine(t *testing.T) {
	t.Parallel()
	for _, exit := range []string{"0", "3"} {
		t.Run("runner exits with "+exit, func(t *testing.T) {
			m := boot(t, `set -e
cat # Hangs if it can read anything but the end.
[[ $HOME == /root && $(umask) == 0022 && $PWD == / ]]
until [[ -e /run/finish-setup ]]; do sleep 0.1; done
`)
			p := m.provider()
			m.wait("a login", func() error {
				_, err := p.run(t.Context(), m.Machine, "true", "")
				return err
			})
			m.wantCheck(p, compute.Status{}, nil)
			m.mustExec("touch /run/finish-setup")
			m.waitIdle(p)
			m.wantCheck(p, compute.Status{Ready: true}, nil)

			m.mustStart(p, "queue", `[[ $HOME == /root && $(umask) == 0022 && $PWD == / ]] || exit
`+runner+"exit "+exit+"\n")
			m.finishRunner()
		})
	}
}

func TestSetupFails(t *testing.T) {
	m := boot(t, "echo first; echo second >&2; exit 7")
	p := m.provider()
	var got error
	m.wait("an error", func() error {
		_, got = p.Check(t.Context(), m.Machine)
		if got == nil {
			return errors.New("no error")
		}
		return nil
	})
	const want = "ssh: the setup script failed with exit status 7, its output ended with: first | second"
	if got.Error() != want {
		t.Errorf("error = %q, want %q", got, want)
	}
	if err := m.start(p, "queue", runner); !errors.Is(err, exitSuperseded) {
		t.Errorf("Start: error = %v, want %v", err, exitSuperseded)
	}
	m.waitStopped()
}

func TestNote(t *testing.T) {
	t.Parallel()
	const write = `printf 'a\n b\n' >"$ONEJOB_NOTE"`
	longest := strings.Repeat("x", compute.MaxNote)
	for name, tt := range map[string]struct{ setup, want string }{
		"short":              {write, "a\n b\n"},
		"as long as allowed": {"printf " + longest + ` >"$ONEJOB_NOTE"`, longest},
		"too long":           {"printf " + longest + `x >"$ONEJOB_NOTE"`, ""},
		"no file":            {`mkdir "$ONEJOB_NOTE"`, ""},
		"cannot be read": {write + `
printf '#!/bin/bash\n/usr/bin/head "$@"\nexit 1\n' >/usr/local/bin/head
chmod +x /usr/local/bin/head`, ""},
	} {
		t.Run(name, func(t *testing.T) {
			m := boot(t, "set -e\n"+tt.setup+"\n")
			p := m.provider()
			m.waitIdle(p)
			// The setup left something, or no case here would prove anything.
			m.mustExec("[[ -e /var/lib/onejob/note ]]")
			m.wantCheck(p, compute.Status{Ready: true, Note: tt.want}, nil)
			m.mustStart(p, "queue", runner)
			m.wantCheck(p, compute.Status{Ready: true, Queue: "queue"}, nil)
			m.finishRunner()
		})
	}
}

// A setup whose exit status cannot be recorded looks like one that never ends, so
// the machine must power off without the record.
func TestSetupNotRecorded(t *testing.T) {
	t.Parallel()
	// Like a full disk, a directory in the place of a file makes writing it fail.
	for name, setup := range map[string]string{
		"success without a record": "mkdir /var/lib/onejob/setup.new",
		"failure without a record": "mkdir /var/lib/onejob/setup.new; exit 7",
		"failure without a lock":   "mkdir /var/lib/onejob/lock; exit 7",
	} {
		t.Run(name, func(t *testing.T) {
			m := boot(t, "set -e; echo setup-began >/dev/console; "+setup)
			m.waitConsole("setup-began")
			m.waitStopped()
		})
	}
}

// A Start that an earlier process sent arrives after the new process checked the
// machine. The pool deletes the machine, so the runner must not start.
func TestLateStart(t *testing.T) {
	m := boot(t, "")
	earlier, current := m.provider(), m.provider()
	m.waitIdle(earlier)

	release, result := m.startHeld(t.Context(), earlier)
	m.wantCheck(current, compute.Status{Ready: true}, nil)
	close(release)
	if err := <-result; !errors.Is(err, exitSuperseded) {
		t.Errorf("late Start: error = %v, want %v", err, exitSuperseded)
	}
	m.waitEnded(earlier)
	m.wantUntouched()

	// A Check that was delayed as well must not bring it back.
	m.wantCheck(earlier, compute.Status{}, exitSuperseded)
	if err := m.start(earlier, "old", runner); !errors.Is(err, exitSuperseded) {
		t.Errorf("Start after a late Check: error = %v, want %v", err, exitSuperseded)
	}
	m.wantUntouched()

	m.mustStart(current, "new", runner)
	m.wantCheck(m.provider(), compute.Status{Ready: true, Queue: "new"}, nil)
	m.finishRunner()
}

// wantHidden fails the test if anyone but root can find the script on the
// machine while its runner is active.
func (m *machine) wantHidden(secret string) {
	m.t.Helper()
	if got := m.mustExec(`grep -l '` + hide(secret) + `' /proc/[0-9]*/{cmdline,environ} 2>/dev/null || true`); got != "" {
		m.t.Errorf("processes with the script in their arguments or environment: %s", got)
	}
	if got := m.mustExec("journalctl --no-pager"); !strings.Contains(got, "onejob-runner") {
		m.t.Error("the journal does not mention the unit, so it proves nothing")
	} else if strings.Contains(got, secret) {
		m.t.Error("the script is in the journal")
	}
	if strings.Contains(m.console.String(), secret) {
		m.t.Error("the script is on the console")
	}
	got := m.mustExec(`grep -rl '` + hide(secret) + `' /run /var /etc /root /home /tmp 2>/dev/null || true`)
	if want := "/run/onejob/runner\n"; got != want {
		m.t.Errorf("files with the script = %q, want %q", got, want)
	}
	got = m.mustExec(`stat -c '%a %U %n' /run/onejob{,/*} /var/lib/onejob{,/*}`)
	want := `700 root /run/onejob
600 root /run/onejob/runner
700 root /var/lib/onejob
600 root /var/lib/onejob/booted
600 root /var/lib/onejob/claims
600 root /var/lib/onejob/lock
600 root /var/lib/onejob/queue
600 root /var/lib/onejob/setup
600 root /var/lib/onejob/setup.log
600 root /var/lib/onejob/setup.sh
`
	if got != want {
		m.t.Errorf("files:\n%s\nwant:\n%s", got, want)
	}
}

func TestRunningJob(t *testing.T) {
	const (
		secret = "SECRET-CREDENTIAL"
		queue  = "it's a/\"queue\" $HOME\n\n"
	)
	m := boot(t, "")
	p := m.provider()
	m.waitIdle(p)
	m.mustStart(p, queue, "credential="+secret+"\n"+runner)

	// The setup program can still power the machine off until it ends.
	m.wait("the end of the setup program", func() error {
		_, err := m.exec("systemctl is-active cloud-final")
		return err
	})
	m.wantHidden(secret)

	const invocation = "systemctl show --property InvocationID,ActiveState onejob-runner"
	before := m.mustExec(invocation)
	if err := m.start(p, "other", runner); !errors.Is(err, exitStarted) {
		t.Errorf("second Start: error = %v, want %v", err, exitStarted)
	}
	next := m.provider()
	m.wantCheck(next, compute.Status{Ready: true, Queue: queue}, nil)
	if err := m.start(next, "other", runner); !errors.Is(err, exitStarted) {
		t.Errorf("Start of the next process: error = %v, want %v", err, exitStarted)
	}
	if out, err := m.exec("systemctl restart onejob-runner"); err == nil {
		t.Errorf("the unit was restarted: %s", out)
	}
	if after := m.mustExec(invocation); after != before {
		t.Errorf("unit = %s, want %s", after, before)
	}
	m.wantCheck(p, compute.Status{Ready: true, Queue: queue}, nil)
	m.finishRunner()
}

func TestTruncatedScript(t *testing.T) {
	m := boot(t, "")
	p := m.provider()
	m.waitIdle(p)

	ctx, cancel := context.WithCancel(t.Context())
	_, result := m.startHeld(ctx, p)
	cancel() // This closes the connection.
	if err := <-result; !errors.Is(err, context.Canceled) {
		t.Errorf("error = %v, want %v", err, context.Canceled)
	}
	m.waitEnded(p)
	m.wantUntouched()
	m.wantCheck(p, compute.Status{Ready: true}, nil)
}

// startHeldUnit calls Start on a machine with the setup script holdUnit. It
// returns when the unit exists and the queue is not recorded yet.
func (m *machine) startHeldUnit(ctx context.Context, p *Provider) (result chan error) {
	m.t.Helper()
	result = make(chan error, 1)
	go func() {
		result <- p.Start(ctx, m.Machine, "queue", jobs.Runner{Script: runner})
	}()
	m.wait("the unit", func() error {
		_, err := m.exec("[[ -e /run/held ]]")
		return err
	})
	if got := m.mustExec("systemctl is-active onejob-runner; ls /var/lib/onejob"); !strings.HasPrefix(got, "active\n") ||
		strings.Contains(got, "queue") {
		m.t.Errorf("unit and state = %q, want an active unit and no queue", got)
	}
	return result
}

// blocked returns an error unless a program that the provider sent waits for the
// lock at this moment.
func (m *machine) blocked(p *Provider) error {
	_, err := m.exec(`for parent in $(cat /proc/[0-9]*/stat 2>/dev/null |
  awk '$2 == "(flock)" && $3 == "S" { print $4 }'); do
  ! grep -q '` + p.token + `' "/proc/$parent/cmdline" || exit 0
done
exit 1`)
	return err
}

// A Check during the Start must wait for the queue. Without it, the machine looks
// idle and the pool deletes it, although its runner is about to start.
func TestConnectionLostAfterStart(t *testing.T) {
	m := boot(t, holdUnit)
	p := m.provider()
	m.waitIdle(p)

	ctx, cancel := context.WithCancel(t.Context())
	result := m.startHeldUnit(ctx, p)
	cancel()
	if err := <-result; !errors.Is(err, context.Canceled) {
		t.Errorf("error = %v, want %v", err, context.Canceled)
	}

	next := m.provider()
	var status compute.Status
	checked := make(chan error, 1)
	go func() {
		var err error
		status, err = next.Check(t.Context(), m.Machine)
		checked <- err
	}()
	m.wait("a Check that waits for the lock", func() error {
		select {
		case err := <-checked:
			t.Fatalf("Check = %+v, %v, before the queue was recorded", status, err)
		default:
		}
		return m.blocked(next)
	})
	m.mustExec("touch /run/release")
	if err := <-checked; err != nil || status != (compute.Status{Ready: true, Queue: "queue"}) {
		t.Errorf("Check = %+v, %v, want the queue", status, err)
	}
	m.waitConsole("runner-began")
	m.finishRunner()
}

func TestKilledBeforeRecord(t *testing.T) {
	m := boot(t, holdUnit)
	p := m.provider()
	m.waitIdle(p)

	result := m.startHeldUnit(t.Context(), p)
	m.mustExec("kill -KILL $(</run/held)")
	if err := <-result; err == nil {
		t.Error("no error")
	}
	m.waitStopped()
	if strings.Contains(m.console.String(), "runner-began") {
		t.Error("the runner started without a record of its queue")
	}
}

// reset restarts the machine without a shutdown.
func (m *machine) reset() {
	m.t.Helper()
	out, err := exec.Command("docker", "restart", "--time", "0", m.Name).CombinedOutput()
	if err != nil {
		m.t.Fatalf("%v: %s", err, out)
	}
}

// Nothing else powers these machines off, so stopping proves that the boot
// program noticed the reboot.
func TestReboot(t *testing.T) {
	t.Parallel()
	t.Run("during setup", func(t *testing.T) {
		// Without an IPv4 source, the firewall has an empty set.
		m := bootWith(t, []netip.Prefix{netip.MustParsePrefix("2001:db8::/32")},
			"nft list set inet onejob sources6 >/dev/console; sleep infinity", "")
		m.waitConsole("elements = { 2001:db8::/32 }")
		m.reset()
		m.waitStopped()
	})

	t.Run("with a runner", func(t *testing.T) {
		m := boot(t, "")
		p := m.provider()
		m.waitIdle(p)
		m.mustStart(p, "queue", runner)
		m.reset()
		m.waitStopped()
	})
}

// A disk template can be made from a machine that had a job. Every machine with such a disk
// must be refused, whatever is left on it, and the operator must see why.
func TestUsedDisk(t *testing.T) {
	t.Parallel()
	// What a machine with a job leaves. Each of these files would make it look ready.
	const leftovers = `mkdir -m 700 /var/lib/onejob
cd /var/lib/onejob
printf 0 >setup
printf octo/other >queue
printf TOKEN >claims
printf note >note
touch lock .hidden
`
	for name, prepare := range map[string]string{
		"of an older version":     leftovers + ": >booted",
		"of another machine":      leftovers + "printf onejob-other >booted",
		"interrupted first boot":  "mkdir /var/lib/onejob",
		"refused and interrupted": leftovers + "printf onejob-other >booted; printf 1 >setup; rm queue",
		"without the directory":   "touch /etc/ssh/sshd_config.d/00-onejob.conf",
	} {
		t.Run(name, func(t *testing.T) {
			m := bootWith(t, everyone, "echo setup-began >/dev/console", prepare)
			p := m.provider()
			m.waitRefused(p)
			if err := m.start(p, "queue", runner); !errors.Is(err, exitSuperseded) {
				t.Errorf("Start: error = %v, want %v", err, exitSuperseded)
			}
			m.wantUntouched()
			if got, want := m.mustExec("cat /var/lib/onejob/{booted,setup}; ls -A /var/lib/onejob"),
				m.Name+"1booted\nlock\nsetup\nsetup.log\nsetup.sh\n"; got != want {
				t.Errorf("state = %q, want %q", got, want)
			}
			m.mustExec("nft list table inet onejob")
			m.waitStopped()
			if strings.Contains(m.console.String(), "setup-began") {
				t.Error("the setup script ran")
			}
		})
	}

	// The new name is what makes the next boot power off without a reason. So it must not
	// be there before the disk is clean and the failure is recorded.
	t.Run("interrupted refusal", func(t *testing.T) {
		m := bootWith(t, everyone, "", leftovers+`printf onejob-other >booted
cat >/usr/local/bin/mv <<'END'
#!/bin/bash
[[ ${!#} != setup ]] || { echo "booted=$(<booted) $(ls -Am)" >/dev/console; exit 1; }
exec /usr/bin/mv "$@"
END
chmod +x /usr/local/bin/mv`)
		m.waitStopped()
		if want := "booted=onejob-other booted, setup.log, setup.new"; !strings.Contains(m.console.String(), want) {
			t.Errorf("the state before the record is not %q", want)
		}
	})

	// Cloud-init does not run the setup program a second time, so only the boot program
	// can power it off now.
	t.Run("reboot", func(t *testing.T) {
		// The container runs this again after the reset, which would end it.
		m := bootWith(t, everyone, "", "if [[ ! -e /var/lib/onejob ]]; then\n"+leftovers+": >booted\nfi")
		m.waitRefused(m.provider())
		m.wait("the setup program", func() error {
			_, err := m.exec("pgrep -fx 'sleep 30'")
			return err
		})
		m.reset()
		m.waitStopped()
	})
}

// waitRefused waits until a Check says that the disk was used. Until then the machine must
// not look ready.
func (m *machine) waitRefused(p *Provider) {
	m.t.Helper()
	const want = "ssh: the setup script failed with exit status 1, its output ended with: " +
		"this disk was used by another machine of onejob"
	m.wait("the reason", func() error {
		status, err := p.Check(m.t.Context(), m.Machine)
		switch {
		case err == nil && !status.Ready:
			return errors.New("not checked yet")
		case err == nil || !strings.HasPrefix(err.Error(), want) ||
			!strings.Contains(err.Error(), "make the disk template from a new machine"):
			m.t.Fatalf("Check = %+v, %v, want the error %q", status, err, want)
		}
		return nil
	})
}
