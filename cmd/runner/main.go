// Command runner is the program in a run's container. It starts windsor and
// reports the outcome.
package main

import (
	"os"

	"github.com/windsorcli/controller/internal/kube"
	"github.com/windsorcli/controller/internal/runner"
)

func main() {
	os.Exit(runner.Main(os.Args[1:], os.Stdout, os.Stderr, kube.PlanSecrets))
}
