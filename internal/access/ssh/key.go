package ssh

import (
	"crypto/ed25519"
	"crypto/hkdf"
	"crypto/sha256"
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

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

// loadKey reads the key file, or creates it if there is none.
func loadKey(name string) (ed25519.PrivateKey, error) {
	info, err := os.Stat(name)
	if errors.Is(err, fs.ErrNotExist) {
		// A link to nowhere may be a secret that is not mounted yet.
		if _, err := os.Lstat(name); err == nil {
			return nil, fmt.Errorf("%s is a broken symbolic link", name)
		}
		return createKey(name)
	}
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", name)
	}
	if info.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("%s has mode %#o, but only its owner may have access", name, info.Mode().Perm())
	}

	data, err := os.ReadFile(name)
	if err != nil {
		return nil, err
	}
	parsed, err := gossh.ParseRawPrivateKey(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	key, ok := parsed.(*ed25519.PrivateKey)
	if !ok {
		return nil, fmt.Errorf("%s is not an Ed25519 key in the format of OpenSSH", name)
	}
	// New machines would let nobody in, because they get the wrong public key.
	if !key.Equal(ed25519.NewKeyFromSeed(key.Seed())) {
		return nil, fmt.Errorf("%s has a public key that does not belong to its private key", name)
	}
	return *key, nil
}

func createKey(name string) (ed25519.PrivateKey, error) {
	_, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		return nil, err
	}
	data, err := marshalKey(key)
	if err != nil {
		return nil, err
	}

	// The key must survive a crash from here on, because machines depend on it.
	dir := filepath.Dir(name)
	f, err := os.CreateTemp(dir, filepath.Base(name)+".*") // mode 0600
	if err != nil {
		return nil, err
	}
	defer os.Remove(f.Name()) //nolint:errcheck // it is gone after the rename
	_, err = f.Write(data)
	if err := errors.Join(err, f.Sync(), f.Close()); err != nil {
		return nil, err
	}
	if err := os.Rename(f.Name(), name); err != nil {
		return nil, err
	}
	d, err := os.Open(dir)
	if err != nil {
		return nil, err
	}
	if err := errors.Join(d.Sync(), d.Close()); err != nil {
		return nil, err
	}
	return key, nil
}

func marshalKey(key ed25519.PrivateKey) ([]byte, error) {
	block, err := gossh.MarshalPrivateKey(key, "onejob")
	if err != nil {
		return nil, err
	}
	return pem.EncodeToMemory(block), nil
}
