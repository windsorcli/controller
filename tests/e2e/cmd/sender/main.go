// Command sender sends one outcome document to the controller with each of
// several tokens.
package main

import (
	"fmt"
	"os"

	"github.com/windsorcli/controller/tests/e2e/internal/sender"
)

// The kubelet copies this file to the status of the container.
const terminationLog = "/dev/termination-log"

func main() {
	statuses, err := sender.Run(os.Args[1:], os.Getenv, os.Stderr)
	if err == nil {
		err = os.WriteFile(terminationLog, statuses, 0o600) //nolint:gosec // The path is a constant.
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "sender:", err)
		os.Exit(1)
	}
}
