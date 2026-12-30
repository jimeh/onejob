package github

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jimeh/onejob/internal/jobs"
)

// The scripts change the machine that they run on, so they only ever run in a
// container without a network. It has these programs in front of the real ones.
// They write down how they were called.
var fakePrograms = map[string]string{
	// It sets up the machine and runs the script. The input must not get to the
	// runner.
	"run": `export PATH=/test/bin:$PATH
[[ $NO_DOCKER ]] || cp /test/docker /usr/local/bin/
: >/run/docker.sock
chgrp 988 /run/docker.sock
echo input | bash /test/script
status=$?
cat /tmp/calls
echo "$(cat /etc/apt/apt.conf.d/99onejob 2>/dev/null)"
echo "exit status $status"
`,
	"bin/apt-get": `#!/bin/bash
echo "call: apt-get $*" >>/tmp/calls
[[ $1 != install ]] || cp /test/docker /usr/local/bin/
`,
	// No unit exists, except for an upgrade that ends after the first look.
	"bin/systemctl": `#!/bin/bash
echo "call: systemctl $*" >>/tmp/calls
[[ $1 == is-active ]] || exit 5
if [[ -e /tmp/upgraded ]]; then
  echo inactive
  exit 3
fi
touch /tmp/upgraded
echo activating
exit 3
`,
	"docker": `#!/bin/bash
echo "call: docker ${*//$'\n'/ }" >>/tmp/calls
[[ -z $ACTIONS_RUNNER_INPUT_JITCONFIG ]] || echo "environment: $ACTIONS_RUNNER_INPUT_JITCONFIG" >>/tmp/calls
[[ $* != */run.sh || -z $(cat) ]] || echo "the runner has input" >>/tmp/calls
[[ -z $FAIL || $* != *"$FAIL"* ]]
`,
}

// runScript runs a script in a container and returns the output, which ends with
// the calls of the fake programs and the exit status.
func runScript(t *testing.T, script string, env ...string) string {
	t.Helper()
	t.Parallel()
	if out, err := exec.Command("docker", "version").CombinedOutput(); err != nil {
		if os.Getenv("CI") == "" {
			t.Skipf("docker is not available: %v\n%s", err, out)
		}
		t.Fatalf("docker is not available: %v\n%s", err, out)
	}
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	write := func(name, content string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for name, content := range fakePrograms {
		write(name, content)
	}
	write("script", script)

	args := []string{"run", "--rm", "--interactive=false", "--network", "none", "--volume", dir + ":/test:ro"}
	for _, e := range env {
		args = append(args, "--env", e)
	}
	args = append(args, "ubuntu:24.04", "bash", "/test/run")
	out, err := exec.Command("docker", args...).CombinedOutput()
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	return string(out)
}

// wantCalls checks that each call has the text for it, and that there are no more.
func wantCalls(t *testing.T, out string, want ...string) {
	t.Helper()
	var calls []string
	for line := range strings.Lines(out) {
		if strings.HasPrefix(line, "call: ") {
			calls = append(calls, line)
		}
	}
	ok := len(calls) == len(want)
	for i := 0; ok && i < len(want); i++ {
		ok = strings.Contains(calls[i], want[i])
	}
	if !ok {
		t.Errorf("calls:\n%s\nwant calls with:\n%s", strings.Join(calls, ""), strings.Join(want, "\n"))
	}
}

func TestSetupProgram(t *testing.T) {
	t.Parallel()
	const (
		stop   = "systemctl stop apt-daily.service"
		wait   = "systemctl is-active apt-daily-upgrade.service"
		pull   = "docker pull -q " + DefaultImage
		copied = "cp -a /home/runner/. "
		exists = " test -x /home/runner/run.sh"
		starts = " /home/runner/bin/Runner.Listener --version"
	)
	for name, tt := range map[string]struct {
		env    []string
		calls  []string
		status string
	}{
		"with Docker": {
			calls:  []string{stop, wait, wait, pull, copied, exists, starts},
			status: "0",
		},
		"without Docker": {
			env: []string{"NO_DOCKER=1"},
			calls: []string{
				stop, wait, wait, "apt-get update", "apt-get install -y", pull, copied, exists, starts,
			},
			status: "0",
		},
		"image cannot be pulled": {
			env:    []string{"FAIL=pull -q"},
			calls:  []string{stop, wait, wait, pull},
			status: "1",
		},
		"image has no files": {
			env:    []string{"FAIL=cp -a"},
			calls:  []string{stop, wait, wait, pull, copied},
			status: "1",
		},
		"image has no runner": {
			env:    []string{"FAIL=test -x"},
			calls:  []string{stop, wait, wait, pull, copied, exists},
			status: "1",
		},
		"runner does not work": {
			env:    []string{"FAIL=--version"},
			calls:  []string{stop, wait, wait, pull, copied, exists, starts},
			status: "1",
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFake(t)
			out := runScript(t, f.provider(f.config()).SetupScript("small"), tt.env...)
			wantCalls(t, out, tt.calls...)
			if !strings.HasSuffix(out, "\nAPT::Periodic::Enable \"0\";\nexit status "+tt.status+"\n") {
				t.Errorf("want the setting of apt and exit status %s:\n%s", tt.status, out)
			}
		})
	}
}

func TestRunnerProgram(t *testing.T) {
	f := newFake(t)
	f.addScaleSet("small")
	runner, err := f.provider(f.config()).NewRunner(t.Context(), jobs.Queue{RunnerSet: "small", Name: "octo/alpha"}, "onejob-1")
	if err != nil {
		t.Fatal(err)
	}
	out := runScript(t, runner.Script)
	wantCalls(t, out, "--group-add 988 -e ACTIONS_RUNNER_INPUT_JITCONFIG -v")
	config := jitConfig(f.lastID)
	if strings.Count(out, config) != 1 || !strings.Contains(out, "\nenvironment: "+config+"\n") {
		t.Errorf("want the configuration of the runner only in the environment:\n%s", out)
	}
	if !strings.Contains(out, " "+DefaultImage+" /home/runner/run.sh\n") || strings.Contains(out, "the runner has input") {
		t.Errorf("want the runner without input:\n%s", out)
	}
	if !strings.HasSuffix(out, "\nexit status 0\n") {
		t.Errorf("the script failed:\n%s", out)
	}
}
