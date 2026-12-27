//go:build unix

package local_test

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/windsorcli/controller/internal/engine"
	"github.com/windsorcli/controller/internal/engine/enginetest"
	"github.com/windsorcli/controller/internal/engine/local"
)

// behaviorVariable makes the test binary act as windsor. Its value is an
// [enginetest.Behavior] in JSON.
const behaviorVariable = "LOCAL_TEST_BEHAVIOR"

// pipeVariable makes the stand-in start a child that writes to the named pipe
// and ignores the signal to stop.
const pipeVariable = "LOCAL_TEST_PIPE"

func TestMain(m *testing.M) {
	if data := os.Getenv(behaviorVariable); data != "" {
		os.Exit(standIn(data))
	}
	os.Exit(m.Run())
}

// standIn is what the test binary does in place of windsor.
func standIn(data string) int {
	var behavior enginetest.Behavior
	if err := json.Unmarshal([]byte(data), &behavior); err != nil {
		return 100
	}
	if pipe := os.Getenv(pipeVariable); pipe != "" {
		child := exec.Command("/bin/sh", "-c", `trap "" TERM; exec >"$1"; echo started; while :; do sleep 1; done`, "child", pipe) //nolint:gosec // The test gives the path.
		if err := child.Start(); err != nil {
			return 101
		}
	}
	if behavior.Hold {
		stopped := make(chan os.Signal, 1)
		signal.Notify(stopped, syscall.SIGTERM)
		<-stopped
		return 143
	}
	if behavior.Outcome != nil {
		path := os.Args[slices.Index(os.Args, "--outcome")+1]
		if err := os.WriteFile(path, behavior.Outcome, 0o600); err != nil { //nolint:gosec // The runner gives the path.
			return 102
		}
	}
	return behavior.ExitCode
}

// behaviors is what each command does, by its name, or by its kind when the name
// is not in the list.
type behaviors struct {
	mu     sync.Mutex
	list   map[string]enginetest.Behavior
	byKind map[engine.CommandKind]enginetest.Behavior
	more   []string
}

func (b *behaviors) prepare(_ context.Context, c engine.Command, behavior enginetest.Behavior) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.list == nil {
		b.list = map[string]enginetest.Behavior{}
	}
	b.list[c.Name] = behavior
	return nil
}

func (b *behaviors) env(c engine.Command) []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	behavior, ok := b.list[c.Name]
	if !ok {
		behavior = b.byKind[c.Kind]
	}
	data, err := json.Marshal(behavior)
	if err != nil {
		panic(err)
	}
	// A program with the race detector sleeps for a second before it exits.
	return append([]string{behaviorVariable + "=" + string(data), "GORACE=atexit_sleep_ms=0"}, b.more...)
}

// newRunner returns a runner that runs this test binary. At the end of the test
// it stops the commands and wants an empty directory.
func newRunner(t *testing.T, exchange engine.Exchange, b *behaviors) *local.Runner {
	t.Helper()
	program, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	runner := local.New(local.Options{
		Exchange: exchange, Program: program, Env: b.env, Dir: dir, Grace: 5 * time.Second,
	})
	t.Cleanup(func() {
		runner.Close()
		entries, err := os.ReadDir(dir)
		if err != nil || len(entries) != 0 {
			t.Errorf("the runner left the files %v: %v", entries, err)
		}
	})
	return runner
}

func TestRunner(t *testing.T) {
	enginetest.TestRunner(t, func(t *testing.T, exchange engine.Exchange) enginetest.RunnerAdapter {
		var b behaviors
		runner := newRunner(t, exchange, &b)
		return enginetest.RunnerAdapter{Open: func() engine.Runner { return runner }, Prepare: b.prepare}
	})
}

// exchange gives one input and drops the outcome.
type exchange struct{ input engine.Input }

func (e exchange) Input(context.Context, engine.CommandRef) (engine.Input, error) {
	return e.input, nil
}

func (e exchange) Outcome(context.Context, engine.CommandRef, engine.Report) error { return nil }

// A child that ignores the signal to stop holds the write end of a pipe. The
// read end reports the end of the file when no process has the pipe open.
func TestStopEndsTheProcessTree(t *testing.T) {
	for name, hold := range map[string]bool{"the command is stopped": true, "the command ends by itself": false} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "pipe")
			if err := syscall.Mkfifo(path, 0o600); err != nil {
				t.Fatal(err)
			}
			b := behaviors{more: []string{pipeVariable + "=" + path}}
			c := engine.Command{Name: "prod-1-plan", Run: "prod-1", Kind: engine.CommandPlan}
			if err := b.prepare(t.Context(), c, enginetest.Behavior{Hold: hold}); err != nil {
				t.Fatal(err)
			}
			// The reader opens the pipe for writing too, so that the open does not
			// wait for the child, and so that a child that dies early does not leave
			// the test waiting for a writer.
			reader, err := os.OpenFile(path, os.O_RDWR, 0) //nolint:gosec // The test made the path.
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = reader.Close() }()

			runner := newRunner(t, exchange{}, &b)
			if _, err := runner.Start(t.Context(), c); err != nil {
				t.Fatal(err)
			}
			if hold {
				if line, err := bufio.NewReader(reader).ReadString('\n'); err != nil || line != "started\n" {
					t.Fatalf("the child wrote %q: %v", line, err)
				}
				if err := runner.Stop(t.Context(), c.Name); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := runner.Wait(t.Context(), c.Name); err != nil {
				t.Fatal(err)
			}
			if err := noWriter(path, reader); err != nil {
				t.Error(err)
			}
		})
	}
}

// noWriter returns an error when a process still has the pipe open for writing.
func noWriter(path string, reader *os.File) error {
	last, err := os.Open(path) //nolint:gosec // The test made the path.
	if err != nil {
		return err
	}
	defer func() { _ = last.Close() }()
	if err := reader.Close(); err != nil {
		return err
	}
	end := make(chan error, 1)
	go func() {
		_, err := io.Copy(io.Discard, last)
		end <- err
	}()
	select {
	case err := <-end:
		return err
	case <-time.After(30 * time.Second):
		return errors.New("a child of the command still runs")
	}
}

func TestCommandReadsItsInput(t *testing.T) {
	input := engine.Input{Document: []byte("the input"), Secrets: engine.Values("the values"), Plan: []byte("the plan")}
	script := filepath.Join(t.TempDir(), "windsor")
	content := `#!/bin/sh
set -e
[ "$2" = --from ] && [ "$4" = --outcome ]
[ "$(cat "$3/input.json")" = "the input" ]
[ "$(cat "$3/secrets.json")" = "the values" ]
if [ "$1" = apply ]; then
  [ "$6" = --plan ] && [ "$(cat "$7")" = "the plan" ]
fi
`
	if err := os.WriteFile(script, []byte(content), 0o700); err != nil { //nolint:gosec // The test runs the file.
		t.Fatal(err)
	}
	runner := local.New(local.Options{Exchange: exchange{input}, Program: script, Dir: t.TempDir()})
	t.Cleanup(runner.Close)
	for _, kind := range []engine.CommandKind{engine.CommandPlan, engine.CommandApply} {
		c := engine.Command{Name: "prod-1-" + string(kind), Run: "prod-1", Kind: kind}
		if _, err := runner.Start(t.Context(), c); err != nil {
			t.Fatal(err)
		}
		status, err := runner.Wait(t.Context(), c.Name)
		if err != nil {
			t.Fatal(err)
		}
		if status.State != engine.StateExited || status.Message != "its exit code is 0" {
			t.Errorf("%s ended with %+v", c.Name, status)
		}
	}
}
