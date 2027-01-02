package ssh

import (
	"os/exec"
	"strings"
	"testing"
)

// operatorData is the user data of a machine that an operator created. The password is
// "invented".
const operatorData = `#cloud-config
ssh_authorized_keys: [ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOperatorKeyOperatorKeyOperatorKeyOperat operator]
disable_root: false
runcmd:
  - 'echo "root:$(openssl passwd -6 invented)" | chpasswd -e'
  - 'usermod --password "!$(openssl passwd -6 invented)" ubuntu'
  - 'passwd --delete games'
  - 'mkdir /root/.docker && echo invented >/root/.docker/config.json'
`

// bootOperator starts a machine that an operator prepares for a template. The programs in
// /opt/fake are in front of the real ones, because a container is no virtual machine.
func bootOperator(t *testing.T) *machine {
	t.Helper()
	m := newMachine(t, everyone)
	// This runs after the machine stopped.
	t.Cleanup(func() {
		if out, err := exec.Command("docker", "rm", "--force", "--volumes", m.Name).CombinedOutput(); err != nil {
			t.Errorf("%v: %s", err, out)
		}
	})
	m.run(image, operatorData, "")
	m.wait("cloud-init", func() error {
		_, err := m.exec("systemctl is-active cloud-final")
		return err
	})
	m.mustExec("mkdir /opt/fake; ln -s /usr/bin/true /opt/fake/systemd-detect-virt")
	return m
}

// fake puts a program in front of the real one, for prepare.
func (m *machine) fake(name, script string) {
	m.t.Helper()
	m.mustExec("cat >/opt/fake/" + name + " <<'END'\n#!/bin/bash\n" + script +
		"\nEND\nchmod +x /opt/fake/" + name)
}

// prepareCommand runs the template script with the right argument.
const prepareCommand = "bash /run/template.sh $HOSTNAME"

// prepare puts the template script on the machine, and runs a command that calls it.
func (m *machine) prepare(setup, command string) (string, error) {
	m.t.Helper()
	m.mustExec("cat >/run/template.sh <<'END-OF-TEMPLATE'\n" + TemplateScript(setup) + "END-OF-TEMPLATE")
	out, err := exec.Command("docker", "exec", m.Name, "bash", "-c", "PATH=/opt/fake:$PATH; "+command).
		CombinedOutput()
	return string(out), err
}

// wantNotPrepared runs the template script, which must fail and leave the machine on. Its
// output has to end with want.
func (m *machine) wantNotPrepared(setup, command, want string) {
	m.t.Helper()
	out, err := m.prepare(setup, command)
	if err == nil || !strings.HasSuffix(out, want+"\n") {
		m.t.Errorf("error = %v, output = %q, want %q", err, out, want)
	}
	if got := m.mustExec("systemctl list-jobs --no-legend; systemctl is-active poweroff.target || true"); got != "inactive\n" {
		m.t.Errorf("jobs of systemd and state of its target = %q, want no power off", got)
	}
}

// logins returns what the template script removes, and the state of all files near it.
func (m *machine) logins() string {
	m.t.Helper()
	return m.mustExec(`cat /etc/shadow /etc/machine-id /root/.ssh/authorized_keys /root/.docker/config.json
find /etc /root /home /var/lib/cloud /var/lib/dbus -printf '%p %s %T@\n' | sort`)
}

// These share a machine, because a refusal must change nothing.
func TestTemplateNotPrepared(t *testing.T) {
	t.Parallel()
	need(t, buildImage)
	m := bootOperator(t)
	const (
		used   = "onejob used this machine, and a job may have run on it. Use a new machine"
		failed = "onejob: the setup failed with exit status 3. The machine is not ready for a template, " +
			"but you can still log in. Solve the problem and run this again."
	)
	for _, tt := range []struct{ name, before, command, want, after string }{
		{name: "no name", command: "bash /run/template.sh", want: "the only argument must be the host name of the machine to prepare"},
		{
			name: "two names", command: prepareCommand + " $HOSTNAME",
			want: "the only argument must be the host name of the machine to prepare",
		},
		{name: "another machine", command: "bash /run/template.sh other", want: "the host name of this machine is not the one in the argument"},
		{name: "another user", command: "setpriv --reuid=1000 " + prepareCommand, want: "only root can do this"},
		{
			name: "another system", before: "sed -i.old s/24.04/26.04/ /usr/lib/os-release",
			want: "this is not Ubuntu 24.04", after: "mv /usr/lib/os-release.old /usr/lib/os-release",
		},
		{
			name: "no virtual machine", before: "ln -sf /usr/bin/false /opt/fake/systemd-detect-virt",
			want: "this is not a virtual machine", after: "ln -sf /usr/bin/true /opt/fake/systemd-detect-virt",
		},
		{
			name: "a used machine", before: "mkdir /var/lib/onejob",
			want: used, after: "rmdir /var/lib/onejob",
		},
		{
			name: "a used machine without its state", before: "touch /etc/ssh/sshd_config.d/00-onejob.conf",
			want: used, after: "rm /etc/ssh/sshd_config.d/00-onejob.conf",
		},
		{
			name: "the computer of onejob",
			// The command only returns once the program runs.
			before: "cp /usr/bin/sleep /opt/onejob; systemd-run --quiet --unit=daemon -p Type=exec /opt/onejob infinity",
			want:   "onejob runs on this computer. Use a new machine", after: "systemctl stop daemon",
		},
		{
			name: "cloud-init is off", before: "touch /etc/cloud/cloud-init.disabled",
			want: "cloud-init is disabled", after: "rm /etc/cloud/cloud-init.disabled",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if tt.command == "" {
				tt.command = prepareCommand
			}
			m.mustExec(tt.before)
			before := m.logins()
			m.wantNotPrepared("echo setup-began", tt.command, "onejob: "+tt.want+". Nothing was changed.")
			if after := m.logins(); after != before {
				t.Errorf("state:\n%s\nwant it unchanged:\n%s", after, before)
			}
			m.mustExec(tt.after)
		})
	}

	t.Run("failed setup", func(t *testing.T) {
		before := m.logins()
		m.wantNotPrepared("echo some output; exit 3", prepareCommand, "some output\n"+failed)
		if after := m.logins(); after != before {
			t.Errorf("state:\n%s\nwant it unchanged:\n%s", after, before)
		}
	})

	t.Run("failed cleanup", func(t *testing.T) {
		m.fake("cloud-init", `[[ $1 != clean ]] || { echo no space; exit 1; }
exec /usr/bin/cloud-init "$@"`)
		m.wantNotPrepared("", prepareCommand, "no space\nonejob: this failed. "+
			"Do not make a template from this machine. Delete it, and begin with a new one.")
	})
}

