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
		"main.go":               "// Copyright Third Party\n\npackage main\nimport _ \"example.com/both/inner\"\nfunc main() {}",
		"main_darwin.go":        "package main\nimport _ \"example.com/macos\"",
		"main_test.go":          "package main\nimport _ \"example.com/tests\"",
		"both/go.mod":           "module example.com/both",
		"both/LICENSE":          string(license),
		"both/NOTICE":           "Made by somebody.",
		"both/inner/license.go": "// Copyright Somebody Else\n// It was copied.\n\n/*\nCopyright Another One\n*/\n\npackage inner",
		// Its license is that of the module, but the year is only here.
		"both/inner/year.go":        "// Copyright 2018 Example.  All rights reserved.\n// Use of this source code is governed by a BSD-style\n// license that can be found in the LICENSE file.\n\npackage inner",
		"both/inner/embed.go":       "package inner\nimport _ \"embed\"\n//go:embed scripts/run.sh\nvar run string",
		"both/inner/scripts/run.sh": "#!/bin/sh\n\n# Copyright Script Author\n# All rights reserved.\ntrue\n",
		"both/inner/scripts/NOTICE": "The script is from somewhere else.",
		"both/unused/COPYING":       "This license is of code that is not compiled.",
		"both/unused/code.go":       "package unused",
		"macos/go.mod":              "module example.com/macos",
		"macos/license.md":          string(license),
		"macos/license.go":          "package macos",
		"macos/license/doc.go":      "package license",
		"tests/go.mod":              "module example.com/tests",
		"tests/tests.go":            "package tests",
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
		"example.com/both v1.0.0\ninner/license.go\n\n/*\nCopyright Another One\n*/\n",
		"example.com/both v1.0.0\ninner/year.go\n\nCopyright 2018 Example.",
		"example.com/both v1.0.0\ninner/scripts/run.sh\n\nCopyright Script Author\nAll rights reserved.\n",
		"example.com/both v1.0.0\ninner/scripts/NOTICE\n\nThe script is from somewhere else.\n",
		"example.com/app\nmain.go\n\nCopyright Third Party\n",
		"example.com/macos v1.0.0\nlicense.md\n\n" + files["both/LICENSE"],
		"\nLICENSE\n\nCopyright 2009 The Go Authors.",
		// The runtime of Go has code with another license, which its license file does not have.
		"src/runtime/memmove_amd64.s\n\nDerived from Inferno's",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("it does not have %q", want)
		}
	}
	for _, not := range []string{"example.com/tests", "not compiled", "OpenSSL", dir} {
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
	license := project(t)["both/LICENSE"]
	usesTests := "package main\nimport _ \"example.com/tests\"\nfunc main() {}"
	noLicense := "example.com/tests v1.0.0: its main directory has no license that is recognized"
	for name, test := range map[string]struct {
		files map[string]string
		want  string
	}{
		"no license": {
			map[string]string{"main.go": usesTests},
			noLicense,
		},
		"only a license of something else": {
			map[string]string{"main.go": usesTests, "tests/THIRD_PARTY_LICENSES": license},
			noLicense,
		},
		"only a license of a package": {
			map[string]string{
				"main.go":             strings.Replace(usesTests, "tests", "tests/inner", 1),
				"tests/inner/code.go": "package inner", "tests/inner/LICENSE": license,
			},
			noLicense,
		},
		"an unknown license of a module that only macOS uses": {
			map[string]string{"macos/license.md": "You may look at this."},
			"example.com/macos v1.0.0: its main directory has no license that is recognized",
		},
		"another condition": {
			map[string]string{"both/LICENSE": license + "\nCommercial use is prohibited."},
			"example.com/both v1.0.0: LICENSE has a line that is not known: Commercial use is prohibited.",
		},
		"an unknown license of a package": {
			map[string]string{"both/inner/LICENSE": "All rights reserved."},
			"example.com/both v1.0.0: inner/LICENSE has a line that is not known: All rights reserved.",
		},
		"another license in the code": {
			map[string]string{"both/inner/license.go": gpl + "\npackage inner"},
			"example.com/both v1.0.0: the license GPL-3.0-or-later in inner/license.go is not one of those allowed",
		},
		"only the name of another license in the code": {
			map[string]string{"both/inner/license.go": "// SPDX-License-Identifier: MIT OR GPL-3.0-only\n\npackage inner"},
			"example.com/both v1.0.0: the license GPL-3.0-only in inner/license.go is not one of those allowed",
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
