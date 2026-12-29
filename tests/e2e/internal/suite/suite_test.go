package suite

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
)

func result(name, status string, steps ...Step) Result {
	return Result{Name: name, Status: status, Steps: steps}
}

func TestCheck(t *testing.T) {
	t.Parallel()
	suite := Suite{Tests: []string{"built", "missing"}, Pending: []string{"missing"}}
	builtPasses := result("built", passed, Step{"apply", passed})
	missingFails := result("missing", failed, Step{"set up", passed}, Step{"wait for the run", failed}, Step{"cleanup (set up)", passed})

	tests := map[string]struct {
		results []Result
		partial bool
		want    []string
	}{
		"as expected": {
			results: []Result{builtPasses, missingFails},
		},
		"a pending test passes": {
			results: []Result{builtPasses, result("missing", passed)},
			want:    []string{"missing passes. Remove it from the pending list."},
		},
		"a test that is not pending fails": {
			results: []Result{result("built", failed, Step{"apply", failed}), missingFails},
			want:    []string{`built failed at the step "apply", and it is not in the pending list.`},
		},
		"a test did not run": {
			results: []Result{missingFails},
			want:    []string{"built did not run: no report has it."},
		},
		"a pending test did not run": {
			results: []Result{builtPasses},
			want:    []string{"missing did not run: no report has it."},
		},
		"a test did not run in a partial run": {
			results: []Result{missingFails},
			partial: true,
		},
		"no test ran in a partial run": {
			partial: true,
			want:    []string{"No test ran."},
		},
		"a skipped test": {
			results: []Result{builtPasses, result("missing", skipped)},
			want:    []string{"missing did not run: Chainsaw skipped it."},
		},
		"a pending test fails in its set-up": {
			results: []Result{builtPasses, result("missing", failed, Step{"set up: hand off", failed})},
			want:    []string{`missing is pending, and it failed at the step "set up: hand off", which must pass.`},
		},
		"a pending test does not clean up": {
			results: []Result{builtPasses, result("missing", failed, Step{"wait for the run", failed}, Step{"cleanup (set up)", failed})},
			want:    []string{`missing did not remove what it made: the step "cleanup (set up)" failed.`},
		},
		"a pending test fails outside of its steps": {
			results: []Result{builtPasses, result("missing", failed)},
			want:    []string{"missing failed outside of its steps."},
		},
		"a step with no name": {
			results: []Result{result("built", failed, Step{"", failed}), missingFails},
			want:    []string{`built failed at the step "(no name)", and it is not in the pending list.`},
		},
		"two results": {
			results: []Result{builtPasses, builtPasses, missingFails},
			want:    []string{"built has more than one result."},
		},
		"an unknown test": {
			results: []Result{builtPasses, missingFails, result("other", passed)},
			want:    []string{"other has a result, and there is no test with that name."},
		},
		"an unknown status": {
			results: []Result{builtPasses, result("missing", "")},
			want:    []string{`missing has the unknown status "".`},
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got := suite.Check(test.results, test.partial)
			if diff := cmp.Diff(test.want, got.Problems); diff != "" {
				t.Errorf("problems (-want +got):\n%s", diff)
			}
		})
	}
}