func TestTemplate(t *testing.T) {
	t.Parallel()
	need(t, buildImage)
	m := bootOperator(t)
	// The connection is lost in the middle of the cleanup.
	m.fake("cloud-init", `[[ $1 != clean ]] || kill -HUP $PPID
exec /usr/bin/cloud-init "$@"`)
	const (
		machineID = "cat /etc/machine-id"
		hostKeys  = "cut -d ' ' -f 2 /etc/ssh/ssh_host_*.pub"
		passwords = `awk -F : '$2 !~ /^[*!]+$/ { print $1 }' /etc/shadow`
		operator  = "grep -rl OperatorKey /root /home /etc 2>/dev/null || true"
	)
	if got := m.mustExec(passwords + "; " + operator); got != "root\ngames\nubuntu\n/root/.ssh/authorized_keys\n"+
		"/home/ubuntu/.ssh/authorized_keys\n" {
		t.Errorf("accounts with a password and files with the key = %q", got)
	}
	oldID, oldKeys := strings.TrimSpace(m.mustExec(machineID)), m.mustExec(hostKeys)
	if got := strings.TrimSpace(m.mustExec("cat /var/lib/dbus/machine-id")); got != oldID {
		t.Errorf("machine ID of D-Bus = %q, want %q, or this test proves less", got, oldID)
	}

	// Running it again after a setup that failed works. Its command can end with an error
	// the second time, because the machine powers off.
	m.wantNotPrepared("exit 3", prepareCommand, "run this again.")
	out, _ := m.prepare(`set -e
cat # Hangs if it can read anything but the end.
[[ $HOME == /root && $(umask) == 0022 && $PWD == / && ! -v ONEJOB_NOTE ]]
echo "the 'setup' is done"
touch /etc/left-by-setup
`, "export ONEJOB_NOTE=/run/note; "+prepareCommand)
	if !strings.Contains(out, "the 'setup' is done\n") || !strings.Contains(out, "then it powers off") ||
		strings.Contains(out, "this failed") {
		t.Fatalf("output = %q", out)
	}
	m.waitStopped()

	template := image + "-" + m.Name
	t.Cleanup(func() {
		if out, err := exec.Command("docker", "image", "rm", template).CombinedOutput(); err != nil {
			t.Errorf("%v: %s", err, out)
		}
	})
	if out, err := exec.Command("docker", "commit", m.Name, template).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	m = bootImage(t, template, everyone, "[[ -e /etc/left-by-setup ]]", "")
	m.waitIdle(m.provider())
	if got := strings.TrimSpace(m.mustExec(machineID)); got == oldID || len(got) != len(oldID) {
		t.Errorf("machine ID = %q, want another one than %q", got, oldID)
	}
	for key := range strings.Lines(oldKeys) {
		if strings.Contains(m.mustExec(hostKeys), key) {
			t.Errorf("the new machine has the old host key %q", key)
		}
	}
	if got := m.mustExec(passwords + "; " + operator); got != "" {
		t.Errorf("accounts with a password and files with the key of the operator = %q, want none", got)
	}
	if got := m.mustExec("ls -d /root/.docker /var/log/journal/" + oldID +
		" 2>/dev/null; systemctl is-enabled nftables || true"); got != "disabled\n" {
		t.Errorf("old files and state of nftables = %q, want none and disabled", got)
	}
}
