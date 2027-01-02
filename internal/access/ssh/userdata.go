package ssh

import (
	"crypto/ed25519"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	gossh "golang.org/x/crypto/ssh"
)

//go:embed machine/boot.sh
var bootProgram string

//go:embed machine/setup.sh
var setupProgram string

//go:embed machine/template.sh
var templateProgram string

type cloudConfig struct {
	SSHKeys           hostKeys    `json:"ssh_keys"`
	SSHAuthorizedKeys []string    `json:"ssh_authorized_keys"`
	DisableRoot       bool        `json:"disable_root"`
	SSHPasswordAuth   bool        `json:"ssh_pwauth"`
	BootCommands      [][]string  `json:"bootcmd"`
	WriteFiles        []writeFile `json:"write_files"`
	RunCommands       [][]string  `json:"runcmd"`
}

type hostKeys struct {
	Private string `json:"ed25519_private"`
	Public  string `json:"ed25519_public"`
}

type writeFile struct {
	Path        string `json:"path"`
	Owner       string `json:"owner"`
	Permissions string `json:"permissions"`
	Encoding    string `json:"encoding"`
	Content     string `json:"content"`
}

// UserData implements access.Provider. A job can read the user data of its own
// machine, so it holds nothing that helps to reach another one.
func (p *Provider) UserData(name, setup string) (string, error) {
	hostKey, err := p.hostKey(name)
	if err != nil {
		return "", err
	}
	private, err := marshalKey(hostKey)
	if err != nil {
		return "", fmt.Errorf("ssh: host key: %w", err)
	}
	public, err := authorizedKey(hostKey)
	if err != nil {
		return "", err
	}
	client, err := authorizedKey(p.key)
	if err != nil {
		return "", err
	}

	boot := []string{"bash", "-c", bootProgram, "onejob", name, strconv.Itoa(int(p.port))}
	for _, source := range p.sources {
		boot = append(boot, source.String())
	}

	// JSON is also YAML.
	data, err := json.Marshal(cloudConfig{
		SSHKeys:           hostKeys{Private: string(private), Public: public},
		SSHAuthorizedKeys: []string{client},
		BootCommands:      [][]string{boot},
		WriteFiles: []writeFile{{
			Path:        "/var/lib/onejob/setup.sh",
			Owner:       "root:root",
			Permissions: "0600",
			Encoding:    "b64",
			Content:     base64.StdEncoding.EncodeToString([]byte(setup)),
		}},
		RunCommands: [][]string{{"bash", "-c", commonProgram + setupProgram}},
	})
	if err != nil {
		return "", fmt.Errorf("ssh: user data: %w", err)
	}
	return "#cloud-config\n" + string(data) + "\n", nil
}

// TemplateScript returns a script for an operator who makes a disk template by hand. It
// runs setup on a new machine, removes what must not be on a second one, such as keys,
// and powers the machine off. It contains nothing of onejob but setup.
func TemplateScript(setup string) string {
	return "setup=" + quote(setup) + "\n" + templateProgram
}

// authorizedKey returns the public key in the format of authorized_keys.
func authorizedKey(key ed25519.PrivateKey) (string, error) {
	public, err := gossh.NewPublicKey(key.Public())
	if err != nil {
		return "", fmt.Errorf("ssh: %w", err)
	}
	return strings.TrimSpace(string(gossh.MarshalAuthorizedKey(public))), nil
}
