// Command onejob runs each CI job on a fresh machine.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/jimeh/onejob/internal/config"
	"github.com/jimeh/onejob/internal/daemon"
	"github.com/jimeh/onejob/internal/status"
)

const usage = `onejob runs each CI job on a fresh virtual machine.

Usage:

  onejob run --config FILE    Run the daemon until it gets SIGINT or SIGTERM.
                              SIGHUP makes it read the config again.
  onejob check --config FILE  Check the config file without any request.
  onejob status --config FILE [--json]
                              Show what the daemon does that runs with FILE.
  onejob template-script --config FILE --jobs PROVIDER --runner-set NAME
                              Print a script that prepares a new machine for a disk
                              template. This sends no request and changes nothing.
  onejob version              Show the version.
  onejob help                 Show this help.

The name of FILE must end in .yaml, .yml or .toml.
`

// Exit codes.
const (
	exitOK     = 0
	exitFailed = 1
	exitUsage  = 2
)

func main() { os.Exit(execute(os.Args[1:], os.Stdout, os.Stderr)) }

func execute(args []string, stdout, stderr io.Writer) int {
	command, path, err := parseArgs(args)
	switch {
	case errors.Is(err, flag.ErrHelp):
		_, _ = io.WriteString(stdout, usage)
		return exitOK
	case err != nil:
		_, _ = fmt.Fprintf(stderr, "onejob: %v\n\n%s", err, usage)
		return exitUsage
	}

	if err := command(path, stdout, stderr); err != nil {
		for line := range strings.Lines(err.Error()) {
			_, _ = fmt.Fprintf(stderr, "onejob: %s\n", strings.TrimSpace(line))
		}
		return exitFailed
	}
	return exitOK
}

type command func(path string, stdout, stderr io.Writer) error

// parseArgs returns flag.ErrHelp if the user asked for help.
func parseArgs(args []string) (command, string, error) {
	if len(args) == 0 {
		return nil, "", errors.New("the command is missing")
	}
	flags := flag.NewFlagSet("onejob", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	path := flags.String("config", "", "")
	required := []string{"config"}
	var c command
	switch args[0] {
	case "help", "-h", "-help", "--help":
		return nil, "", flag.ErrHelp
	case "version", "-version", "--version":
		if len(args) > 1 {
			return nil, "", fmt.Errorf("unexpected argument %q", args[1])
		}
		return printVersion, "", nil
	case "run":
		c = run
	case "check":
		c = check
	case "status":
		asJSON := flags.Bool("json", false, "")
		c = func(path string, stdout, _ io.Writer) error { return showStatus(path, *asJSON, stdout) }
	case "template-script":
		provider, runnerSet := flags.String("jobs", "", ""), flags.String("runner-set", "", "")
		required = append(required, "jobs", "runner-set")
		c = func(path string, stdout, stderr io.Writer) error {
			return printTemplateScript(path, *provider, *runnerSet, stdout, stderr)
		}
	default:
		return nil, "", fmt.Errorf("unknown command %q", args[0])
	}

	if err := flags.Parse(args[1:]); err != nil {
		return nil, "", err
	}
	if flags.NArg() > 0 {
		return nil, "", fmt.Errorf("unexpected argument %q", flags.Arg(0))
	}
	for _, name := range required {
		if flags.Lookup(name).Value.String() == "" {
			return nil, "", fmt.Errorf("--%s is missing", name)
		}
	}
	return c, *path, nil
}

// load reads the config for a command that ends at once, and shows the warnings.
func load(path string, stderr io.Writer) (config.Config, error) {
	cfg, warnings, err := config.Load(path)
	for _, warning := range warnings {
		_, _ = fmt.Fprintf(stderr, "onejob: warning: %s\n", warning)
	}
	return cfg, err
}

func check(path string, stdout, stderr io.Writer) error {
	cfg, err := load(path, stderr)
	if err != nil {
		return err
	}
	if _, err := daemon.New(cfg, slog.New(slog.DiscardHandler)); err != nil {
		return err
	}
	_, err = fmt.Fprintf(stdout, "%s is valid. This did not test the credentials or any connection.\n", path)
	return err
}

func printTemplateScript(path, provider, runnerSet string, stdout, stderr io.Writer) error {
	cfg, err := load(path, stderr)
	if err != nil {
		return err
	}
	script, err := daemon.TemplateScript(cfg, provider, runnerSet)
	if err != nil {
		return err
	}
	_, err = io.WriteString(stdout, script)
	return err
}

func run(path string, _, stderr io.Writer) error {
	// SIGPIPE would end the process at the next line of the log if nobody reads it
	// anymore. That could cut the creation of a machine in half.
	signal.Ignore(syscall.SIGPIPE)
	// SIGHUP would do the same. One that comes before Run counts too, because the config
	// can have changed after it was read.
	reload := make(chan os.Signal, 1)
	signal.Notify(reload, syscall.SIGHUP)
	// Further signals have no effect, for the same reason. The handler stays until the
	// process ends, because without it a late signal would change the exit status.
	ctx, _ := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)

	log := slog.New(slog.NewTextHandler(stderr, nil))
	cfg, warnings, err := config.Load(path)
	for _, warning := range warnings {
		log.Warn(warning)
	}
	if err != nil {
		return err
	}
	d, err := daemon.New(cfg, log)
	if err != nil {
		return err
	}
	d.Version = version()
	d.Listen = func() (net.Listener, error) {
		socket, err := status.SocketPath(path)
		if err != nil {
			return nil, err
		}
		return status.Listen(socket)
	}
	return d.Run(ctx, reload, func() (config.Config, []string, error) { return config.Load(path) })
}
