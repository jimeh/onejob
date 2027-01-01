// Command licenses writes THIRD_PARTY_LICENSES.txt, with the license texts and notices
// of everything that is compiled into the released programs. It fails if something has
// no license that it knows and allows. See docs/releasing.md.
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/google/licensecheck"
	"go.yaml.in/yaml/v4"
)

const output = "THIRD_PARTY_LICENSES.txt"

// allowed are the licenses, as licensecheck names them, of software that an MIT project
// can publish as part of its programs, as long as their texts come with it.
var allowed = []string{
	"Apache-2.0", "BSD-1-Clause", "BSD-2-Clause", "BSD-3-Clause", "GooglePatentsFile", "ISC", "MIT",
}

var (
	licenseName = regexp.MustCompile(`(?i)licen[cs]e|copying`)
	textName    = regexp.MustCompile(`(?i)licen[cs]e|copying|notice|patents|copyright`)

	comment   = regexp.MustCompile(`(?m)(^[ \t]*//.*\n)+|(?s:/\*.*?\*/)`)
	slashes   = regexp.MustCompile(`(?m)^[ \t]*// ?`)
	copyright = regexp.MustCompile(`(?i)copyright`)
	reference = regexp.MustCompile(`can be found\s+\w+\s+the LICENSE\s+file`)
)

func main() {
	licenses, err := generate(".")
	if err == nil {
		err = os.WriteFile(output, licenses, 0o644)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s cannot be made:\n%v\nSee \"Licenses of dependencies\" in docs/releasing.md.\n", output, err)
		os.Exit(1)
	}
}

// component is a module, or Go with its standard library.
type component struct {
	root string
	// own is true for the module of onejob, whose license is a file of its own.
	own bool
	// dirs are those of the compiled packages and the ones above them. A license
	// there applies to the packages.
	dirs    map[string]bool
	sources map[string]bool
	texts   []*text
}

// text is a license or notice. It can be in several files, but is only written once.
type text struct {
	body  string
	files []string
	// license is true if the name of a file says that it has the license.
	license bool
}

func generate(dir string) ([]byte, error) {
	components, err := compiled(dir)
	if err != nil {
		return nil, err
	}
	var out bytes.Buffer
	fmt.Fprintln(&out, "The programs of onejob contain the following software. These are its licenses and\nnotices.")
	var problems []error
	cited, complete := map[string]string{}, map[string]bool{}
	for _, name := range slices.Sorted(maps.Keys(components)) {
		c := components[name]
		if err := c.read(); err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		licensed := c.own
		for _, t := range c.texts {
			files := strings.Join(t.files, ", ")
			fmt.Fprintf(&out, "\n%s\n%s\n%s\n\n%s\n", strings.Repeat("=", 80), name, files, t.body)

			found := licensecheck.Scan([]byte(t.body))
			for _, match := range found.Match {
				if !slices.Contains(allowed, match.ID) {
					problems = append(problems, fmt.Errorf("%s: the license %s in %s is not one of those allowed", name, match.ID, files))
				}
				// The usual notice of Apache-2.0 has the same ID as its text.
				if match.IsURL || match.ID == "Apache-2.0" && !strings.Contains(t.body, "END OF TERMS AND CONDITIONS") {
					cited[match.ID] = name + ": " + files
				} else {
					complete[match.ID] = true
				}
			}
			if t.license {
				licensed = true
				// The site pkg.go.dev has the same limit.
				if found.Percent < 75 {
					problems = append(problems, fmt.Errorf("%s: the license in %s is not recognized", name, files))
				}
			}
		}
		if !licensed {
			problems = append(problems, fmt.Errorf("%s: there is no license", name))
		}
	}
	for _, id := range slices.Sorted(maps.Keys(cited)) {
		if !complete[id] {
			problems = append(problems, fmt.Errorf("%s only refers to the license %s, and nothing has its text", cited[id], id))
		}
	}
	return out.Bytes(), errors.Join(problems...)
}

