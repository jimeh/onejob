package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"io/fs"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	gossh "golang.org/x/crypto/ssh"

	"github.com/jimeh/onejob/internal/status"
)

// childVariable says how a child process behaves.
const childVariable = "ONEJOB_TEST_CHILD"

const (
	asUsual = "as usual"
	// holdsAtEnd is a child that logs holdsText once its command has ended, and only exits
	// after its stdin was closed.
	holdsAtEnd = "holds at the end"
	holdsText  = "the command has ended"
)

// TestMain makes the test binary behave like onejob in a child process.
func TestMain(m *testing.M) {
	switch os.Getenv(childVariable) {
	case asUsual:
		main()
	case holdsAtEnd:
		code := execute(os.Args[1:], os.Stdout, os.Stderr)
		_, _ = io.WriteString(os.Stderr, holdsText+"\n")
		_, _ = io.Copy(io.Discard, os.Stdin)
		os.Exit(code)
	}
	os.Exit(m.Run())
}

var testKeys = sync.OnceValues(func() (sshKey, appKey []byte) {
	_, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		panic(err)
	}
	block, err := gossh.MarshalPrivateKey(key, "")
	if err != nil {
		panic(err)
	}
	app, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		panic(err)
	}
	return pem.EncodeToMemory(block), pem.EncodeToMemory(&pem.Block{
		Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(app),
	})
})

// example returns the path of an example in a directory of its own, together with
// new secrets.
func example(t *testing.T, name string) string {
	t.Helper()
	config, err := os.ReadFile(filepath.Join("../../docs/examples", name))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	sshKey, appKey := testKeys()
	for name, content := range map[string][]byte{
		name: config, "ssh_key": sshKey, "github.pem": appKey, "krystal_token": []byte("invented\n"),
	} {
		if err := os.WriteFile(filepath.Join(dir, name), content, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	path := filepath.Join(dir, name)
	t.Cleanup(func() { wantNoSocket(t, path) })
	return path
}

func socketDirectory(t *testing.T, config string) string {
	t.Helper()
	socket, err := status.SocketPath(config)
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Dir(socket)
}

// wantNoSocket checks that nothing is left in /tmp, and removes it otherwise.
func wantNoSocket(t *testing.T, config string) {
	t.Helper()
	dir := socketDirectory(t, config)
	if _, err := os.Lstat(dir); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("%s is left, or the error %v", dir, err)
		_ = os.RemoveAll(dir)
	}
}

func TestUsage(t *testing.T) {
	for args, want := range map[string]struct {
		code int
		text string // on stderr, or on stdout if the code is 0
	}{
		"help":                              {exitOK, "Usage:"},
		"-h":                                {exitOK, "Usage:"},
		"--help":                            {exitOK, "Usage:"},
		"run -h":                            {exitOK, "Usage:"},
		"check --help":                      {exitOK, "Usage:"},
		"version":                           {exitOK, " " + runtime.GOOS + "/" + runtime.GOARCH + " "},
		"--version":                         {exitOK, " " + runtime.GOOS + "/" + runtime.GOARCH + " "},
		"version now":                       {exitUsage, `unexpected argument "now"`},
		"":                                  {exitUsage, "the command is missing"},
		"start":                             {exitUsage, `unknown command "start"`},
		"run":                               {exitUsage, "--config is missing"},
		"check --config":                    {exitUsage, "config"},
		"check onejob.yaml":                 {exitUsage, `unexpected argument "onejob.yaml"`},
		"run --config a.yaml b":             {exitUsage, `unexpected argument "b"`},
		"run --configs a.yaml":              {exitUsage, "configs"},
		"check --config /nowhere/a.yaml":    {exitFailed, "onejob: /nowhere/a.yaml: the file does not exist"},
		"run --config /nowhere/a.yaml":      {exitFailed, "onejob: /nowhere/a.yaml: the file does not exist"},
		"run --config=/nowhere/onejob.toml": {exitFailed, "onejob: /nowhere/onejob.toml: the file does not exist"},
		"status":                            {exitUsage, "--config is missing"},
		"status --json":                     {exitUsage, "--config is missing"},
		"status --config a.yaml b":          {exitUsage, `unexpected argument "b"`},
		"check --config a.yaml --json":      {exitUsage, "json"},
		"template-script":                   {exitUsage, "--config is missing"},
		"template-script --config a.yaml --runner-set linux":        {exitUsage, "--jobs is missing"},
		"template-script --config a.yaml --jobs personal":           {exitUsage, "--runner-set is missing"},
		"template-script --config a.yaml --jobs a --runner-set b c": {exitUsage, `unexpected argument "c"`},
		"check --config a.yaml --jobs personal":                     {exitUsage, "jobs"},
		"status --config /nowhere/a.yaml": {
			exitFailed, "onejob: " + status.ErrNotRunning.Error() + "\nonejob: /nowhere/a.yaml: the file does not exist\n",
		},
	} {
		t.Run(args, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := execute(strings.Fields(args), &stdout, &stderr)
			used, unused := &stderr, &stdout
			if want.code == exitOK {
				used, unused = &stdout, &stderr
			}
			if code != want.code || !strings.Contains(used.String(), want.text) || unused.Len() > 0 {
				t.Errorf("exit code %d, stdout = %q, stderr = %q", code, &stdout, &stderr)
			}
		})
	}
}

