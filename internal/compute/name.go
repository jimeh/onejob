package compute

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base32"
	"regexp"
	"strings"
)

// A name has the form onejob-<config tag>-<set tag>-<random>. Machines are
// recognized by it after an upgrade, so the format must stay compatible.
var namePattern = regexp.MustCompile(`^onejob-([a-z2-7]{8})-([a-z2-7]{8})-[a-z2-7]{12}$`)

// NewName returns a unique name for a machine of the compute config and the
// runner set that have these tags.
func NewName(configTag, setTag string) string {
	return "onejob-" + configTag + "-" + setTag + "-" + strings.ToLower(rand.Text()[:12])
}

// ParseName returns the tags in the name of a machine. It accepts nothing but the
// complete format.
func ParseName(name string) (configTag, setTag string, ok bool) {
	match := namePattern.FindStringSubmatch(name)
	if match == nil {
		return "", "", false
	}
	return match[1], match[2], true
}

// IsName reports whether a machine with that name belongs to the compute config.
// A provider can use it if its service shows nothing but the name of a machine.
func IsName(config, name string) bool {
	tag, _, ok := ParseName(name)
	return ok && tag == ConfigTag(config)
}

// ConfigTag returns the tag of the compute config with that name.
func ConfigTag(config string) string { return tag(config) }

// SetTag returns the tag of a runner set. Runner sets of two jobs providers can
// have the same name.
func SetTag(jobsProvider, runnerSet string) string {
	return tag(jobsProvider + "\x00" + runnerSet)
}

// tag shortens a name to 8 characters that every service accepts in the name of a
// machine.
func tag(name string) string {
	sum := sha256.Sum256([]byte(name))
	return strings.ToLower(base32.StdEncoding.EncodeToString(sum[:5]))
}
