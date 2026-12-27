package buildinfo

import (
	"strings"
	"testing"
)

func TestRun(t *testing.T) {
	tests := []struct {
		name   string
		args   []string
		code   int
		stdout string
		stderr string
	}{
		{"version prints the stamped build", []string{"--version"}, 0, "tool 1.2.3 (abc1234)\n", ""},
		{"help succeeds", []string{"-h"}, 0, "", "-version"},
		{"unknown flag is a usage error", []string{"--nope"}, 2, "", "nope"},
		{"positional argument is a usage error", []string{"serve"}, 2, "", `unexpected argument "serve"`},
		{"no arguments fails", nil, 1, "", "not implemented"},
	}

	version, commit := Version, Commit
	Version, Commit = "1.2.3", "abc1234"
	t.Cleanup(func() { Version, Commit = version, commit })

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var stdout, stderr strings.Builder

			code := Run("tool", tt.args, &stdout, &stderr)

			if code != tt.code {
				t.Errorf("Run() = %d, want %d", code, tt.code)
			}
			if stdout.String() != tt.stdout {
				t.Errorf("stdout = %q, want %q", stdout.String(), tt.stdout)
			}
			if !strings.Contains(stderr.String(), tt.stderr) {
				t.Errorf("stderr = %q, want it to contain %q", stderr.String(), tt.stderr)
			}
		})
	}
}
