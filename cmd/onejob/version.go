package main

import (
	"fmt"
	"io"
	"runtime"
	"runtime/debug"
)

// printVersion prints what Go recorded in the build. That is the tag in a release and
// after "go install", and a version made from the commit in a build from a checkout,
// with "+dirty" if files had changed.
func printVersion(_ string, stdout, _ io.Writer) error {
	_, err := fmt.Fprintf(stdout, "onejob %s %s/%s %s\n", version(), runtime.GOOS, runtime.GOARCH, runtime.Version())
	return err
}

func version() string {
	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" {
		return info.Main.Version
	}
	return "(unknown version)"
}
