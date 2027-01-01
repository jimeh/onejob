package ssh

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/pem"
	"net/netip"
	"strings"
	"testing"

	gossh "golang.org/x/crypto/ssh"
)

var everyone = []netip.Prefix{netip.MustParsePrefix("0.0.0.0/0")}

func TestAllowedSources(t *testing.T) {
	for name, sources := range map[string][]netip.Prefix{
		"none":           nil,
		"invalid":        {everyone[0], {}},
		"IPv4-mapped":    {netip.MustParsePrefix("::ffff:192.0.2.0/120")},
		"with host bits": {netip.MustParsePrefix("192.0.2.5/24")},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := New(Config{Key: newKey(t), AllowedSources: sources}); err == nil {
				t.Error("no error")
			}
		})
	}
}

func TestKey(t *testing.T) {
	encode := func(block *pem.Block, err error) string {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return string(pem.EncodeToMemory(block))
	}
	_, ed25519Key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	ecdsaKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	valid := encode(gossh.MarshalPrivateKey(ed25519Key, ""))
	inconsistent := bytes.Clone(ed25519Key)
	inconsistent[ed25519.SeedSize] ^= 1 // The public key starts here.

	for name, tt := range map[string]struct{ key, want string }{
		"valid":                    {valid, ""},
		"without a last line feed": {strings.TrimSpace(valid), ""},

		"garbage":     {"canary", "not a private Ed25519 key"},
		"a PEM block": {"-----BEGIN canary-----\nAAAA\n-----END canary-----\n", "not a private Ed25519 key"},
		"empty":       {"", "not a private Ed25519 key"},
		"not Ed25519": {encode(gossh.MarshalPrivateKey(ecdsaKey, "")), "not a private Ed25519 key"},
		"with another public key": {
			encode(gossh.MarshalPrivateKey(ed25519.PrivateKey(inconsistent), "")), "does not belong",
		},
		"with a passphrase": {
			encode(gossh.MarshalPrivateKeyWithPassphrase(ed25519Key, "", []byte("canary"))), "has a passphrase",
		},
	} {
		t.Run(name, func(t *testing.T) {
			p, err := New(Config{Key: tt.key, AllowedSources: everyone})
			switch {
			case tt.want == "" && (err != nil || !p.key.Equal(ed25519Key)):
				t.Errorf("error = %v, want a provider with the key", err)
			case tt.want != "" && (err == nil || !strings.Contains(err.Error(), tt.want)):
				t.Errorf("error = %v, want %q", err, tt.want)
			case err != nil && strings.Contains(err.Error(), "canary"):
				t.Errorf("the error has a part of the key: %v", err)
			}
		})
	}
}

// The expected key must never change. Machines that exist have the host key that
// an older version of onejob derived, and nothing else can tell it which one to
// expect.
func TestHostKey(t *testing.T) {
	p := &Provider{key: ed25519.NewKeyFromSeed([]byte("0123456789abcdef0123456789abcdef"))}
	key, err := p.hostKey("onejob-machine-1")
	if err != nil {
		t.Fatal(err)
	}
	got, err := authorizedKey(key)
	if err != nil {
		t.Fatal(err)
	}
	if want := "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOh9Uhitn8Avwz5XyDNt9oeKbGy4mUD7UPC+AUFhTwlD"; got != want {
		t.Errorf("host key = %q, want %q", got, want)
	}
}
