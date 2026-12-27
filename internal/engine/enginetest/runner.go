package enginetest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"

	"github.com/windsorcli/controller/internal/engine"
)

// Behavior is what the stand-in for windsor does in one command.
type Behavior struct {
	// Outcome is the document that it writes, or nil when it writes none.
	Outcome []byte
	// ExitCode is its exit code.
	ExitCode int
	// Hold makes it run until something stops it.
	Hold bool
}

// RunnerAdapter is the runner to test.
type RunnerAdapter struct {
	// Open returns a runner that shares its commands with each other one that
	// Open returned, as two instances of the controller do.
	Open func() engine.Runner
	// Prepare sets what a command does. The tests call it before Start.
	Prepare func(ctx context.Context, c engine.Command, b Behavior) error
}

// runnerTest is the state of one test.
type runnerTest struct {
	*testing.T
	ctx      context.Context
	exchange *recorder
	runner   engine.Runner
	other    engine.Runner
	prepare  func(ctx context.Context, c engine.Command, b Behavior) error
}

// TestRunner runs the tests of [engine.Runner]. The function open returns an
// adapter with no commands, whose commands talk to the exchange, and cleans up
// with t.Cleanup.
func TestRunner(t *testing.T, open func(t *testing.T, exchange engine.Exchange) RunnerAdapter) {
	for _, test := range []struct {
		name string
		run  func(runnerTest)
	}{
		{"an unknown command is not found", unknownCommand},
		{"a command identifies itself and sends its outcome", outcomeOfCommand},
		{"an exit code reaches the report", failedCommand},
		{"a command with no outcome sends no report", noOutcome},
		{"a command that gets no input is lost", noInput},
		{"a command runs until it ends", runningCommand},
		{"a second start finds the running command", startAgain},
		{"a second start finds the ended command", startAfterEnd},
		{"starts at the same time start one command", concurrentStarts},
		{"two commands have two UIDs", twoCommands},
		{"a stopped command is lost and stays stopped", stoppedCommand},
		{"a command can stop before it gets its input", stopBeforeInput},
		{"a stop of an ended command changes nothing", stopAfterEnd},
		{"a wait ends with its context", canceledWait},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), deadline)
			t.Cleanup(cancel)
			exchange := &recorder{asked: make(chan struct{}, 100)}
			adapter := open(t, exchange)
			test.run(runnerTest{
				T: t, ctx: ctx, exchange: exchange,
				runner: adapter.Open(), other: adapter.Open(), prepare: adapter.Prepare,
			})
		})
	}
}

func unknownCommand(t runnerTest) {
	if _, err := t.runner.Status(t.ctx, "missing-plan"); !errors.Is(err, engine.ErrNotFound) {
		t.Errorf("Status returns %v, want %v", err, engine.ErrNotFound)
	}
	if _, err := t.runner.Wait(t.ctx, "missing-plan"); !errors.Is(err, engine.ErrNotFound) {
		t.Errorf("Wait returns %v, want %v", err, engine.ErrNotFound)
	}
	if err := t.runner.Stop(t.ctx, "missing-plan"); err != nil {
		t.Errorf("Stop returns %v", err)
	}
}

func outcomeOfCommand(t runnerTest) {
	for _, c := range []engine.Command{planCommand("prod-1"), applyCommand("prod-1")} {
		document := []byte(`{"command": "` + string(c.Kind) + `"}` + "\n")
		uid := t.start(c, Behavior{Outcome: document})
		t.wantEnd(c, uid, engine.StateExited)
		t.wantInputs(c, uid, 1)
		t.wantReport(engine.CommandRef{Run: c.Run, Kind: c.Kind, UID: uid}, engine.Report{Document: document})
	}
}

func failedCommand(t runnerTest) {
	c := planCommand("prod-1")
	document := []byte(`{"result":"Failed"}`)
	uid := t.start(c, Behavior{Outcome: document, ExitCode: 1})
	t.wantEnd(c, uid, engine.StateExited)
	t.wantReport(engine.CommandRef{Run: c.Run, Kind: c.Kind, UID: uid}, engine.Report{ExitCode: 1, Document: document})
}

func noOutcome(t runnerTest) {
	c := planCommand("prod-1")
	uid := t.start(c, Behavior{ExitCode: 3})
	t.wantEnd(c, uid, engine.StateExited)
	t.wantInputs(c, uid, 1)
	t.wantNoReport(uid)
}

func noInput(t runnerTest) {
	t.exchange.refuse = true
	c := planCommand("prod-1")
	uid := t.start(c, Behavior{Outcome: []byte("{}")})
	t.wantEnd(c, uid, engine.StateLost)
	t.wantNoReport(uid)
}

func runningCommand(t runnerTest) {
	c := planCommand("prod-1")
	uid := t.start(c, Behavior{Hold: true})
	t.waitForInput()
	t.wantState(c, uid, engine.StateRunning)
	t.stop(c)
	t.wantEnd(c, uid, engine.StateLost)
}

