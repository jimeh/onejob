package status

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

const (
	// fetchTimeout limits all of Fetch.
	fetchTimeout = 5 * time.Second
	// maxAnswer is far above the size for thousands of queues.
	maxAnswer = 16 << 20
)

// ErrNotRunning means that nobody answers on the socket.
var ErrNotRunning = errors.New(notRunning) //nolint:staticcheck // It has several sentences.

const notRunning = "no running onejob was found for this config. " +
	`Use the same path and the same user as "onejob run". ` +
	"A version without this command does not answer either."

var errSlow = fmt.Errorf("onejob runs, but did not answer within %v", fetchTimeout)

// Fetch asks the onejob process that listens on a socket for its status.
func Fetch(ctx context.Context, path string) (*Status, error) {
	dir := filepath.Dir(path)
	switch info, err := os.Lstat(dir); {
	case errors.Is(err, fs.ErrNotExist):
		return nil, ErrNotRunning
	case err != nil:
		return nil, err
	case !info.IsDir() || !isOurs(info): // Anyone can make something in /tmp.
		return nil, fmt.Errorf("%s is not a directory of this user, so its answer cannot be trusted", dir)
	}

	ctx, cancel := context.WithTimeout(ctx, fetchTimeout)
	defer cancel()
	client := http.Client{Transport: &http.Transport{
		DisableKeepAlives: true,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", path)
		},
	}}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://onejob/status", nil)
	if err != nil {
		return nil, err
	}
	answer, err := client.Do(request)
	if err != nil {
		return nil, explain(err)
	}
	defer func() { _ = answer.Body.Close() }()
	switch answer.StatusCode {
	case http.StatusOK:
	case http.StatusServiceUnavailable:
		return nil, errSlow
	default:
		return nil, fmt.Errorf("the running onejob answered with HTTP %d, %w", answer.StatusCode, errOtherVersion)
	}
	data, err := io.ReadAll(io.LimitReader(answer.Body, maxAnswer+1))
	switch {
	case err != nil:
		return nil, explain(err)
	case len(data) > maxAnswer:
		return nil, errors.New("the answer of the running onejob is too long")
	}
	return decode(data)
}

func explain(err error) error {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return errSlow
	case errors.Is(err, fs.ErrNotExist), errors.Is(err, syscall.ECONNREFUSED):
		return ErrNotRunning
	}
	return fmt.Errorf("cannot ask the running onejob: %w", err)
}

var errOtherVersion = errors.New("so it is another version; use the same one for this command, " +
	"and restart onejob after an update")

func decode(data []byte) (*Status, error) {
	// Another format can have other types.
	var version struct {
		Format int `json:"format"`
	}
	if err := json.Unmarshal(data, &version); err != nil {
		return nil, errors.New("the answer of the running onejob is not valid")
	}
	if version.Format != Format {
		return nil, fmt.Errorf("the running onejob answered in format %d and not in %d, %w",
			version.Format, Format, errOtherVersion)
	}
	var s Status
	if err := json.Unmarshal(data, &s); err != nil {
		return nil, errors.New("the answer of the running onejob is not valid")
	}
	return &s, nil
}
