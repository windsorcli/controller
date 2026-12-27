// Command suite checks the reports of Chainsaw against the list of the tests
// that are expected to fail.
package main

import (
	"os"

	"github.com/windsorcli/controller/tests/e2e/internal/suite"
)

func main() {
	os.Exit(suite.Run(os.Args[1:], os.Stdout, os.Stderr))
}
