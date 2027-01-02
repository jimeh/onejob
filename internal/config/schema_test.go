package config

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sync"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"

	"github.com/jimeh/onejob/internal/jobs/github"
)

// The schema is written by hand. The tests here fail if it and the reader differ in
// their settings or in what they accept.
const schemaFile = "../../docs/onejob.schema.json"

var compiledSchema = sync.OnceValues(func() (*jsonschema.Schema, error) {
	return jsonschema.NewCompiler().Compile(schemaFile)
})

// checkSchema returns what the schema finds in the content of a config.
func checkSchema(t *testing.T, tree any) error {
	t.Helper()
	schema, err := compiledSchema()
	if err != nil {
		t.Fatal(err)
	}
	// Editors see a config as JSON, in which a date is text.
	data, err := json.Marshal(tree)
	if err != nil {
		t.Fatal(err)
	}
	value, err := jsonschema.UnmarshalJSON(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	return schema.Validate(value)
}

func parseFile(t *testing.T, path string) any {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	tree, err := parse(path, data)
	if err != nil {
		t.Fatal(err)
	}
	return tree
}

// checkSchemaAccepts is for a config that the reader accepts.
func checkSchemaAccepts(t *testing.T, path string) {
	t.Helper()
	if err := checkSchema(t, parseFile(t, path)); err != nil {
		t.Errorf("the reader accepts a config that the schema rejects: %v", err)
	}
}

// node has the parts of the schema that describe the structure of a config.
type node struct {
	Description string
	Type        string
	Properties  map[string]*node
	Additional  entry `json:"additionalProperties"`
	Items       *node
	Default     any
}

// entry is the node of each entry in a table whose names are up to the operator. It
// has none if the table is closed.
type entry struct{ *node }

func (e *entry) UnmarshalJSON(data []byte) error {
	if string(data) == "false" {
		return nil
	}
	return json.Unmarshal(data, &e.node)
}

// place is where a config has a setting or an entry, or could have one.
type place struct {
	path string
	set  func(value any)
	// unset is nil for an entry of a list.
	unset func()
	value any
	there bool
}

// walk calls visit for everything in value that the schema describes.
func (n *node) walk(path string, value any, seen map[*node]bool, visit func(place)) {
	seen[n] = true
	switch value := value.(type) {
	case map[string]any:
		children := maps.Clone(n.Properties)
		if n.Additional.node != nil {
			children = map[string]*node{}
			for name := range value {
				children[name] = n.Additional.node
			}
		}
		for _, name := range slices.Sorted(maps.Keys(children)) {
			old, there := value[name]
			p := place{join(path, name), func(v any) { value[name] = v }, func() { delete(value, name) }, old, there}
			visit(p)
			if there {
				children[name].walk(p.path, old, seen, visit)
			}
		}
	case []any:
		for i, old := range value {
			p := place{fmt.Sprintf("%s[%d]", path, i), func(v any) { value[i] = v }, nil, old, true}
			visit(p)
			n.Items.walk(p.path, old, seen, visit)
		}
	}
}

// settings returns the paths of everything in tree that has a name in the schema.
func (n *node) settings(tree any, seen map[*node]bool) map[string]bool {
	settings := map[string]bool{}
	n.walk("", tree, seen, func(p place) {
		if p.unset != nil {
			settings[p.path] = true
		}
	})
	return settings
}

// schemaConfigs are valid, and together have every table and list of the schema. If
// the reader asks for a setting only when another one has a certain text, a config
// with that text belongs here too.
func schemaConfigs(t *testing.T, dir string) map[string]any {
	t.Helper()
	example, err := os.ReadFile("../../docs/examples/onejob.yaml")
	if err != nil {
		t.Fatal(err)
	}
	inline := string(example)
	for _, change := range []string{
		"key_file: ssh_key => key: canary",
		"token_file: krystal_token => token: canary",
		"private_key_file: github.pem => private_key: canary",
		"repositories: [octo/alpha, octo/beta] => discover: octo",
	} {
		inline = replace(t, inline, change)
	}
	configs := map[string]any{}
	for name, content := range map[string]string{
		"example": string(example) + "health:\n  address: 127.0.0.1:9180\n",
		"organization": replace(t, string(example),
			"repositories: [octo/alpha, octo/beta] => organization: octo\n      runner_group: builders"),
		"discover": inline,
		"discover public": replace(t, inline,
			"discover: octo => discover: octo\n      discover_public: true\n      discover_interval: 2m"),
	} {
		path := filepath.Join(dir, "onejob.yaml")
		if _, _, problem := load(t, path, content); problem != "" {
			t.Fatalf("%s: %s", name, problem)
		}
		configs[name] = parseFile(t, path)
	}
	return configs
}

func readSchema(t *testing.T) *node {
	t.Helper()
	data, err := os.ReadFile(schemaFile)
	if err != nil {
		t.Fatal(err)
	}
	var root node
	if err := json.Unmarshal(data, &root); err != nil {
		t.Fatal(err)
	}
	return &root
}

// The settings in a table are only compared if a config has the table.
func TestSchemaStructure(t *testing.T) {
	root, seen := readSchema(t), map[*node]bool{}
	for _, tree := range schemaConfigs(t, secrets(t)) {
		root.settings(tree, seen)
	}
	var check func(path string, n *node)
	check = func(path string, n *node) {
		if n.Description == "" {
			t.Errorf("%s has no description in the schema", path)
		}
		if (n.Type == "object" || n.Type == "array") && !seen[n] {
			t.Errorf("add %s to a config in schemaConfigs", path)
		}
		if n.Additional.node != nil {
			if len(n.Properties) > 0 {
				t.Errorf("%s has settings next to names that are up to the operator", path)
			}
			check(join(path, "NAME"), n.Additional.node)
		}
		for name, child := range n.Properties {
			check(join(path, name), child)
		}
		if n.Items != nil {
			check(path+"[]", n.Items)
		}
	}
	check("", root)
}

// The other defaults are only in the schema and the documentation.
func TestSchemaDefaultImage(t *testing.T) {
	sets := readSchema(t).Properties["jobs"].Additional.Properties["runner_sets"]
	if got := sets.Additional.Properties["image"].Default; got != github.DefaultImage {
		t.Errorf("default = %v, want %s", got, github.DefaultImage)
	}
}

// unknowable matches problems that no schema can find.
var unknowable = regexp.MustCompile(`: the file does not exist;|: the compute config "[^"]*" has no variant "`)

// Each setting is removed, added and changed on its own. The reader and the schema
// must agree on every result, and the reader must ask for the settings that the schema
// has. It records all that it asks for, also those that are not there.
func TestSchemaAgrees(t *testing.T) {
	probes := []any{
		nil, true, false, 1.5, -1, 0, 1, math.MaxUint16, math.MaxUint16 + 1, math.MaxInt32, math.MaxInt32 + 1, math.MaxInt64,
		"", "text", "two\nlines", "127.0.0.1:9180", "[::1]:080", "127.0.0.1:0", ":9180", "localhost:9180", "0s", "10", "10m", "1h1.5m.5s", "+1.µs2μs3ns4us5ms", "-1m", "203.0.113.10/32",
		[]any{},
		map[string]any{},
		map[string]any{"unknown": 1},
	}
	root := readSchema(t)
	for name, tree := range schemaConfigs(t, secrets(t)) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			// Without the files of the secrets, because reading them each time is slow.
			file := filepath.Join(t.TempDir(), "onejob.yaml")
			reported := map[string]bool{}
			compare := func(change string) {
				t.Helper()
				_, r := read(file, tree)
				settings := root.settings(tree, map[*node]bool{})
				for _, path := range slices.Sorted(maps.Keys(r.known)) {
					if !settings[path] && !reported[path] {
						reported[path] = true
						t.Errorf("%s: the schema does not have %s", change, path)
					}
				}
				for _, path := range slices.Sorted(maps.Keys(settings)) {
					if !r.known[path] && !reported[path] {
						reported[path] = true
						t.Errorf("%s: the reader does not ask for %s", change, path)
					}
				}
				problems := slices.DeleteFunc(r.problems, func(err error) bool { return unknowable.MatchString(err.Error()) })
				err := checkSchema(t, tree)
				if (len(problems) == 0) != (err == nil) {
					t.Errorf("%s:\nproblems of the reader: %v\nproblem of the schema: %v", change, problems, err)
				}
			}
			addUnknown := func(path string, value any) {
				if table, ok := value.(map[string]any); ok {
					table["unknown"] = map[string]any{}
					compare("unknown setting in " + path)
					delete(table, "unknown")
				}
			}
			addUnknown("the config", tree)
			root.walk("", tree, map[*node]bool{}, func(p place) {
				for _, probe := range probes {
					p.set(probe)
					compare(fmt.Sprintf("%s = %#v", p.path, probe))
				}
				if p.unset != nil {
					p.unset()
					compare("without " + p.path)
				}
				if p.there {
					p.set(p.value)
				}
				addUnknown(p.path, p.value)
			})
		})
	}
}
