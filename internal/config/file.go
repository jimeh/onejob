package config

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/pelletier/go-toml/v2"
	"go.yaml.in/yaml/v4"
)

var errNoFile = errors.New("the file does not exist")

// readFile returns the content of a file and its mode. The error has no path, because
// someone can have put a secret where the path belongs.
func readFile(path string) ([]byte, fs.FileMode, error) {
	info, err := os.Stat(path)
	var data []byte
	if err == nil && info.Mode().IsRegular() {
		data, err = os.ReadFile(path)
	}
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, 0, errNoFile
	case errors.Is(err, fs.ErrPermission):
		return nil, 0, errors.New("there is no permission to read the file")
	case err != nil:
		return nil, 0, errors.New("the file cannot be read")
	case !info.Mode().IsRegular():
		return nil, 0, errors.New("this is not a regular file")
	}
	return data, info.Mode().Perm(), nil
}

// resolve returns the path of a file that the config names.
func (r *reader) resolve(path string) string {
	if filepath.IsAbs(path) {
		return path
	}
	return filepath.Join(filepath.Dir(r.file), path)
}

// checkMode warns if others have access to a file with a secret, or if its group can
// change it. The group may read it, because onejob can run as a user of its own.
func (r *reader) checkMode(path string, mode fs.FileMode) {
	if mode&0o027 == 0 {
		return
	}
	warning := fmt.Sprintf("%s has a secret, but mode %#o gives others access or lets the group change it; "+
		"run chmod g-w,o= on it", path, mode)
	if !slices.Contains(r.warnings, warning) {
		r.warnings = append(r.warnings, warning)
	}
}

// findReference returns the first alias or merge, or nil if there is none. The parser
// does not notice a setting that one of them repeats, and TOML has neither.
func findReference(n *yaml.Node) *yaml.Node {
	if n.Kind == yaml.AliasNode || n.Tag == "!!merge" {
		return n
	}
	for _, child := range n.Content {
		if found := findReference(child); found != nil {
			return found
		}
	}
	return nil
}

// parse returns the content of a config file as maps, lists and values. The errors of
// the parsers can quote the file, so only the line is used.
func parse(path string, data []byte) (any, error) {
	var tree any
	var format string
	var line int
	var err error
	switch filepath.Ext(path) {
	case ".yaml", ".yml":
		format = "YAML"
		var root yaml.Node
		if err = yaml.Load(data, &root); err == nil {
			if n := findReference(&root); n != nil {
				return nil, fmt.Errorf("%s: line %d: aliases and merges are not supported", path, n.Line)
			}
			// A map with text as keys would hide some keys that are something else.
			err = root.Load(&tree)
		}
		if e, ok := errors.AsType[*yaml.LoadError](err); ok {
			line = e.Mark.Line
		}
	case ".toml":
		format = "TOML"
		var settings map[string]any
		err = toml.Unmarshal(data, &settings)
		tree = settings
		if e, ok := errors.AsType[*toml.DecodeError](err); ok {
			line, _ = e.Position()
		}
	default:
		return nil, fmt.Errorf("%s: the name must end in .yaml, .yml or .toml", path)
	}
	switch {
	case len(bytes.TrimSpace(data)) == 0:
		return nil, fmt.Errorf("%s: the file is empty", path)
	case err == nil:
		return tree, nil
	case line == 0:
		return nil, fmt.Errorf("%s: this is not one valid %s document", path, format)
	}
	problem := "this is not valid " + format
	if text := err.Error(); strings.Contains(text, "already defined") || strings.Contains(text, "already exists") {
		problem = "a setting is there twice"
	}
	return nil, fmt.Errorf("%s: line %d: %s", path, line, problem)
}
