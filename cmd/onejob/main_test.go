package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	gossh "golang.org/x/crypto/ssh"
)

const childVariable = "ONEJOB_TEST_CHILD"

// TestMain makes the test binary behave like onejob in a child process.
func TestMain(m *testing.M) {
	if os.Getenv(childVariable) != "" {
		main()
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
	return filepath.Join(dir, name)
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
	stderr *os.File
	log    *bufio.Reader
}

func startChild(t *testing.T, p *proxy, args ...string) *child {
	t.Helper()
	stderr, end, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	cmd := exec.CommandContext(ctx, os.Args[0], args...)
	cmd.Env = []string{childVariable + "=1", "HTTPS_PROXY=" + p.URL} // The child must reach nothing else.
	cmd.Stderr = end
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
	return &child{t, cmd, stderr, bufio.NewReader(stderr)}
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

	// The lock is free after every kind of end.
	first.signal(syscall.SIGKILL)
	_ = first.cmd.Wait()
	third := startChild(t, newProxy(t, false), "run", "--config", path)
	third.waitFor("onejob has started")
	third.signal(syscall.SIGTERM)
	third.wantExit(exitOK)
}
