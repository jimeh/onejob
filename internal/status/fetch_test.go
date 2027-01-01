package status

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestFetch(t *testing.T) {
	for name, tt := range map[string]struct {
		code int
		body string
		want string // in the error
	}{
		"an answer":         {200, `{"format":1,"onejob":"v1.2.3\n","new":{}}`, ""},
		"another format":    {200, `{"format":2,"onejob":{},"compute":7}`, "restart onejob after an update"},
		"no format":         {200, `{}`, "restart onejob after an update"},
		"no such page":      {404, "", "HTTP 404"},
		"a hanging daemon":  {503, "", "did not answer"},
		"not JSON":          {200, "<html>", "not valid"},
		"another type":      {200, `{"format":1,"compute":7}`, "not valid"},
		"an endless answer": {200, strings.Repeat(" ", maxAnswer+1), "too long"},
	} {
		t.Run(name, func(t *testing.T) {
			path := serve(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/status" {
					t.Errorf("request = %s %s", r.Method, r.URL)
				}
				w.WriteHeader(tt.code)
				_, _ = io.WriteString(w, tt.body)
			})
			s, err := Fetch(t.Context(), path)
			if tt.want != "" {
				if err == nil || !strings.Contains(err.Error(), tt.want) {
					t.Errorf("error = %v, want one with %q", err, tt.want)
				}
				return
			}
			if err != nil || s.Onejob != "v1.2.3\uFFFD" {
				t.Errorf("status = %+v, error = %v", s, err)
			}
		})
	}
}

func TestFetchFromNobody(t *testing.T) {
	path := socket(t)
	if _, err := Fetch(t.Context(), path); !errors.Is(err, ErrNotRunning) {
		t.Errorf("without a directory: %v", err)
	}
	if err := os.Mkdir(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := Fetch(t.Context(), path); !errors.Is(err, ErrNotRunning) {
		t.Errorf("without a socket: %v", err)
	}
	l := listen(t, path).(*listener) //nolint:errcheck // another type should panic
	l.SetUnlinkOnClose(false)
	_ = l.UnixListener.Close()
	if _, err := Fetch(t.Context(), path); !errors.Is(err, ErrNotRunning) {
		t.Errorf("with a socket of a process that is gone: %v", err)
	}
}

// Someone else can make a link to a directory in which they answer.
func TestFetchChecksDirectory(t *testing.T) {
	path := serve(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, `{"format":1}`) })
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(filepath.Dir(path), link); err != nil {
		t.Fatal(err)
	}
	_, err := Fetch(t.Context(), filepath.Join(link, "status.sock"))
	if err == nil || !strings.Contains(err.Error(), "cannot be trusted") {
		t.Errorf("error = %v, want one about the directory", err)
	}
}

func TestFetchTimeout(t *testing.T) {
	for name, begin := range map[string]string{"before the answer": "", "in the middle": `{"format":1`} {
		t.Run(name, func(t *testing.T) {
			path := serve(t, func(w http.ResponseWriter, r *http.Request) {
				if begin != "" {
					_, _ = io.WriteString(w, begin)
					_ = http.NewResponseController(w).Flush()
				}
				<-r.Context().Done()
			})
			ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
			defer cancel()
			if _, err := Fetch(ctx, path); !errors.Is(err, errSlow) {
				t.Errorf("error = %v, want %v", err, errSlow)
			}
		})
	}
}
