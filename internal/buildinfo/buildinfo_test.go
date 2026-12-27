package buildinfo

import "testing"

func TestLine(t *testing.T) {
	version, commit := Version, Commit
	Version, Commit = "1.2.3", "abc1234"
	t.Cleanup(func() { Version, Commit = version, commit })

	if got, want := Line("tool"), "tool 1.2.3 (abc1234)"; got != want {
		t.Errorf("Line() = %q, want %q", got, want)
	}
}
