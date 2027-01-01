package compute

import (
	"strings"
	"testing"
)

// Machines are recognized by their names after an upgrade, so these tags must
// never change.
func TestTags(t *testing.T) {
	if got, want := ConfigTag("krystal-london"), "eovz2kam"; got != want {
		t.Errorf("tag of the compute config = %q, want %q", got, want)
	}
	if got, want := SetTag("github", "ubuntu-small-amd64"), "fisyo2ba"; got != want {
		t.Errorf("tag of the runner set = %q, want %q", got, want)
	}
	if SetTag("a", "bc") == SetTag("ab", "c") {
		t.Error("two runner sets have the same tag")
	}
}

// The groups at a service have this tag in their name, and the machines as a mark.
func TestInstallationTag(t *testing.T) {
	key := make([]byte, 32)
	if got, want := InstallationTag(key), "mzuhvlpymk6xo3ep"; got != want {
		t.Errorf("InstallationTag = %q, want %q", got, want)
	}
}

func TestNewName(t *testing.T) {
	config, set := ConfigTag("config"), SetTag("jobs", "set")
	name := NewName(config, set)
	if gotConfig, gotSet, ok := ParseName(name); !ok || gotConfig != config || gotSet != set {
		t.Errorf("ParseName(%q) = %q, %q, %t, want %q, %q", name, gotConfig, gotSet, ok, config, set)
	}
	if !IsName("config", name) {
		t.Errorf("%q is not a name of its compute config", name)
	}
	if IsName("other", name) {
		t.Errorf("%q is a name of another compute config", name)
	}
	if again := NewName(config, set); again == name {
		t.Errorf("%q was made twice", name)
	}
}

func TestParseName(t *testing.T) {
	const valid = "onejob-eovz2kam-fisyo2ba-abcdefgh2345"
	if _, _, ok := ParseName(valid); !ok {
		t.Fatalf("%q was not accepted", valid)
	}
	for name, bad := range map[string]string{
		"empty":             "",
		"only the prefix":   "onejob-",
		"another machine":   "onejob-server",
		"without tags":      "onejob-abcdefgh2345",
		"shorter":           valid[:len(valid)-1],
		"longer":            valid + "a",
		"another domain":    valid + ".example.com",
		"something before":  "x" + valid,
		"line break":        valid + "\n",
		"upper case":        strings.ToUpper(valid),
		"not base32":        strings.Replace(valid, "2345", "0189", 1),
		"short tag":         strings.Replace(valid, "eovz2kam", "eovz2ka", 1),
		"another separator": strings.ReplaceAll(valid, "-", "_"),
	} {
		if _, _, ok := ParseName(bad); ok {
			t.Errorf("%s: %q was accepted", name, bad)
		}
	}
}