// files returns the mode and the content of each file in a directory.
func files(t *testing.T, dir string) map[string]string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	found := map[string]string{}
	for _, entry := range entries {
		info, err := entry.Info()
		if err != nil {
			t.Fatal(err)
		}
		content, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			t.Fatal(err)
		}
		found[entry.Name()] = info.Mode().String() + " " + string(content)
	}
	return found
}

func TestCheck(t *testing.T) {
	check := func(path string) (code int, stdout, stderr string) {
		var out, err bytes.Buffer
		code = execute([]string{"check", "--config", path}, &out, &err)
		return code, out.String(), err.String()
	}

	for _, name := range []string{"onejob.yaml", "onejob.toml"} {
		t.Run(name, func(t *testing.T) {
			path := example(t, name)
			before := files(t, filepath.Dir(path))
			code, stdout, stderr := check(path)
			if want := path + " is valid. This did not test the credentials or any connection.\n"; code != exitOK ||
				stdout != want || stderr != "" {
				t.Errorf("exit code %d, stdout = %q, stderr = %q, want %q", code, stdout, stderr, want)
			}
			if after := files(t, filepath.Dir(path)); len(before) != 4 || !maps.Equal(after, before) {
				t.Errorf("files = %q, want them unchanged: %q", after, before)
			}
		})
	}

	t.Run("a mode that is too open", func(t *testing.T) {
		path := example(t, "onejob.yaml")
		if err := os.Chmod(filepath.Join(filepath.Dir(path), "krystal_token"), 0o644); err != nil {
			t.Fatal(err)
		}
		code, stdout, stderr := check(path)
		if code != exitOK || stdout == "" || !strings.HasPrefix(stderr, "onejob: warning: ") ||
			!strings.Contains(stderr, "krystal_token") {
			t.Errorf("exit code %d, stdout = %q, stderr = %q", code, stdout, stderr)
		}
	})

	t.Run("several problems", func(t *testing.T) {
		path := example(t, "onejob.yaml")
		if err := os.WriteFile(path, []byte("ssh: {}\ncompute: {}\njobs: {}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		code, stdout, stderr := check(path)
		if code != exitFailed || stdout != "" || strings.Count(stderr, "\n") != 3 ||
			strings.Count(stderr, "onejob: ") != 3 {
			t.Errorf("exit code %d, stdout = %q, stderr = %q, want 3 lines", code, stdout, stderr)
		}
	})

	t.Run("a problem that only a part finds", func(t *testing.T) {
		path := example(t, "onejob.yaml")
		config, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		changed := bytes.Replace(config, []byte("max_idle: 4h"), []byte("max_idle: 13h"), 1)
		if err := os.WriteFile(path, changed, 0o600); err != nil {
			t.Fatal(err)
		}
		if code, _, stderr := check(path); code != exitFailed || !strings.Contains(stderr, "max idle") {
			t.Errorf("exit code %d, stderr = %q", code, stderr)
		}
	})
}

func TestTemplateScript(t *testing.T) {
	path := example(t, "onejob.yaml")
	config, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// Runner sets of two providers can have the same name.
	config = append(config, `  work:
    github:
      client_id: Iv1.other
      private_key_file: github.pem
      organization: octo
    runner_sets:
      linux:
        image: registry.example/runner:1
        targets: [{ compute: london, variant: small }]
`...)
	if err := os.WriteFile(path, config, 0o600); err != nil {
		t.Fatal(err)
	}
	before := files(t, filepath.Dir(path))
	printScript := func(provider, runnerSet string) (code int, stdout, stderr string) {
		var out, err bytes.Buffer
		code = execute([]string{
			"template-script", "--config", path, "--jobs", provider, "--runner-set", runnerSet,
		}, &out, &err)
		return code, out.String(), err.String()
	}

	const usual, other = "ghcr.io/jimeh/onejob-actions-runner:latest", "registry.example/runner:1"
	sshKey, appKey := testKeys()
	secret := regexp.MustCompile(`invented|Iv1|octo|org_example|london|203\.0\.113|PRIVATE KEY|` +
		strings.Split(string(sshKey), "\n")[1][:40] + "|" + regexp.QuoteMeta(strings.Split(string(appKey), "\n")[1]))
	for _, tt := range []struct{ provider, runnerSet, image, not string }{
		{"personal", "linux", usual, other},
		{"personal", "linux-large", usual, other}, // It names no image.
		{"work", "linux", other, usual},
	} {
		code, stdout, stderr := printScript(tt.provider, tt.runnerSet)
		if code != exitOK || stderr != "" || !strings.Contains(stdout, tt.image) || strings.Contains(stdout, tt.not) {
			t.Errorf("%s of %s: exit code %d, stderr = %q, want the image %q in the script:\n%s",
				tt.runnerSet, tt.provider, code, stderr, tt.image, stdout)
		}
		if found := secret.FindString(stdout); found != "" {
			t.Errorf("%s of %s: the script has %q", tt.runnerSet, tt.provider, found)
		}
		bash := exec.Command("bash", "-n")
		bash.Stdin = strings.NewReader(stdout)
		if out, err := bash.CombinedOutput(); err != nil {
			t.Errorf("%s of %s: %v\n%s", tt.runnerSet, tt.provider, err, out)
		}
	}

	for _, tt := range []struct{ provider, runnerSet, want string }{
		{"home", "linux", `the config has no jobs provider "home"`},
		{"work", "linux-large", `the jobs provider "work" has no runner set "linux-large"`},
	} {
		if code, stdout, stderr := printScript(tt.provider, tt.runnerSet); code != exitFailed || stdout != "" ||
			stderr != "onejob: "+tt.want+"\n" {
			t.Errorf("exit code %d, stdout = %q, stderr = %q, want %q", code, stdout, stderr, tt.want)
		}
	}
	if after := files(t, filepath.Dir(path)); !maps.Equal(after, before) {
		t.Errorf("files = %q, want them unchanged: %q", after, before)
	}

	// A warning must not get into the script.
	if err := os.Chmod(filepath.Join(filepath.Dir(path), "krystal_token"), 0o644); err != nil {
		t.Fatal(err)
	}
	if code, stdout, stderr := printScript("work", "linux"); code != exitOK || strings.Contains(stdout, "onejob: warning") ||
		!strings.HasPrefix(stderr, "onejob: warning: ") {
		t.Errorf("with a warning: exit code %d, stdout = %q, stderr = %q", code, stdout, stderr)
	}
}

// proxy stands between a child and the internet. It refuses every connection, once
// release is closed.
type proxy struct {
	*httptest.Server
	requests atomic.Int32
	reached  chan struct{} // closed after the first request
	release  chan struct{}
}

func newProxy(t *testing.T, held bool) *proxy {
	t.Helper()
	p := &proxy{reached: make(chan struct{}), release: make(chan struct{})}
	if !held {
		close(p.release)
	}
	p.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if p.requests.Add(1) == 1 {
			close(p.reached)
		}
		select {
		case <-p.release:
		case <-r.Context().Done(): // The child is gone.
		}
		w.WriteHeader(http.StatusBadGateway)
	}))
	t.Cleanup(p.Close)
	return p
}