// write makes a suite with the tests built and missing in a new folder.
func write(t *testing.T, pending string, results ...Result) []string {
	t.Helper()
	dir := t.TempDir()
	for _, name := range []string{"built", "missing"} {
		if err := os.MkdirAll(filepath.Join(dir, "tests", name), 0o750); err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(dir, "tests", name, testFile), "metadata:\n  name: "+name+"\n")
	}
	report, err := json.Marshal(map[string]any{"tests": results})
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(dir, "report.json"), string(report))
	writeFile(t, filepath.Join(dir, "pending.yaml"), pending)
	return []string{
		"--tests", filepath.Join(dir, "tests"),
		"--pending", filepath.Join(dir, "pending.yaml"),
		filepath.Join(dir, "report.json"),
	}
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestRun(t *testing.T) {
	t.Parallel()
	built := result("built", passed)
	missing := result("missing", failed, Step{"wait for the run", failed})

	tests := map[string]struct {
		pending string
		results []Result
		code    int
		want    string
	}{
		"as expected":              {"# A comment\n- missing\n", []Result{built, missing}, 0, "Problems: 0"},
		"the step that fails":      {"- missing\n", []Result{built, missing}, 0, "missing: wait for the run"},
		"a pending test passes":    {"- built\n- missing\n", []Result{built, missing}, 1, "built passes."},
		"a name with no test":      {"- missing\n- renamed\n", []Result{built, missing}, 1, "renamed, and there is no test"},
		"a name two times":         {"- missing\n- missing\n", []Result{built, missing}, 1, "missing more than one time"},
		"an empty list":            {"[]\n", []Result{built, missing}, 1, `missing failed at the step "wait for the run"`},
		"a list that is not names": {"missing: true\n", []Result{built, missing}, 1, "not a list of test names"},
		"an empty report":          {"- missing\n", nil, 1, "No test ran."},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var out bytes.Buffer
			if code := Run(write(t, test.pending, test.results...), &out, &out); code != test.code {
				t.Errorf("exit code %d, want %d", code, test.code)
			}
			if !strings.Contains(out.String(), test.want) {
				t.Errorf("the output does not have %q:\n%s", test.want, out.String())
			}
		})
	}
}

func TestRunMustPass(t *testing.T) {
	t.Parallel()
	built := result("built", passed)
	bootstrapFails := result("missing", failed, Step{"bootstrap a context", failed})
	laterFails := result("missing", failed, Step{"bootstrap a context", passed}, Step{"wait for the run", failed})

	tests := map[string]struct {
		flags  []string
		result Result
		code   int
		want   string
	}{
		"the step fails":                  {[]string{"--must-pass", "bootstrap"}, bootstrapFails, 1, `it failed at the step "bootstrap a context", which must pass.`},
		"a later step fails":              {[]string{"--must-pass", "bootstrap"}, laterFails, 0, "missing: wait for the run"},
		"the step fails without the flag": {nil, bootstrapFails, 0, "missing: bootstrap a context"},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var out bytes.Buffer
			args := append(test.flags, write(t, "- missing\n", built, test.result)...)
			if code := Run(args, &out, &out); code != test.code {
				t.Errorf("exit code %d, want %d", code, test.code)
			}
			if !strings.Contains(out.String(), test.want) {
				t.Errorf("the output does not have %q:\n%s", test.want, out.String())
			}
		})
	}
}

func TestRunRefuses(t *testing.T) {
	t.Parallel()
	tests := map[string]struct {
		change func(t *testing.T, dir string)
		want   string
	}{
		"no report": {
			change: func(t *testing.T, dir string) {
				if err := os.Remove(filepath.Join(dir, "report.json")); err != nil {
					t.Fatal(err)
				}
			},
			want: "no such file",
		},
		"a cut report": {
			change: func(t *testing.T, dir string) {
				writeFile(t, filepath.Join(dir, "report.json"), `{"tests": [`)
			},
			want: "not a report of Chainsaw",
		},
		"a folder with another name": {
			change: func(t *testing.T, dir string) {
				writeFile(t, filepath.Join(dir, "tests", "built", testFile), "metadata:\n  name: other\n")
			},
			want: `the test has the name "other" and its folder has the name "built"`,
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			args := write(t, "- missing\n", result("built", passed))
			test.change(t, filepath.Dir(args[len(args)-1]))
			var out bytes.Buffer
			if code := Run(args, &out, &out); code != 1 {
				t.Errorf("exit code %d, want 1", code)
			}
			if !strings.Contains(out.String(), test.want) {
				t.Errorf("the output does not have %q:\n%s", test.want, out.String())
			}
		})
	}

	var out bytes.Buffer
	if code := Run(nil, &out, &out); code != 2 {
		t.Errorf("exit code %d with no report, want 2", code)
	}
}
