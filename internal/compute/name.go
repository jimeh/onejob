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

// InstallationTag returns the tag of a onejob installation, which its public SSH key
// identifies: the 32 bytes of an Ed25519 key. It has 16 characters, because two
// installations with the same tag would delete the machines of each other. Providers
// mark machines with it, so it must stay compatible.
func InstallationTag(publicKey []byte) string { return shorten(publicKey, 10) }

// tag shortens a name to 8 characters that every service accepts in the name of a
// machine.
func tag(name string) string { return shorten([]byte(name), 5) }

// shorten returns the start of a hash, with 8 characters for 5 bytes.
func shorten(data []byte, bytes int) string {
	sum := sha256.Sum256(data)
	return strings.ToLower(base32.StdEncoding.EncodeToString(sum[:bytes]))
}
