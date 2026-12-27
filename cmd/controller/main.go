// Command controller is the Kubernetes operator that applies the cluster layer
// of a Windsor context from inside the cluster.
package main

import (
	"os"

	"github.com/windsorcli/controller/internal/buildinfo"
)

func main() {
	os.Exit(buildinfo.Run("controller", os.Args[1:], os.Stdout, os.Stderr))
}
