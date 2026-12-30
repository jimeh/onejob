package ssh

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/pem"
	"os"
	"path/filepath"
	"testing"

	gossh "golang.org/x/crypto/ssh"
)

func TestKeyFile(t *testing.T) {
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

	t.Run("created and loaded again", func(t *testing.T) {
		dir := t.TempDir()
		name := filepath.Join(dir, "key")
		first, err := New(Config{KeyFile: name})
		if err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(name)
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode(); got != 0o600 {
			t.Errorf("mode = %v, want 0600", got)
		}
		if entries, _ := os.ReadDir(dir); len(entries) != 1 {
			t.Errorf("%d files, want only the key", len(entries))
		}
		second, err := New(Config{KeyFile: name})
		if err != nil {
			t.Fatal(err)
		}
		if !first.key.Equal(second.key) {
			t.Error("another key after loading it again")
		}
	})

	t.Run("behind a symbolic link", func(t *testing.T) {
		dir := t.TempDir()
		target, link := filepath.Join(dir, "target"), filepath.Join(dir, "link")
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
		if _, err := New(Config{KeyFile: link}); err == nil {
			t.Error("no error although the link is broken")
		}
		if err := os.WriteFile(target, []byte(valid), 0o400); err != nil {
			t.Fatal(err)
		}
		if _, err := New(Config{KeyFile: link}); err != nil {
			t.Error(err)
		}
	})

	for name, tt := range map[string]struct {
		content string
		mode    os.FileMode
	}{
		"readable by the group": {valid, 0o640},
		"readable by others":    {valid, 0o604},
		"garbage":               {"garbage", 0o600},
		"empty":                 {"", 0o600},
		"not Ed25519":           {encode(gossh.MarshalPrivateKey(ecdsaKey, "")), 0o600},
		"with a passphrase": {
			encode(gossh.MarshalPrivateKeyWithPassphrase(ed25519Key, "", []byte("passphrase"))), 0o600,
		},
	} {
		t.Run(name, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "key")
			if err := os.WriteFile(file, []byte(tt.content), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(file, tt.mode); err != nil { // without the umask
				t.Fatal(err)
			}
			if _, err := New(Config{KeyFile: file}); err == nil {
				t.Error("no error")
			}
			if got, err := os.ReadFile(file); err != nil || string(got) != tt.content {
				t.Errorf("the file was changed (error: %v)", err)
			}
		})
	}

	t.Run("directory", func(t *testing.T) {
		if _, err := New(Config{KeyFile: t.TempDir()}); err == nil {
			t.Error("no error")
		}
	})
}
