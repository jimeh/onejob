package ssh

import (
	"crypto/ed25519"
	"crypto/hkdf"
	"crypto/sha256"
	"encoding/pem"
	"errors"
	"fmt"

	gossh "golang.org/x/crypto/ssh"
)

// hostKeyInfo must not change, or onejob cannot reach the machines that exist.
const hostKeyInfo = "onejob ssh host key v1 "

// hostKey returns the host key of the machine with that name. It is derived from
// the key of onejob, so it is known after a restart without storing it. Knowing
// one host key does not help to find another one.
func (p *Provider) hostKey(name string) (ed25519.PrivateKey, error) {
	seed, err := hkdf.Key(sha256.New, p.key.Seed(), nil, hostKeyInfo+name, ed25519.SeedSize)
	if err != nil {
		return nil, fmt.Errorf("ssh: derive the host key: %w", err)
	}
	return ed25519.NewKeyFromSeed(seed), nil
}

// PublicKey returns the public key of onejob, which identifies the installation.
func (p *Provider) PublicKey() ed25519.PublicKey {
	public, _ := p.key.Public().(ed25519.PublicKey) // It always is one.
	return public
}

// parseKey reads the key of onejob. The causes are not part of the errors, because
// they could quote what is in its place.
func parseKey(text string) (ed25519.PrivateKey, error) {
	parsed, err := gossh.ParseRawPrivateKey([]byte(text))
	if _, ok := errors.AsType[*gossh.PassphraseMissingError](err); ok {
		return nil, errors.New("ssh: the key has a passphrase, but onejob cannot ask for it")
	}
	key, ok := parsed.(*ed25519.PrivateKey)
	if err != nil || !ok {
		return nil, errors.New("ssh: the key is not a private Ed25519 key in the format of OpenSSH")
	}
	// New machines would let nobody in, because they get the wrong public key.
	if !key.Equal(ed25519.NewKeyFromSeed(key.Seed())) {
		return nil, errors.New("ssh: the public part of the key does not belong to its private part")
	}
	return *key, nil
}

func marshalKey(key ed25519.PrivateKey) ([]byte, error) {
	block, err := gossh.MarshalPrivateKey(key, "onejob")
	if err != nil {
		return nil, err
	}
	return pem.EncodeToMemory(block), nil
}
