package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"

	"github.com/jimeh/onejob/internal/status"
)

// showStatus asks the daemon that runs with a config file. It does not read the file,
// because that can have changed since, and others can have the secrets.
func showStatus(path string, asJSON bool, stdout io.Writer) error {
	socket, err := status.SocketPath(path)
	if err != nil {
		return err
	}
	s, err := status.Fetch(context.Background(), socket)
	if err != nil {
		if _, statErr := os.Stat(path); errors.Is(statErr, fs.ErrNotExist) {
			err = errors.Join(err, fmt.Errorf("%s: the file does not exist", path))
		}
		return err
	}
	if !asJSON {
		return status.Write(stdout, s)
	}
	encoder := json.NewEncoder(stdout)
	encoder.SetIndent("", "  ")
	encoder.SetEscapeHTML(false)
	return encoder.Encode(s)
}
