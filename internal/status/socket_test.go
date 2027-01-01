package status

import (
	"errors"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// socket returns a path for a socket whose directory does not exist yet.
func socket(t *testing.T) string {
	t.Helper()
	return filepath.Join(t.TempDir(), "s", "status.sock")
}

func listen(t *testing.T, path string) net.Listener {
	t.Helper()
	l, err := Listen(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	return l
}

func wantMode(t *testing.T, path string, want fs.FileMode) {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode() != want {
		t.Errorf("the mode of %s is %s, want %s", path, info.Mode(), want)
	}
}

func TestSocketPath(t *testing.T) {
	path := func(config string) string {
		t.Helper()
		path, err := SocketPath(config)
		if err != nil {
			t.Fatal(err)
		}
		return path
	}
	t.Chdir(t.TempDir())
	here, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	same := path(filepath.Join(here, "onejob.yaml"))
	for _, config := range []string{"onejob.yaml", "./a/../onejob.yaml", here + "//onejob.yaml"} {
		if got := path(config); got != same {
			t.Errorf("SocketPath(%q) = %s, want %s", config, got, same)
		}
	}
	if other := path("other.yaml"); other == same || len(other) != len(same) {
		t.Errorf("the socket of another config is %s, and that of this one %s", other, same)
	}
	// A socket of macOS has the shortest limit.
	if len(same) > 103-10 || !strings.HasPrefix(same, "/tmp/onejob-") {
		t.Errorf("SocketPath = %s", same)
	}
}

func TestListen(t *testing.T) {
	path := socket(t)
	dir := filepath.Dir(path)
	l := listen(t, path)
	wantMode(t, dir, fs.ModeDir|0o700)
	wantMode(t, path, fs.ModeSocket|0o600)

	if second, err := Listen(path); err == nil || !strings.Contains(err.Error(), "another process answers") {
		t.Errorf("a second listener = %v, error = %v, want one about another process", second, err)
	}
	c, err := net.Dial("unix", path)
	if err != nil {
		t.Fatalf("the first listener is gone: %v", err)
	}
	_ = c.Close()

	for range 2 { // The HTTP server can close it twice.
		_ = l.Close()
	}
	if _, err := os.Lstat(dir); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("error = %v, want that nothing is left", err)
	}
	listen(t, path)
}

func TestListenAfterCrash(t *testing.T) {
	path := socket(t)
	if err := os.Mkdir(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	old, err := net.ListenUnix("unix", &net.UnixAddr{Name: path})
	if err != nil {
		t.Fatal(err)
	}
	old.SetUnlinkOnClose(false)
	_ = old.Close()

	listen(t, path)
	wantMode(t, filepath.Dir(path), fs.ModeDir|0o700)
	c, err := net.Dial("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	_ = c.Close()
}

// Anyone can make something in /tmp.
func TestListenLeavesOthersAlone(t *testing.T) {
	for name, prepare := range map[string]func(dir string) (victim string, err error){
		"a link to a directory": func(dir string) (string, error) {
			victim := dir + "-victim"
			return victim, errors.Join(os.Mkdir(victim, 0o755), os.Symlink(victim, dir))
		},
		"a file as the directory": func(dir string) (string, error) { return dir, os.WriteFile(dir, nil, 0o644) },
		"a file as the socket": func(dir string) (string, error) {
			victim := filepath.Join(dir, "status.sock")
			return victim, errors.Join(os.Mkdir(dir, 0o700), os.WriteFile(victim, nil, 0o644))
		},
	} {
		t.Run(name, func(t *testing.T) {
			path := socket(t)
			victim, err := prepare(filepath.Dir(path))
			if err != nil {
				t.Fatal(err)
			}
			before, err := os.Lstat(victim)
			if err != nil {
				t.Fatal(err)
			}
			if l, err := Listen(path); err == nil {
				_ = l.Close()
				t.Error("it listens anyway")
			}
			after, err := os.Lstat(victim)
			if err != nil || !os.SameFile(before, after) || before.Mode() != after.Mode() {
				t.Errorf("error = %v, %v became %v", err, before, after)
			}
		})
	}
}

// A process that ends removes the directory that the next one may be about to lock.
func TestListenInTurns(t *testing.T) {
	path := socket(t)
	var holders, turns atomic.Int32
	var all sync.WaitGroup
	for range 8 {
		all.Go(func() {
			for turns.Load() < 200 && !t.Failed() {
				l, err := Listen(path)
				if err != nil {
					if !strings.Contains(err.Error(), "another process answers") &&
						!strings.Contains(err.Error(), "replaced again and again") {
						t.Error(err)
					}
					continue
				}
				if n := holders.Add(1); n != 1 {
					t.Errorf("%d listeners at the same time", n)
				}
				if c, err := net.Dial("unix", path); err != nil {
					t.Errorf("nobody can reach the listener: %v", err)
				} else {
					_ = c.Close()
				}
				holders.Add(-1)
				_ = l.Close()
				turns.Add(1)
			}
		})
	}
	all.Wait()
}

// serve answers requests on a new socket.
func serve(t *testing.T, h http.HandlerFunc) string {
	t.Helper()
	path := socket(t)
	s := &http.Server{Handler: h, ReadHeaderTimeout: time.Minute}
	l := listen(t, path)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = s.Serve(l)
	}()
	t.Cleanup(func() {
		_ = s.Close()
		<-done
	})
	return path
}
