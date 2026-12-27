// Package buildinfo carries the version that the linker stamps into each
// binary, and the command line that the binaries share.
package buildinfo

import (
	"errors"
	"flag"
	"fmt"
	"io"
)

// Version and Commit identify the build. Release builds set them with -ldflags.
var (
	Version = "dev"
	Commit  = "unknown"
)

// Run is the command line of the program name, and returns its exit code.
// With --version it prints the build and returns 0. A bad argument returns 2.
// Any other call returns 1, because the program has no function to run.
func Run(name string, args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet(name, flag.ContinueOnError)
	flags.SetOutput(stderr)
	version := flags.Bool("version", false, "print the version and exit")

	switch err := flags.Parse(args); {
	case errors.Is(err, flag.ErrHelp):
		return 0
	case err != nil:
		return 2
	case flags.NArg() > 0:
		_, _ = fmt.Fprintf(stderr, "%s: unexpected argument %q\n", name, flags.Arg(0))
		return 2
	case *version:
		_, _ = fmt.Fprintf(stdout, "%s %s (%s)\n", name, Version, Commit)
		return 0
	}
	_, _ = fmt.Fprintf(stderr, "%s is not implemented yet. Run it with --version to see the build.\n", name)
	return 1
}
