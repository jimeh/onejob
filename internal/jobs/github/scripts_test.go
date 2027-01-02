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
mkdir -p /home/runner/bin /opt/hostedtoolcache
touch /home/runner/{old,.old,bin/old} /opt/hostedtoolcache/old
[[ $NO_DOCKER ]] || cp /test/docker /usr/local/bin/
: >/run/docker.sock
chgrp 988 /run/docker.sock
echo input | bash /test/script
status=$?
cat /tmp/calls
[[ ! -e /tmp/note ]] || echo "note: $(cat /tmp/note)"
echo "files at the end:" $(find /home/runner /opt/hostedtoolcache -type f | sort)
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
[[ $* != */run.sh* || -z $(cat) ]] || echo "the runner has input" >>/tmp/calls
[[ -z $FAIL || $* != *"$FAIL"* ]] || exit 1
if [[ $* == *"cp -a"* ]]; then
  echo "files before the copy:" $(find /home/runner /opt/hostedtoolcache -type f) >>/tmp/calls
  touch /home/runner/new /opt/hostedtoolcache/new
fi
[[ $* != "image inspect --format {{.Created}} "* ]] || echo 2026-01-02T03:04:05.678Z
[[ $* != *"/run.sh --version" ]] || printf 'some log\n%s\nExiting runner...\n' "${VERSION-2.339.1}"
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
		made   = "docker image inspect --format {{.Created}} " + DefaultImage
		copied = "cp -a /home/runner/. "
		starts = " " + DefaultImage + " /home/runner/run.sh --version"
		broken = "the runner in the image does not start\n"
	)
	for name, tt := range map[string]struct {
		env    []string
		calls  []string
		output string // the end of what the script writes
		note   string
		status string
	}{
		"with Docker": {
			calls:  []string{stop, wait, wait, pull, made, copied, starts},
			output: "some log\n2.339.1\nExiting runner...\n",
			status: "0",
		},
		"without Docker": {
			env: []string{"NO_DOCKER=1"},
			calls: []string{
				stop, wait, wait, "apt-get update", "apt-get install -y", pull, made, copied, starts,
			},
			status: "0",
		},
		"with a note": {
			env:    []string{"ONEJOB_NOTE=/tmp/note"},
			calls:  []string{stop, wait, wait, pull, made, copied, starts},
			note:   "2026-01-02T03:04:05.678Z",
			status: "0",
		},
		"image cannot be inspected": {
			env:    []string{"ONEJOB_NOTE=/tmp/note", "FAIL=image inspect"},
			calls:  []string{stop, wait, wait, pull, made, copied, starts},
			status: "0",
		},
		"image cannot be pulled": {
			env:    []string{"FAIL=pull -q"},
			calls:  []string{stop, wait, wait, pull},
			status: "1",
		},
		"image has no files": {
			env:    []string{"FAIL=cp -a"},
			calls:  []string{stop, wait, wait, pull, made, copied},
			status: "1",
		},
		"container of the runner does not start": {
			env:    []string{"FAIL=--version"},
			calls:  []string{stop, wait, wait, pull, made, copied, starts},
			output: broken,
			status: "1",
		},
		// These end without an error.
		"runner refuses to start": {
			env:    []string{"VERSION=Must not run interactively with sudo"},
			calls:  []string{stop, wait, wait, pull, made, copied, starts},
			output: "some log\nMust not run interactively with sudo\nExiting runner...\n" + broken,
			status: "1",
		},
		"runner has no version": {
			env:    []string{"VERSION="},
			calls:  []string{stop, wait, wait, pull, made, copied, starts},
			output: broken,
			status: "1",
		},
		"version only in the log": {
			env:    []string{"VERSION=Version: 2.339.1"},
			calls:  []string{stop, wait, wait, pull, made, copied, starts},
			output: broken,
			status: "1",
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFake(t)
			out := runScript(t, f.provider(f.config()).SetupScript("small"), tt.env...)
			wantCalls(t, out, tt.calls...)
			if written, _, _ := strings.Cut(out, "call: "); !strings.HasSuffix(written, tt.output) {
				t.Errorf("output of the script:\n%s\nwant at its end:\n%s", written, tt.output)
			}
			_, note, _ := strings.Cut(out, "\nnote: ")
			if note, _, _ = strings.Cut(note, "\n"); note != tt.note {
				t.Errorf("note = %q, want %q", note, tt.note)
			}
			if strings.Contains(out, "the runner has input") {
				t.Error("the runner has input")
			}
			if !strings.HasSuffix(out, "\nAPT::Periodic::Enable \"0\";\nexit status "+tt.status+"\n") {
				t.Errorf("want the setting of apt and exit status %s:\n%s", tt.status, out)
			}
		})
	}
}

// A template can have files from an older image.
func TestRunnerFiles(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct {
		script func(p *Provider) string
		want   string // the files at the end
	}{
		"setup":    {func(p *Provider) string { return p.SetupScript("small") }, " /home/runner/new /opt/hostedtoolcache/new"},
		"template": {func(p *Provider) string { return p.TemplateScript("small") }, ""},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFake(t)
			out := runScript(t, tt.script(f.provider(f.config())))
			for _, want := range []string{
				"\nfiles before the copy:\n", "/home/runner/run.sh --version\n",
				"\nfiles at the end:" + tt.want + "\n", "\nexit status 0\n",
			} {
				if !strings.Contains(out, want) {
					t.Errorf("output:\n%s\nwant %q in it", out, want)
				}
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
	for _, argument := range []string{
		"--network host",
		"-v /var/run/docker.sock:/var/run/docker.sock",
		"-v /home/runner:/home/runner",
		"-v /tmp:/tmp",
		"-v /opt/hostedtoolcache:/opt/hostedtoolcache",
	} {
		if !strings.Contains(out, " "+argument+" ") {
			t.Errorf("the container of the runner has no %q:\n%s", argument, out)
		}
	}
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
