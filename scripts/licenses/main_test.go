package main

import (
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	mit = "../../LICENSE"
	gpl = `// Copyright Somebody Else
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
`
)

// project is a program for Linux and macOS, with a module that both use, one that only
// macOS uses, and one that only its tests use.
func project(t *testing.T) map[string]string {
	t.Helper()
	license, err := os.ReadFile(mit)
	if err != nil {
		t.Fatal(err)
	}
	return map[string]string{
		// The directory for temporary files can be in a broken Git repository.
		".goreleaser.yaml": "builds: [{main: ., env: [CGO_ENABLED=0], goos: [linux, darwin], goarch: [amd64], flags: [-buildvcs=false]}]",
		"go.mod": `module example.com/app
go 1.27
require (
	example.com/both v1.0.0
	example.com/macos v1.0.0
	example.com/tests v1.0.0
)
replace (
	example.com/both => ./both
	example.com/macos => ./macos
	example.com/tests => ./tests
)`,
		"main.go":               "package main\nimport _ \"example.com/both/inner\"\nfunc main() {}",
		"main_darwin.go":        "package main\nimport _ \"example.com/macos\"",
		"main_test.go":          "package main\nimport _ \"example.com/tests\"",
		"both/go.mod":           "module example.com/both",
		"both/LICENSE":          string(license),
		"both/NOTICE":           "Made by somebody.",
		"both/inner/license.go": "// Copyright Somebody Else\n// It was copied.\n\n// Copyright Another One\n\npackage inner",
		"both/unused/COPYING":   "This license is of code that is not compiled.",
		"both/unused/code.go":   "package unused",
		"macos/go.mod":          "module example.com/macos",
		"macos/license.md":      string(license),
		"macos/license.go":      "package macos",
		"macos/license/doc.go":  "package license",
		"tests/go.mod":          "module example.com/tests",
		"tests/tests.go":        "package tests",
	}
}

func write(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, text := range files {
		file := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestGenerate(t *testing.T) {
	t.Parallel()
	files := project(t)
	dir := write(t, files)
	out, err := generate(dir)
	if err != nil {
		t.Fatal(err)
	}
	got := string(out)
	for _, want := range []string{
		"example.com/both v1.0.0\nLICENSE\n\n" + files["both/LICENSE"],
		"example.com/both v1.0.0\nNOTICE\n\nMade by somebody.\n",
		"example.com/both v1.0.0\ninner/license.go\n\nCopyright Somebody Else\nIt was copied.\n",
		"example.com/macos v1.0.0\nlicense.md\n\n" + files["both/LICENSE"],
		"\nLICENSE\n\nCopyright 2009 The Go Authors.",
		// The runtime of Go has code with another license, which its license file does not have.
		"src/runtime/memmove_amd64.s\n\nDerived from Inferno's",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("it does not have %q", want)
		}
	}
	for _, not := range []string{"example.com/app", "example.com/tests", "not compiled", "OpenSSL", dir} {
		if strings.Contains(got, not) {
			t.Errorf("it has %q", not)
		}
	}
	// Another copy of the project stands for another computer.
	again, err := generate(write(t, files))
	if err != nil {
		t.Fatal(err)
	}
	if string(again) != got {
		t.Error("the same project gives another text")
	}
}

func TestGenerateFails(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		files map[string]string
		want  string
	}{
		"no license": {
			map[string]string{"main.go": "package main\nimport _ \"example.com/tests\"\nfunc main() {}"},
			"example.com/tests v1.0.0: there is no license",
		},
		"an unknown license of a module that only macOS uses": {
			map[string]string{"macos/license.md": "You may look at this."},
			"example.com/macos v1.0.0: the license in license.md is not recognized",
		},
		"another license in the code": {
			map[string]string{"both/inner/license.go": gpl + "\npackage inner"},
			"example.com/both v1.0.0: the license GPL-3.0-or-later in inner/license.go is not one of those allowed",
		},
		"only the name of a license": {
			map[string]string{"both/LICENSE": "https://www.apache.org/licenses/LICENSE-2.0"},
			"example.com/both v1.0.0: LICENSE only refers to the license Apache-2.0, and nothing has its text",
		},
		"licenses in a directory": {
			map[string]string{"both/LICENSES/MIT.txt": "MIT"},
			"LICENSES: is a directory",
		},
		"no platform": {
			map[string]string{".goreleaser.yaml": "builds: [{main: .}]"},
			".goreleaser.yaml has no build with goos and goarch",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			files := project(t)
			maps.Copy(files, test.files)
			_, err := generate(write(t, files))
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Errorf("got the error %v, want %q", err, test.want)
			}
		})
	}
}
