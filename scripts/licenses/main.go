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

// known are the other lines that a license file can have, such as its title. Every line
// that is not part of a license has to be here, because it can be another condition.
var known = []string{
	"MIT License",
	"The MIT License (MIT)",
	"BSD 2-Clause License",
	"BSD 3-Clause License",
	"ISC License",
	// github.com/pelletier/go-toml/v2
	"go-toml v2",
	// gopkg.in/yaml.v3
	"This project is covered by two different licenses: MIT and Apache.",
	"#### MIT License ####",
	"The following files were ported to Go from C files of libyaml, and thus",
	"are still covered by their original MIT license, with the additional",
	"### Apache License ###",
	"All the remaining project files are covered by the Apache license:",
}

var (
	licenseName = regexp.MustCompile(`(?i)licen[cs]e|copying`)
	textName    = regexp.MustCompile(`(?i)licen[cs]e|copying|notice|patents|copyright`)
	// The license of a module is not in such a file.
	thirdParty = regexp.MustCompile(`(?i)third|3rd`)

	// The license of Go, which is always included, has all that this comment says.
	goHeader = regexp.MustCompile(`^Copyright [\d, -]+ The Go Authors\. +All rights reserved\.\s+` +
		`Use of this source code is governed by a BSD-style\s+` +
		`license that can be found \w+ the LICENSE file\.?\s*$`)
	spdx     = regexp.MustCompile(`SPDX-License-Identifier:(.*)`)
	spdxName = regexp.MustCompile(`[\w.+-]+`)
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
	// dirs are those of the compiled files and the ones above them. A license there
	// applies to the files.
	dirs    map[string]bool
	sources map[string]bool
	texts   []*text
}

// text is a license or notice. It can be in several files, but is only written once.
type text struct {
	body  string
	files []string
	// license is true for a license file, and main if that is the one of the component.
	license, main bool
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

			names, rest := t.scan(name+": "+files, cited, complete)
			for _, id := range names {
				if !slices.Contains(allowed, id) {
					problems = append(problems, fmt.Errorf("%s: the license %s in %s is not one of those allowed", name, id, files))
				}
				if t.main && id != "GooglePatentsFile" {
					licensed = true
				}
			}
			for _, line := range rest {
				if t.license && !slices.Contains(known, line) {
					problems = append(problems, fmt.Errorf("%s: %s has a line that is not known: %s", name, files, line))
				}
			}
		}
		if !licensed {
			problems = append(problems, fmt.Errorf("%s: its main directory has no license that is recognized", name))
		}
	}
	for _, id := range slices.Sorted(maps.Keys(cited)) {
		if !complete[id] {
			problems = append(problems, fmt.Errorf("%s only refers to the license %s, and nothing has its text", cited[id], id))
		}
	}
	return out.Bytes(), errors.Join(problems...)
}

// scan returns the names of the licenses in a text, and the lines that are not part of one. It records which licenses the text refers to, and which it has in full.
func (t *text) scan(name string, cited map[string]string, complete map[string]bool) (names, rest []string) {
	end := 0
	skip := func(to int) {
		for line := range strings.Lines(t.body[end:max(end, to)]) {
			if line = strings.TrimSpace(line); line != "" {
				rest = append(rest, line)
			}
		}
	}
	for _, match := range licensecheck.Scan([]byte(t.body)).Match {
		skip(match.Start)
		end = match.End
		names = append(names, match.ID)
		// The usual notice of Apache-2.0 has the same name as its text.
		if match.IsURL || match.ID == "Apache-2.0" && !strings.Contains(t.body, "END OF TERMS AND CONDITIONS") {
			cited[match.ID] = name
		} else {
			complete[match.ID] = true
		}
	}
	skip(len(t.body))
	for _, line := range spdx.FindAllStringSubmatch(t.body, -1) {
		for _, id := range spdxName.FindAllString(line[1], -1) {
			if id != "AND" && id != "OR" {
				names = append(names, id)
				cited[id] = name
			}
		}
	}
	return names, rest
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
	GoFiles, CgoFiles, SFiles, HFiles, EmbedFiles []string
}

func (c *component) add(p listed) {
	for _, name := range slices.Concat(p.GoFiles, p.CgoFiles, p.SFiles, p.HFiles, p.EmbedFiles) {
		file := filepath.Join(p.Dir, name)
		c.sources[file] = true
		// Embedded files can be in another directory than the package.
		for dir := filepath.Dir(file); !c.dirs[dir]; dir = filepath.Dir(dir) {
			c.dirs[dir] = true
			if dir == c.root {
				break
			}
		}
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
				t := c.found(string(data), path)
				if licenseName.MatchString(name) {
					t.license = true
					t.main = t.main || dir == c.root && !thirdParty.MatchString(name)
				}
			}
		}
	}
	for _, source := range slices.Sorted(maps.Keys(c.sources)) {
		data, err := os.ReadFile(source)
		if err != nil {
			return err
		}
		for _, notice := range comments(string(data)) {
			if isLegal(notice) && !goHeader.MatchString(notice) {
				c.found(notice, c.path(source))
			}
		}
	}
	return nil
}

// comments returns the comments of a file in Go, assembly or a script. Lines of comments
// that follow each other are one.
func comments(source string) []string {
	var found []string
	var current strings.Builder
	end := func() {
		if current.Len() > 0 {
			found = append(found, current.String())
			current.Reset()
		}
	}
	block := false
	for line := range strings.Lines(source) {
		trimmed := strings.TrimLeft(line, " \t")
		switch {
		case block || strings.HasPrefix(trimmed, "/*"):
			if !block {
				end()
			}
			current.WriteString(line)
			if block = !strings.Contains(line, "*/"); !block {
				end()
			}
		case strings.HasPrefix(trimmed, "//") || strings.HasPrefix(trimmed, "#"):
			current.WriteString(strings.TrimPrefix(strings.TrimLeft(trimmed, "/#"), " "))
		default:
			end()
		}
	}
	end()
	return found
}

func isLegal(comment string) bool {
	comment = strings.ToLower(comment)
	return slices.ContainsFunc([]string{"copyright", "license", "licence", "redistribut", "permission is"}, func(word string) bool {
		return strings.Contains(comment, word)
	})
}

func (c *component) found(body, path string) *text {
	body = strings.Trim(body, "\n")
	i := slices.IndexFunc(c.texts, func(t *text) bool { return t.body == body })
	if i < 0 {
		i = len(c.texts)
		c.texts = append(c.texts, &text{body: body})
	}
	t := c.texts[i]
	if !slices.Contains(t.files, path) {
		t.files = append(t.files, path)
	}
	return t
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
