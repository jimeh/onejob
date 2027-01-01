package config

import (
	"errors"
	"fmt"
	"maps"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// needed says whether a setting must be there.
type needed bool

const (
	required needed = true
	optional needed = false
)

// reader collects everything that is wrong with a config. Its problems name a
// setting, but not a value that could be a secret in the wrong place.
type reader struct {
	file     string
	inline   bool            // the config file has a secret
	known    map[string]bool // the paths of the settings that were asked for
	problems []error
	warnings []string
}

func (r *reader) fail(path, problem string) {
	if path == "" {
		path = r.file
	}
	r.problems = append(r.problems, fmt.Errorf("%s: %s", path, problem))
}

// table is a group of settings.
type table struct {
	*reader
	path   string
	values map[string]any
}

// visit passes a value to read if it is a table. Everything in it that read does not
// ask for is a problem.
func (r *reader) visit(path string, value any, read func(table)) {
	t := table{r, path, nil}
	switch value := value.(type) {
	case map[string]any:
		t.values = value
	case map[any]any: // what YAML makes of a key that is not text
		t.values = map[string]any{}
		for key, value := range value {
			if name, ok := key.(string); ok {
				t.values[name] = value
			}
		}
		r.fail(path, `has a name that is not text; put it in quotes, such as "2404"`)
	default:
		r.fail(path, "must be a table, which is a mapping in YAML")
		return
	}
	read(t)
	for _, name := range t.names() {
		if !t.known[t.at(name)] {
			r.fail(path, unknownSetting(name))
		}
	}
}

func (t table) names() []string { return slices.Sorted(maps.Keys(t.values)) }

// A secret in the wrong place can be a name too.
var harmlessName = regexp.MustCompile(`^[A-Za-z_-]{1,24}$`)

func unknownSetting(name string) string {
	if harmlessName.MatchString(name) {
		return fmt.Sprintf("unknown setting %q", name)
	}
	return "there is an unknown setting, whose name is not shown because it could be a secret"
}

func (t table) at(name string) string { return join(t.path, name) }

var plainName = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// join adds a name to the path of a setting.
func join(path, name string) string {
	if !plainName.MatchString(name) {
		name = strconv.Quote(name)
	}
	if path == "" {
		return name
	}
	return path + "." + name
}

// take returns the value of a setting, and whether there is one.
func (t table) take(name string, need needed) (any, bool) {
	t.known[t.at(name)] = true
	value, ok := t.values[name]
	if !ok && need == required {
		t.fail(t.at(name), "is missing")
	}
	return value, ok
}

func (t table) table(name string, need needed, read func(table)) {
	if value, ok := t.take(name, need); ok {
		t.visit(t.at(name), value, read)
	}
}

// entries reads a table whose names are up to the operator, and that has a table for
// each.
func (t table) entries(name string, need needed, read func(name string, t table)) {
	t.table(name, need, func(t table) {
		for _, name := range t.names() {
			if mayBeKey(name) {
				t.known[t.at(name)] = true
				t.fail(t.path, "has a name that is not one line of text, or that is a private key")
				continue
			}
			t.table(name, required, func(entry table) { read(name, entry) })
		}
	})
}

func (t table) list(name string, need needed, read func(path string, value any)) {
	value, ok := t.take(name, need)
	if !ok {
		return
	}
	values, ok := value.([]any)
	if !ok {
		t.fail(t.at(name), "must be a list")
	}
	for i, value := range values {
		read(fmt.Sprintf("%s[%d]", t.at(name), i), value)
	}
}

func (t table) text(name string, need needed) string {
	value, ok := t.take(name, need)
	if !ok {
		return ""
	}
	text, _ := t.asText(t.at(name), value)
	return text
}

// mayBeKey reports whether a text could be a private key in the wrong place. YAML can
// turn the line breaks of one into spaces.
func mayBeKey(text string) bool {
	return strings.ContainsAny(text, "\r\n") || strings.Contains(text, "-----BEGIN ")
}

// asText returns the text of a setting that is not a secret, or nothing if it is not
// valid. Errors can show it, so it must not be a private key.
func (r *reader) asText(path string, value any) (string, bool) {
	text, ok := r.asSecret(path, value)
	if mayBeKey(text) {
		r.fail(path, "must be one line of text, and not a private key")
		return "", false
	}
	return text, ok
}

func (r *reader) asSecret(path string, value any) (string, bool) {
	text, ok := value.(string)
	if !ok {
		r.fail(path, "must be text; put it in quotes if it looks like something else")
	} else if strings.TrimSpace(text) == "" {
		r.fail(path, "is empty")
		return "", false
	}
	return text, ok
}

func (t table) flag(name string) bool {
	value, ok := t.take(name, optional)
	flag, isBool := value.(bool)
	if ok && !isBool {
		t.fail(t.at(name), "must be true or false")
	}
	return flag
}

func (t table) number(name string, need needed, low, high int64) int64 {
	value, ok := t.take(name, need)
	if !ok {
		return 0
	}
	var n int64
	switch value := value.(type) {
	case int: // from YAML
		n = int64(value)
	case int64: // from TOML
		n = value
	default:
		ok = false
	}
	if !ok || n < low || n > high {
		problem := fmt.Sprintf("must be a whole number of at least %d", low)
		if high < math.MaxInt32 {
			problem = fmt.Sprintf("must be a whole number from %d to %d", low, high)
		}
		t.fail(t.at(name), problem)
		return 0
	}
	return n
}

func (t table) duration(name string) time.Duration {
	value, ok := t.take(name, optional)
	if !ok {
		return 0
	}
	text, _ := value.(string)
	d, err := time.ParseDuration(text)
	if err != nil || d <= 0 {
		t.fail(t.at(name), `must be a duration above zero in quotes, such as "10m" or "1h30m"`)
		return 0
	}
	return d
}

// secret reads a secret, which is in the config or in a file. It returns the path of
// that file, or nothing if there is none. The advice is for a file that is missing.
func (t table) secret(name, advice string) (secret, file string) {
	value, inline := t.take(name, optional)
	path, inFile := t.take(name+"_file", optional)
	t.inline = t.inline || inline
	switch {
	case inline && inFile:
		t.fail(t.at(name), fmt.Sprintf("must not be there together with %s_file", name))
	case inline:
		secret, _ = t.asSecret(t.at(name), value)
	case inFile:
		if text, ok := t.asText(t.at(name+"_file"), path); ok {
			return t.secretFile(t.at(name+"_file"), t.resolve(text), advice)
		}
	default:
		t.fail(t.at(name+"_file"), fmt.Sprintf("is missing, and so is %s", name))
	}
	return strings.TrimSpace(secret), ""
}

func (r *reader) secretFile(setting, path, advice string) (secret, file string) {
	data, mode, err := readFile(path)
	if err != nil {
		problem := err.Error() + "; a relative path starts at the directory of the config file"
		if advice != "" && errors.Is(err, errNoFile) {
			problem += "; " + advice
		}
		r.fail(setting, problem)
		return "", ""
	}
	r.checkMode(path, mode)
	secret = strings.TrimSpace(string(data))
	if secret == "" {
		r.fail(setting, "the file is empty")
	}
	return secret, path
}
