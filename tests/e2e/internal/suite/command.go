package suite

import (
	"flag"
	"fmt"
	"io"
)

// Run compares the reports in args with the pending list, and prints the
// verdict. It returns 0 when there is no problem, 1 when there is one, and 2
// when the arguments are wrong.
func Run(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("suite", flag.ContinueOnError)
	flags.SetOutput(stderr)
	dir := flags.String("tests", "tests/e2e", "the folder with the tests")
	file := flags.String("pending", "tests/e2e/pending.yaml", "the list of the tests that are expected to fail")
	partial := flags.Bool("partial", false, "compare only the tests that ran")
	mustPass := flags.String("must-pass", "", "the start of the name of one more step that must pass in a pending test")
	flags.Usage = func() {
		_, _ = fmt.Fprintln(stderr, "usage: suite [--partial] [--must-pass <step>] [--tests <folder>] [--pending <file>] <report>...")
		flags.PrintDefaults()
	}
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if flags.NArg() == 0 {
		flags.Usage()
		return 2
	}

	suite, err := Load(*dir, *file)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	suite.MustPass = *mustPass
	results, err := LoadReports(flags.Args()...)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}

	verdict := suite.Check(results, *partial)
	section := func(title string, lines []string) {
		_, _ = fmt.Fprintf(stdout, "%s: %d\n", title, len(lines))
		for _, line := range lines {
			_, _ = fmt.Fprintf(stdout, "  %s\n", line)
		}
	}
	section("Passed", verdict.Passed)
	section("Pending, with the step that fails", verdict.Pending)
	section("Problems", verdict.Problems)
	if len(verdict.Problems) != 0 {
		return 1
	}
	return 0
}