func startAgain(t runnerTest) {
	c := planCommand("prod-1")
	uid := t.start(c, Behavior{Hold: true})
	t.wantStartFinds(c, uid)
	t.waitForInput()
	t.wantStartFinds(c, uid)
	t.wantState(c, uid, engine.StateRunning)
	t.stop(c)
	t.wantEnd(c, uid, engine.StateLost)
	t.wantInputs(c, uid, 1)
}

func startAfterEnd(t runnerTest) {
	c := applyCommand("prod-1")
	uid := t.start(c, Behavior{Outcome: []byte("{}")})
	t.wantEnd(c, uid, engine.StateExited)
	t.wantStartFinds(c, uid)
	t.wantEnd(c, uid, engine.StateExited)
	t.wantInputs(c, uid, 1)
}

func concurrentStarts(t runnerTest) {
	c := applyCommand("prod-1")
	t.must(t.prepare(t.ctx, c, Behavior{Outcome: []byte("{}")}))
	const calls = 8
	uids := make([]string, calls)
	errs := make([]error, calls)
	begin := make(chan struct{})
	var group sync.WaitGroup
	for i := range calls {
		runner := t.runner
		if i%2 == 1 {
			runner = t.other
		}
		group.Go(func() {
			<-begin
			uids[i], errs[i] = runner.Start(t.ctx, c)
		})
	}
	close(begin)
	group.Wait()
	t.must(errors.Join(errs...))
	for _, uid := range uids {
		if uid != uids[0] {
			t.Errorf("the calls return the UIDs %q and %q", uids[0], uid)
		}
	}
	t.wantEnd(c, uids[0], engine.StateExited)
	t.wantInputs(c, uids[0], 1)
}

func twoCommands(t runnerTest) {
	first, second := planCommand("prod-1"), planCommand("prod-2")
	firstUID := t.start(first, Behavior{Outcome: []byte("{}")})
	secondUID := t.start(second, Behavior{Outcome: []byte("{}")})
	if firstUID == secondUID {
		t.Errorf("two commands have the UID %q", firstUID)
	}
	t.wantEnd(first, firstUID, engine.StateExited)
	t.wantEnd(second, secondUID, engine.StateExited)
	t.wantReport(engine.CommandRef{Run: "prod-1", Kind: engine.CommandPlan, UID: firstUID}, engine.Report{Document: []byte("{}")})
	t.wantReport(engine.CommandRef{Run: "prod-2", Kind: engine.CommandPlan, UID: secondUID}, engine.Report{Document: []byte("{}")})
}

func stoppedCommand(t runnerTest) {
	c := planCommand("prod-1")
	uid := t.start(c, Behavior{Hold: true})
	t.waitForInput()
	t.stop(c)
	t.stop(c)
	t.wantEnd(c, uid, engine.StateLost)
	t.wantStartFinds(c, uid)
	t.wantEnd(c, uid, engine.StateLost)
	t.wantInputs(c, uid, 1)
	t.wantNoReport(uid)
}

func stopBeforeInput(t runnerTest) {
	t.exchange.block = make(chan struct{})
	t.Cleanup(func() { close(t.exchange.block) })
	c := planCommand("prod-1")
	uid := t.start(c, Behavior{Outcome: []byte("{}")})
	t.stop(c)
	t.wantEnd(c, uid, engine.StateLost)
	t.wantNoReport(uid)
}

func stopAfterEnd(t runnerTest) {
	c := planCommand("prod-1")
	uid := t.start(c, Behavior{Outcome: []byte("{}")})
	t.wantEnd(c, uid, engine.StateExited)
	t.stop(c)
	t.wantEnd(c, uid, engine.StateExited)
}

func canceledWait(t runnerTest) {
	c := planCommand("prod-1")
	uid := t.start(c, Behavior{Hold: true})
	t.waitForInput()
	ctx, cancel := context.WithCancel(t.ctx)
	cancel()
	if _, err := t.runner.Wait(ctx, c.Name); !errors.Is(err, context.Canceled) {
		t.Errorf("Wait returns %v, want %v", err, context.Canceled)
	}
	t.wantState(c, uid, engine.StateRunning)
	t.stop(c)
	t.wantEnd(c, uid, engine.StateLost)
}

func planCommand(run string) engine.Command {
	return engine.Command{Name: run + "-plan", Run: run, Kind: engine.CommandPlan}
}

func applyCommand(run string) engine.Command {
	return engine.Command{Name: run + "-apply", Run: run, Kind: engine.CommandApply}
}

