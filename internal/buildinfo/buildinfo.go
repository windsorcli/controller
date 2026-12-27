// Package buildinfo has the version that the linker stamps into each binary.
package buildinfo

import "fmt"

// Version and Commit identify the build. Release builds set them with -ldflags.
var (
	Version = "dev"
	Commit  = "unknown"
)

// Line is what the program name prints for --version.
func Line(name string) string {
	return fmt.Sprintf("%s %s (%s)", name, Version, Commit)
}
