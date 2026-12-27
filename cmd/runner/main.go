// Command runner is the program in a run's container. It starts windsor and
// reports the outcome.
package main

import (
	"os"

	"github.com/windsorcli/controller/internal/buildinfo"
)

func main() {
	os.Exit(buildinfo.Run("runner", os.Args[1:], os.Stdout, os.Stderr))
}