func (t runnerTest) must(err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func (t runnerTest) start(c engine.Command, b Behavior) string {
	t.Helper()
	t.must(t.prepare(t.ctx, c, b))
	uid, err := t.runner.Start(t.ctx, c)
	t.must(err)
	if uid == "" {
		t.Fatalf("command %s has no UID", c.Name)
	}
	return uid
}

func (t runnerTest) stop(c engine.Command) {
	t.Helper()
	t.must(t.other.Stop(t.ctx, c.Name))
}

// waitForInput returns when a command asked for its input.
func (t runnerTest) waitForInput() {
	t.Helper()
	select {
	case <-t.exchange.asked:
	case <-t.ctx.Done():
		t.Fatal("no command asked for its input")
	}
}

// wantStartFinds starts a command that exists. It ends the test when the runner
// starts another one, which can run until the deadline.
func (t runnerTest) wantStartFinds(c engine.Command, uid string) {
	t.Helper()
	again, err := t.other.Start(t.ctx, c)
	t.must(err)
	if again != uid {
		t.stop(c)
		t.Fatalf("another start of command %s returns the UID %q, want %q", c.Name, again, uid)
	}
}

func (t runnerTest) wantState(c engine.Command, uid string, want engine.State) {
	t.Helper()
	status, err := t.other.Status(t.ctx, c.Name)
	t.must(err)
	if status.UID != uid || status.State != want {
		t.Errorf("command %s has the UID %q and the state %s, want %q and %s", c.Name, status.UID, status.State, uid, want)
	}
}

// wantEnd waits for the command and wants the state from Wait and Status.
func (t runnerTest) wantEnd(c engine.Command, uid string, want engine.State) {
	t.Helper()
	status, err := t.runner.Wait(t.ctx, c.Name)
	t.must(err)
	if status.UID != uid || status.State != want {
		t.Errorf("command %s ended with the UID %q and the state %s (%s), want %q and %s",
			c.Name, status.UID, status.State, status.Message, uid, want)
	}
	t.wantState(c, uid, want)
}

func (t runnerTest) wantInputs(c engine.Command, uid string, want int) {
	t.Helper()
	got, all := t.exchange.inputsOf(uid)
	if got != want {
		t.Errorf("the command asked for its input %d times, want %d", got, want)
	}
	for _, ref := range all {
		if ref.Run == c.Run && ref.Kind == c.Kind && ref.UID != uid {
			t.Errorf("another start of command %s has the UID %q", c.Name, ref.UID)
		}
	}
}

func (t runnerTest) wantReport(ref engine.CommandRef, want engine.Report) {
	t.Helper()
	reports := t.exchange.reportsOf(ref.UID)
	if len(reports) != 1 {
		t.Errorf("the command sent %d reports, want 1", len(reports))
		return
	}
	got := reports[0]
	if got.ref != ref {
		t.Errorf("the report is from %+v, want %+v", got.ref, ref)
	}
	if got.report.ExitCode != want.ExitCode || !bytes.Equal(got.report.Document, want.Document) {
		t.Errorf("the report has the exit code %d and the document %q, want %d and %q",
			got.report.ExitCode, got.report.Document, want.ExitCode, want.Document)
	}
}

func (t runnerTest) wantNoReport(uid string) {
	t.Helper()
	if reports := t.exchange.reportsOf(uid); len(reports) != 0 {
		t.Errorf("the command sent %d reports, want 0", len(reports))
	}
}

// recorder is an exchange that gives every command the same input. It accepts
// each request and counts it, because the runner alone keeps a command from
// starting twice.
type recorder struct {
	// refuse and block are set before the first command starts.
	refuse bool
	block  chan struct{}
	asked  chan struct{}

	mu      sync.Mutex
	inputs  []engine.CommandRef
	reports []recordedReport
}

type recordedReport struct {
	ref    engine.CommandRef
	report engine.Report
}

func (r *recorder) Input(ctx context.Context, c engine.CommandRef) (engine.Input, error) {
	r.mu.Lock()
	r.inputs = append(r.inputs, c)
	r.mu.Unlock()
	r.asked <- struct{}{}
	if r.block != nil {
		select {
		case <-r.block:
		case <-ctx.Done():
			return engine.Input{}, ctx.Err()
		}
	}
	if r.refuse {
		return engine.Input{}, fmt.Errorf("command %s: %w", c.UID, engine.ErrRefused)
	}
	input := engine.Input{
		Document: []byte(`{"schemaVersion":1}`),
		Secrets:  engine.Values(`{"schemaVersion":1,"secrets":[]}`),
	}
	if c.Kind == engine.CommandApply {
		input.Plan = []byte(`{"schemaVersion":1,"command":"plan"}`)
	}
	return input, nil
}

func (r *recorder) Outcome(_ context.Context, c engine.CommandRef, report engine.Report) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	report.Document = bytes.Clone(report.Document)
	r.reports = append(r.reports, recordedReport{ref: c, report: report})
	return nil
}

// inputsOf returns how often the command asked for its input, and every request.
func (r *recorder) inputsOf(uid string) (int, []engine.CommandRef) {
	r.mu.Lock()
	defer r.mu.Unlock()
	count := 0
	for _, c := range r.inputs {
		if c.UID == uid {
			count++
		}
	}
	return count, slices.Clone(r.inputs)
}

func (r *recorder) reportsOf(uid string) []recordedReport {
	r.mu.Lock()
	defer r.mu.Unlock()
	var list []recordedReport
	for _, report := range r.reports {
		if report.ref.UID == uid {
			list = append(list, report)
		}
	}
	return list
}