// child is a process that behaves like onejob.
type child struct {
	t      *testing.T
	cmd    *exec.Cmd
	stdin  io.Closer
	stderr *os.File
	log    *bufio.Reader
}

func startChild(t *testing.T, p *proxy, args ...string) *child {
	t.Helper()
	return startChildThat(t, asUsual, p, args...)
}

func startChildThat(t *testing.T, behaves string, p *proxy, args ...string) *child {
	t.Helper()
	stderr, end, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	cmd := exec.CommandContext(ctx, os.Args[0], args...)
	cmd.Env = []string{childVariable + "=" + behaves, "HTTPS_PROXY=" + p.URL} // The child must reach nothing else.
	cmd.Stderr = end
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cancel()
		_ = cmd.Wait() // It has ended already, unless the test failed.
		_ = stderr.Close()
	})
	if err := end.Close(); err != nil {
		t.Fatal(err)
	}
	return &child{t, cmd, stdin, stderr, bufio.NewReader(stderr)}
}

// waitFor reads the log up to a line that has one of the texts, and returns that text.
func (c *child) waitFor(texts ...string) string {
	c.t.Helper()
	for {
		line, err := c.log.ReadString('\n')
		for _, text := range texts {
			if strings.Contains(line, text) {
				return text
			}
		}
		if err != nil {
			c.t.Fatalf("the log ended without any of %q", texts)
		}
	}
}