// compiled finds what GoReleaser compiles, for all platforms together.
func compiled(dir string) (map[string]*component, error) {
	file, err := os.ReadFile(filepath.Join(dir, ".goreleaser.yaml"))
	if err != nil {
		return nil, err
	}
	var config struct {
		Builds []struct {
			Main                     string
			Env, Goos, Goarch, Flags []string
		}
	}
	if err := yaml.Unmarshal(file, &config); err != nil {
		return nil, err
	}
	env, err := runGo(dir, nil, "env", "GOROOT", "GOVERSION")
	if err != nil {
		return nil, err
	}
	goroot, version, _ := strings.Cut(strings.TrimSpace(string(env)), "\n")

	components := map[string]*component{}
	for _, build := range config.Builds {
		for _, goos := range build.Goos {
			for _, goarch := range build.Goarch {
				env := append(slices.Clone(build.Env), "GOOS="+goos, "GOARCH="+goarch)
				args := slices.Concat([]string{"list", "-deps", "-json"}, build.Flags, []string{build.Main})
				packages, err := runGo(dir, env, args...)
				if err != nil {
					return nil, err
				}
				for decoder := json.NewDecoder(bytes.NewReader(packages)); ; {
					var p listed
					if err := decoder.Decode(&p); errors.Is(err, io.EOF) {
						break
					} else if err != nil {
						return nil, err
					}
					name, c := "Go "+version, component{root: goroot}
					if m := p.Module; m != nil {
						name, c = strings.TrimSpace(m.Path+" "+m.Version), component{root: m.Dir, own: m.Main}
					}
					if components[name] == nil {
						c.dirs, c.sources = map[string]bool{}, map[string]bool{}
						components[name] = &c
					}
					components[name].add(p)
				}
			}
		}
	}
	if len(components) == 0 {
		return nil, errors.New(".goreleaser.yaml has no build with goos and goarch")
	}
	return components, nil
}

// listed is a package in the output of "go list -json".
type listed struct {
	Dir    string
	Module *struct {
		Path, Version, Dir string
		Main               bool
	}
	GoFiles, CgoFiles, SFiles, HFiles []string
}

func (c *component) add(p listed) {
	for dir := p.Dir; ; dir = filepath.Dir(dir) {
		c.dirs[dir] = true
		if dir == c.root || dir == filepath.Dir(dir) {
			break
		}
	}
	for _, name := range slices.Concat(p.GoFiles, p.CgoFiles, p.SFiles, p.HFiles) {
		c.sources[filepath.Join(p.Dir, name)] = true
	}
}

// read finds the texts in files of their own, and the notices in the source code. Some
// code was copied from other projects and has the only copy of their license.
func (c *component) read() error {
	for _, dir := range slices.Sorted(maps.Keys(c.dirs)) {
		if c.own && dir == c.root {
			continue
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			name := entry.Name()
			if strings.HasPrefix(name, ".") || filepath.Ext(name) == ".go" || !textName.MatchString(name) {
				continue
			}
			// A directory with code can have any name. Another one is an error below, so that
			// nobody misses that it has licenses.
			if code, _ := filepath.Glob(filepath.Join(dir, name, "*.go")); code != nil {
				continue
			}
			file := filepath.Join(dir, name)
			data, err := os.ReadFile(file)
			if err != nil {
				return err
			}
			// This one is only for a file that Go links with GOEXPERIMENT=boringcrypto.
			if path := c.path(file); path != "src/crypto/internal/boring/LICENSE" {
				c.found(string(data), path, licenseName.MatchString(name))
			}
		}
	}
	for _, source := range slices.Sorted(maps.Keys(c.sources)) {
		data, err := os.ReadFile(source)
		if err != nil {
			return err
		}
		for _, notice := range comment.FindAllString(string(data), -1) {
			// A comment that only refers to the license file has nothing to add to it.
			if count := len(copyright.FindAllString(notice, 2)); count > 1 || count == 1 && !reference.MatchString(notice) {
				c.found(slashes.ReplaceAllString(notice, ""), c.path(source), false)
			}
		}
	}
	return nil
}

func (c *component) found(body, path string, license bool) {
	body = strings.Trim(body, "\n")
	i := slices.IndexFunc(c.texts, func(t *text) bool { return t.body == body })
	if i < 0 {
		i = len(c.texts)
		c.texts = append(c.texts, &text{body: body})
	}
	t := c.texts[i]
	t.license = t.license || license
	if !slices.Contains(t.files, path) {
		t.files = append(t.files, path)
	}
}

// path returns the path of a file in the component, which is the same on every computer.
func (c *component) path(file string) string {
	return filepath.ToSlash(strings.TrimPrefix(file, c.root+string(filepath.Separator)))
}

func runGo(dir string, env []string, args ...string) ([]byte, error) {
	cmd := exec.Command("go", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), env...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("go %s: %w\n%s", strings.Join(args, " "), err, stderr.Bytes())
	}
	return out, nil
}
