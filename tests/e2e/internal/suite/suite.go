// Package suite compares the results of the Chainsaw tests with the list of
// the tests that are expected to fail.
package suite

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"sigs.k8s.io/yaml"
)

const (
	testFile = "chainsaw-test.yaml"

	// SetUp starts the name of each step that must pass in a pending test too.
	// These steps prepare the cluster, so a failure in one says nothing about
	// the function that the test waits for.
	SetUp = "set up"
)

// Chainsaw gives these names to the steps that remove what a test made.
var cleanupSteps = []string{"cleanup (", "@cleanup"}

// Suite is the tests in a folder and the names in the pending list.
type Suite struct {
	Tests   []string
	Pending []string
	// MustPass starts the name of one more step that must pass in a pending
	// test, as SetUp does. When it is empty, there is no such step.
	MustPass string
}

// Load reads the names of the tests below dir and the pending list in file.
// It refuses a list with a name that has no test.
func Load(dir, file string) (Suite, error) {
	var s Suite
	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.Name() != testFile {
			return err
		}
		name, err := testName(path)
		if err != nil {
			return err
		}
		if folder := filepath.Base(filepath.Dir(path)); name != folder {
			return fmt.Errorf("%s: the test has the name %q and its folder has the name %q", path, name, folder)
		}
		s.Tests = append(s.Tests, name)
		return nil
	})
	if err != nil {
		return Suite{}, err
	}
	if s.Pending, err = LoadPending(file); err != nil {
		return Suite{}, err
	}
	var problems []error
	for i, name := range s.Pending {
		if slices.Contains(s.Pending[:i], name) {
			problems = append(problems, fmt.Errorf("%s has %s more than one time", file, name))
		}
		if !slices.Contains(s.Tests, name) {
			problems = append(problems, fmt.Errorf("%s has %s, and there is no test with that name", file, name))
		}
	}
	return s, errors.Join(problems...)
}

func testName(path string) (string, error) {
	data, err := os.ReadFile(path) // #nosec G304 -- the path is a test in the repository.
	if err != nil {
		return "", err
	}
	var test struct {
		Metadata struct {
			Name string `json:"name"`
		} `json:"metadata"`
	}
	if err := yaml.Unmarshal(data, &test); err != nil {
		return "", fmt.Errorf("%s: %w", path, err)
	}
	return test.Metadata.Name, nil
}

// LoadPending reads the names in the pending list.
func LoadPending(file string) ([]string, error) {
	data, err := os.ReadFile(file) // #nosec G304 -- the caller chooses the list.
	if err != nil {
		return nil, err
	}
	var names []string
	if err := yaml.UnmarshalStrict(data, &names); err != nil {
		return nil, fmt.Errorf("%s is not a list of test names: %w", file, err)
	}
	return names, nil
}

// Result is what Chainsaw reports about one test.
type Result struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	Steps  []Step `json:"steps"`
}

// Step is one step of a test.
type Step struct {
	Name   string `json:"name"`
	Status string `json:"status"`
}

const (
	passed  = "passed"
	failed  = "failed"
	skipped = "skipped"
)

// LoadReports reads the results in the JSON reports of Chainsaw.
func LoadReports(files ...string) ([]Result, error) {
	var results []Result
	for _, file := range files {
		data, err := os.ReadFile(file) // #nosec G304 -- the caller chooses the reports.
		if err != nil {
			return nil, err
		}
		var report struct {
			Tests []Result `json:"tests"`
		}
		if err := json.Unmarshal(data, &report); err != nil {
			return nil, fmt.Errorf("%s is not a report of Chainsaw: %w", file, err)
		}
		results = append(results, report.Tests...)
	}
	return results, nil
}

// Verdict is the comparison of the results with the pending list.
type Verdict struct {
	Passed []string
	// Pending has each pending test that failed, with the step where it failed.
	Pending []string
	// Problems has one sentence for each result that must stop a merge.
	Problems []string
}

// Check compares the results with the suite. A run of the full suite must have
// a result for each test. When partial is true, Check compares only the tests
// that ran.
func (s Suite) Check(results []Result, partial bool) Verdict {
	var v Verdict
	problem := func(format string, args ...any) {
		v.Problems = append(v.Problems, fmt.Sprintf(format, args...))
	}

	seen := map[string]bool{}
	for _, result := range results {
		if seen[result.Name] {
			problem("%s has more than one result.", result.Name)
			continue
		}
		seen[result.Name] = true

		pending := slices.Contains(s.Pending, result.Name)
		step := failedStep(result.Steps, isMain)
		cleanup := failedStep(result.Steps, isCleanup)
		switch {
		case !slices.Contains(s.Tests, result.Name):
			problem("%s has a result, and there is no test with that name.", result.Name)
		case result.Status == skipped:
			problem("%s did not run: Chainsaw skipped it.", result.Name)
		case result.Status == passed && pending:
			problem("%s passes. Remove it from the pending list.", result.Name)
		case result.Status == passed:
			v.Passed = append(v.Passed, result.Name)
		case result.Status != failed:
			problem("%s has the unknown status %q.", result.Name, result.Status)
		case cleanup != "":
			problem("%s did not remove what it made: the step %q failed.", result.Name, cleanup)
		case step == "":
			problem("%s failed outside of its steps.", result.Name)
		case !pending:
			problem("%s failed at the step %q, and it is not in the pending list.", result.Name, step)
		case strings.HasPrefix(step, SetUp), s.MustPass != "" && strings.HasPrefix(step, s.MustPass):
			problem("%s is pending, and it failed at the step %q, which must pass.", result.Name, step)
		default:
			v.Pending = append(v.Pending, fmt.Sprintf("%s: %s", result.Name, step))
		}
	}

	if len(seen) == 0 {
		problem("No test ran.")
	} else if !partial {
		for _, name := range s.Tests {
			if !seen[name] {
				problem("%s did not run: no report has it.", name)
			}
		}
	}
	slices.Sort(v.Passed)
	slices.Sort(v.Pending)
	return v
}

func isCleanup(name string) bool {
	return slices.ContainsFunc(cleanupSteps, func(prefix string) bool { return strings.HasPrefix(name, prefix) })
}

func isMain(name string) bool { return !isCleanup(name) }

func failedStep(steps []Step, match func(string) bool) string {
	for _, step := range steps {
		if step.Status != passed && match(step.Name) {
			if step.Name == "" {
				return "(no name)"
			}
			return step.Name
		}
	}
	return ""
}