func (c *child) signal(signals ...syscall.Signal) {
	c.t.Helper()
	for _, s := range signals {
		if err := c.cmd.Process.Signal(s); err != nil {
			c.t.Fatal(err)
		}
	}
}

func (c *child) wantExit(code int) {
	c.t.Helper()
	_ = c.cmd.Wait() // The state has the exit code.
	if got := c.cmd.ProcessState; got.ExitCode() != code {
		c.t.Errorf("the process ended with %s, want exit status %d", got, code)
	}
}

func TestSignals(t *testing.T) {
	for _, end := range []syscall.Signal{syscall.SIGTERM, syscall.SIGINT} {
		t.Run(end.String(), func(t *testing.T) {
			t.Parallel()
			c := startChild(t, newProxy(t, false), "run", "--config", example(t, "onejob.yaml"))
			c.waitFor("onejob has started")
			c.signal(end)
			c.waitFor("stopping")
			c.wantExit(exitOK)
		})
	}

	t.Run("SIGHUP reads the config again", func(t *testing.T) {
		t.Parallel()
		path := example(t, "onejob.yaml")
		usual, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		c := startChild(t, newProxy(t, false), "run", "--config", path)
		c.waitFor("onejob has started")
		for _, tt := range []struct{ old, new, want string }{
			{"max: 8", "max: eight", `compute.london.max`}, // the problem
			{"max: 8", "max: 9", `msg="the new config is in use" changed=compute.london.max`},
			{"", "", `msg="the new config is in use" changed=compute.london.max`},
			{"", "", "nothing changed"},
		} {
			content := bytes.Replace(usual, []byte(tt.old), []byte(tt.new), 1)
			if err := os.WriteFile(path, content, 0o600); err != nil {
				t.Fatal(err)
			}
			c.signal(syscall.SIGHUP)
			c.waitFor(tt.want)
		}
		c.signal(syscall.SIGTERM)
		c.waitFor("stopping")
		c.wantExit(exitOK)
	})

	t.Run("repeated while a call is in progress", func(t *testing.T) {
		t.Parallel()
		p := newProxy(t, true)
		c := startChild(t, p, "run", "--config", example(t, "onejob.yaml"))
		<-p.reached
		c.signal(syscall.SIGTERM)
		c.waitFor("stopping")
		c.signal(syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
		close(p.release)
		c.waitFor("onejob has stopped")
		c.wantExit(exitOK)
	})

	// A signal that comes so late must not change the exit status.
	t.Run("after the command has ended", func(t *testing.T) {
		t.Parallel()
		c := startChildThat(t, holdsAtEnd, newProxy(t, false), "run", "--config", example(t, "onejob.yaml"))
		c.waitFor("onejob has started")
		c.signal(syscall.SIGTERM)
		c.waitFor(holdsText)
		c.signal(syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
		_ = c.stdin.Close() // It fails if the child is gone, and then the exit status is wrong too.
		c.wantExit(exitOK)
	})

	t.Run("nobody reads the log", func(t *testing.T) {
		t.Parallel()
		c := startChild(t, newProxy(t, false), "run", "--config", example(t, "onejob.yaml"))
		c.waitFor("onejob has started")
		if err := c.stderr.Close(); err != nil {
			t.Fatal(err)
		}
		c.signal(syscall.SIGTERM) // It logs that it is stopping.
		c.wantExit(exitOK)
	})
}

// ask runs the status command in this process.
func ask(config string, more ...string) (code int, stdout, stderr string) {
	var out, err bytes.Buffer
	code = execute(append([]string{"status", "--config", config}, more...), &out, &err)
	return code, out.String(), err.String()
}

func wantStatus(t *testing.T, config, when, want string) {
	t.Helper()
	if code, stdout, stderr := ask(config); code != exitOK || !strings.HasPrefix(stdout, want) || stderr != "" {
		t.Errorf("%s: exit code %d, stdout = %q, stderr = %q, want %q", when, code, stdout, stderr, want)
	}
}

func wantNotRunning(t *testing.T, config, when string) {
	t.Helper()
	want := "onejob: " + status.ErrNotRunning.Error() + "\n"
	for _, flags := range [][]string{nil, {"--json"}} {
		if code, stdout, stderr := ask(config, flags...); code != exitFailed || stdout != "" || stderr != want {
			t.Errorf("%s: exit code %d, stdout = %q, stderr = %q, want %q", when, code, stdout, stderr, want)
		}
	}
}

func TestStatus(t *testing.T) {
	path, other := example(t, "onejob.yaml"), example(t, "onejob.toml")
	wantNotRunning(t, path, "before the start")
	p := newProxy(t, true)
	c := startChild(t, p, "run", "--config", path)
	c.waitFor("onejob has started")
	wantStatus(t, path, "right after the start", "onejob is running since ")
	wantNotRunning(t, other, "the other config")

	code, stdout, stderr := ask(path, "--json")
	var s status.Status
	if err := json.Unmarshal([]byte(stdout), &s); err != nil || code != exitOK || stderr != "" ||
		s.Format != status.Format || len(s.Compute) == 0 || s.Compute[0].Name != "london" {
		t.Errorf("exit code %d, error = %v, stdout = %s, stderr = %q", code, err, stdout, stderr)
	}

	// Another installation does not get in the way.
	second := startChild(t, newProxy(t, false), "run", "--config", other)
	second.waitFor("onejob has started")
	wantStatus(t, other, "the other config", "onejob is running since ")
	second.signal(syscall.SIGTERM)
	second.wantExit(exitOK)
	wantNotRunning(t, other, "after the other one has ended")

	// This is when it is needed most.
	if err := os.WriteFile(path, []byte("canary"), 0o600); err != nil {
		t.Fatal(err)
	}
	c.signal(syscall.SIGHUP)
	c.waitFor("the new config is not used")
	time.Sleep(time.Second) // The daemon gives the same answer for that long, and it is another process.
	if code, stdout, _ := ask(path); code != exitOK || !strings.Contains(stdout, ", config refused ") ||
		strings.Contains(stdout, "canary") {
		t.Errorf("with a config that is not valid: exit code %d, stdout = %q", code, stdout)
	}
	if err := os.Chmod(path, 0); err != nil {
		t.Fatal(err)
	}
	wantStatus(t, path, "with a config that cannot be read", "onejob is running since ")

	<-p.reached
	c.signal(syscall.SIGTERM)
	c.waitFor("stopping")
	time.Sleep(time.Second) // See above.
	wantStatus(t, path, "while a call is in progress", "onejob is stopping since ")
	close(p.release)
	c.wantExit(exitOK)
	wantNotRunning(t, path, "after the end")
}

// freeAddresses returns loopback addresses that nobody listens on.
func freeAddresses(t *testing.T, n int) []string {
	t.Helper()
	var addresses []string
	for range n {
		l, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = l.Close() }() // At the end, so that they differ.
		addresses = append(addresses, l.Addr().String())
	}
	return addresses
}

func TestHealthCheck(t *testing.T) {
	path := example(t, "onejob.yaml")
	usual, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	listenOn := func(address string) {
		t.Helper()
		config := append([]byte("health:\n  address: "+address+"\n"), usual...)
		if err := os.WriteFile(path, config, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	client := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	get := func(address string) (string, error) {
		answer, err := client.Get("http://" + address + "/livez")
		if err != nil {
			return "", err
		}
		defer func() { _ = answer.Body.Close() }()
		body, err := io.ReadAll(answer.Body)
		return answer.Status + " " + string(body), err
	}
	want := func(address, when string) {
		t.Helper()
		if got, err := get(address); err != nil || got != "200 OK ok\n" {
			t.Fatalf("%s: answer = %q, error = %v", when, got, err)
		}
	}
	addresses := freeAddresses(t, 2)
	listenOn(addresses[0])
	c := startChild(t, newProxy(t, false), "run", "--config", path)
	c.waitFor("onejob has started")
	want(addresses[0], "after the start")

	listenOn(addresses[1])
	c.signal(syscall.SIGHUP)
	c.waitFor("address=" + addresses[1])
	want(addresses[1], "after the reload")
	if got, err := get(addresses[0]); err == nil {
		t.Errorf("the old address still answers with %q", got)
	}
	c.signal(syscall.SIGTERM)
	c.wantExit(exitOK)
}

func TestSecondProcess(t *testing.T) {
	path := example(t, "onejob.yaml")
	first := startChild(t, newProxy(t, false), "run", "--config", path)
	first.waitFor("onejob has started")

	p := newProxy(t, false)
	second := startChild(t, p, "run", "--config", path)
	second.waitFor("onejob: another onejob process")
	second.wantExit(exitFailed)
	if got := p.requests.Load(); got != 0 {
		t.Errorf("the second process sent %d requests, want none", got)
	}
	if code := execute([]string{"check", "--config", path}, io.Discard, io.Discard); code != exitOK {
		t.Errorf("exit code %d of check meanwhile, want 0", code)
	}
	wantStatus(t, path, "after the second one", "onejob is running since ")

	// The lock is free after every kind of end.
	first.signal(syscall.SIGKILL)
	_ = first.cmd.Wait()
	if _, err := os.Lstat(socketDirectory(t, path)); err != nil {
		t.Errorf("error = %v, want what the killed process has left", err)
	}
	wantNotRunning(t, path, "after the first one was killed")
	third := startChild(t, newProxy(t, false), "run", "--config", path)
	third.waitFor("onejob has started")
	wantStatus(t, path, "with the third one", "onejob is running since ")
	third.signal(syscall.SIGTERM)
	third.wantExit(exitOK)
}
