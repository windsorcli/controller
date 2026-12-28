package engine_test

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/windsorcli/controller/internal/engine"
	"github.com/windsorcli/controller/internal/engine/memory"
)

const (
	contextName = "prod"
	secretName  = "prod-secrets"
	// canary is a secret value. No error, log line, or stored object may have it.
	canary = "canary-7c1f"
)

// world is a store, a runner, and one engine, with a clock that the test moves.
type world struct {
	*testing.T
	ctx     context.Context
	store   *memory.Store
	windsor *fakeWindsor
	engine  *engine.Engine
	logs    *lockedBuffer
	// after runs after each call to the store or the runner, before the engine
	// gets the result. The engine stops there when it calls stop.
	after func(call string)
	// holds makes the engine hold every plan.
	holds bool

	mu  sync.Mutex
	now time.Time
	// forced has a line with the run and the names for each report of Forced.
	forced []string
}

func newWorld(t *testing.T) *world {
	t.Helper()
	return newWorldWithLimit(t, 0)
}

func newWorldWithLimit(t *testing.T, planLimit int) *world {
	t.Helper()
	w := &world{
		T:       t,
		ctx:     t.Context(),
		store:   memory.New(planLimit),
		windsor: newFakeWindsor(),
		logs:    &lockedBuffer{},
		now:     time.Date(2027, 3, 2, 9, 14, 0, 0, time.UTC),
	}
	w.engine = w.newEngine()
	w.must(w.store.CreateSecret(w.ctx, secretName, handoffValues("db")))
	t.Cleanup(func() {
		for _, problem := range w.windsor.allProblems() {
			t.Error(problem)
		}
	})
	return w
}

// newEngine returns another instance of the engine.
func (w *world) newEngine() *engine.Engine {
	calls := &tap{store: w.store, runner: w.windsor, after: func(call string) {
		if w.after != nil {
			w.after(call)
		}
	}}
	e := engine.New(engine.Options{
		Store: calls, Runner: calls, Now: w.time,
		Logger: slog.New(slog.NewTextHandler(w.logs, nil)),
		Forced: func(_ context.Context, run string, names []string) error {
			w.mu.Lock()
			defer w.mu.Unlock()
			w.forced = append(w.forced, run+": "+strings.Join(names, " "))
			return nil
		},
	})
	if w.holds {
		e.HoldEveryPlan()
	}
	return e
}

func (w *world) time() time.Time {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.now
}

func (w *world) pass(d time.Duration) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.now = w.now.Add(d)
}

func (w *world) must(err error) {
	w.Helper()
	if err != nil {
		w.Fatal(err)
	}
}

// stopped is the panic that ends an engine between two calls.
type stopped struct{}

func stop() { panic(stopped{}) }

// survive calls f until it returns without a stop, and starts another engine
// after each stop.
func (w *world) survive(f func() error) error {
	attempt := func() (err error, again bool) { //nolint:revive // The error is not the outcome of the attempt.
		defer func() {
			switch p := recover(); p.(type) {
			case nil:
			case stopped:
				again = true
			default:
				panic(p)
			}
		}()
		return f(), false
	}
	for {
		err, again := attempt()
		if !again {
			return err
		}
		w.engine = w.newEngine()
	}
}

func (w *world) reconcile() engine.Result {
	w.Helper()
	var result engine.Result
	w.must(w.survive(func() (err error) {
		result, err = w.engine.Reconcile(w.ctx, contextName)
		return err
	}))
	return result
}

// finish runs the command to its end, as the runner does.
func (w *world) finish(name string) {
	w.Helper()
	w.must(w.windsor.finish(name, func(ref engine.CommandRef) (input engine.Input, err error) {
		err = w.survive(func() (err error) {
			input, err = w.engine.Input(w.ctx, ref)
			return err
		})
		return input, err
	}, func(ref engine.CommandRef, report engine.Report) error {
		return w.survive(func() error { return w.engine.Outcome(w.ctx, ref, report) })
	}))
}

// next reconciles and runs the command that the engine then waits for.
func (w *world) next() {
	w.Helper()
	result := w.reconcile()
	if result.Command == "" {
		w.Fatalf("the engine waits for no command: %+v", w.runs())
	}
	w.finish(result.Command)
}

// settle reconciles, runs commands, and moves the clock until nothing is left to
// do before the next drift check.
func (w *world) settle() {
	w.Helper()
	for range 50 {
		switch result := w.reconcile(); {
		case result.Command != "":
			w.finish(result.Command)
		case w.waitsForCheck(result):
			return
		case result.After > 0:
			w.pass(result.After)
		default:
			return
		}
	}
	w.Fatal("the engine does not come to rest")
}

// waitsForCheck is true when only the next drift check is left to do.
func (w *world) waitsForCheck(result engine.Result) bool {
	w.Helper()
	return result.After > 0 && w.time().Add(result.After).Equal(w.checkDue())
}

// checkDue returns when the next drift check is due after the current run.
func (w *world) checkDue() time.Time {
	w.Helper()
	c := w.context()
	interval := cmp.Or(c.Spec.Drift.Interval, time.Hour)
	if r, err := w.store.Run(w.ctx, c.Status.CurrentRun); err == nil {
		return r.Status.FinishedAt.Add(interval)
	}
	if c.Status.LastApplied != nil {
		return c.Status.LastApplied.Time.Add(interval)
	}
	return time.Time{}
}

func (w *world) write(spec engine.ContextSpec) {
	w.Helper()
	w.must(w.store.WriteContext(w.ctx, contextName, spec))
}

func (w *world) context() engine.Context {
	w.Helper()
	c, err := w.store.Context(w.ctx, contextName)
	w.must(err)
	return c
}

// current returns the current run of the context.
func (w *world) current() engine.Run {
	w.Helper()
	return w.run(w.context().Status.CurrentRun)
}

func (w *world) run(name string) engine.Run {
	w.Helper()
	r, err := w.store.Run(w.ctx, name)
	w.must(err)
	return r
}

func (w *world) runs() []engine.Run {
	w.Helper()
	runs, err := w.store.Runs(w.ctx, contextName)
	w.must(err)
	return runs
}

func (w *world) wantPhase(run string, phase engine.Phase, reason string) {
	w.Helper()
	r := w.run(run)
	ready := r.Status.Condition(engine.ConditionReady)
	if r.Status.Phase != phase || ready.Reason != reason {
		w.Errorf("run %s is in the phase %q with the reason %s (%s), want %q and %s",
			run, r.Status.Phase, ready.Reason, ready.Message, phase, reason)
	}
}

// wantApplied wants that the context rests with the input applied by its current
// run, and that windsor applied nothing else after it.
func (w *world) wantApplied(spec engine.ContextSpec) {
	w.Helper()
	r := w.current()
	w.wantPhase(r.Name, engine.PhaseApplied, engine.ReasonApplied)
	last := w.context().Status.LastApplied
	if last == nil || last.Run != r.Name {
		w.Errorf("the last applied run is %+v, want %s", last, r.Name)
	}
	if !bytes.Equal(r.Spec.Input.Blueprint, spec.Blueprint) {
		w.Errorf("the applied blueprint is %s, want %s", r.Spec.Input.Blueprint, spec.Blueprint)
	}
	if applied := w.windsor.applied(); len(applied) == 0 || applied[len(applied)-1] != r.Name {
		w.Errorf("windsor applied the runs %q, want %s last", applied, r.Name)
	}
	for _, other := range w.runs() {
		if !other.Status.Phase.Finished() {
			w.Errorf("run %s stays in the phase %q", other.Name, other.Status.Phase)
		}
	}
}

// inputSpec returns the input of a context with the version of the source.
func inputSpec(version string) engine.ContextSpec {
	return engine.ContextSpec{
		ID: "prod8k2",
		Blueprint: json.RawMessage(fmt.Sprintf(
			`{"sources":[{"name":"core","url":"oci://ghcr.io/windsorcli/core:%s","digest":"%s"}],"kustomize":[{"name":"dns","path":"dns"}]}`,
			version, digest(version))),
		Secret: secretName,
		Prune:  true,
	}
}

func handoffValues(name string) engine.Values {
	return engine.Values(`{"schemaVersion":1,"salt":"` + canary + `","secrets":[{"name":"` + name +
		`","kustomization":"dns","namespaces":["system-dns"],"data":{"password":"` + canary + `"}}]}`)
}

func digest(text string) string {
	sum := sha256.Sum256([]byte(text))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// fakeWindsor is a runner whose commands run when the test calls finish. It
// checks what must hold in every test: a command gets its input once, and no two
// commands of a context apply at the same time.
type fakeWindsor struct {
	mu       sync.Mutex
	commands map[string]*fakeCommand
	order    []string
	problems []string
	applies  []string
	// act returns what a command reports. A report with no document is a command
	// that sends none.
	act func(c engine.Command, input engine.Input) engine.Report
	// started runs when a command starts. It MUST NOT call the runner.
	started func(name string)
}

type fakeCommand struct {
	engine.Command
	status engine.Status
	inputs int
	ended  chan struct{}
}

func newFakeWindsor() *fakeWindsor {
	return &fakeWindsor{commands: map[string]*fakeCommand{}, act: goodWindsor}
}

func (f *fakeWindsor) Start(_ context.Context, c engine.Command) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if old := f.commands[c.Name]; old != nil {
		if old.Command != c {
			f.problems = append(f.problems, fmt.Sprintf("%+v and %+v have the same name", old.Command, c))
		}
		return old.status.UID, nil
	}
	uid := fmt.Sprintf("uid-%d", len(f.commands)+1)
	f.commands[c.Name] = &fakeCommand{
		Command: c,
		status:  engine.Status{UID: uid, State: engine.StateRunning},
		ended:   make(chan struct{}),
	}
	f.order = append(f.order, c.Name)
	if f.started != nil {
		f.started(c.Name)
	}
	return uid, nil
}

func (f *fakeWindsor) Status(_ context.Context, name string) (engine.Status, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := f.commands[name]
	if c == nil {
		return engine.Status{}, engine.ErrNotFound
	}
	return c.status, nil
}

func (f *fakeWindsor) Wait(ctx context.Context, name string) (engine.Status, error) {
	f.mu.Lock()
	c := f.commands[name]
	f.mu.Unlock()
	if c == nil {
		return engine.Status{}, engine.ErrNotFound
	}
	select {
	case <-c.ended:
		return f.Status(ctx, name)
	case <-ctx.Done():
		return engine.Status{}, ctx.Err()
	}
}

func (f *fakeWindsor) Stop(_ context.Context, name string) error {
	f.end(name, engine.StateLost, "it was stopped")
	return nil
}

// end gives a running command its last state.
func (f *fakeWindsor) end(name string, state engine.State, message string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if c := f.commands[name]; c != nil && c.status.State == engine.StateRunning {
		c.status.State, c.status.Message = state, message
		close(c.ended)
	}
}

// remove deletes every trace of a command.
func (f *fakeWindsor) remove(name string) {
	f.end(name, engine.StateLost, "it was removed")
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.commands, name)
}

// ref returns how a command identifies itself, and false when it does not run.
func (f *fakeWindsor) ref(name string) (engine.CommandRef, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := f.commands[name]
	if c == nil {
		return engine.CommandRef{}, false
	}
	return engine.CommandRef{Run: c.Run, Kind: c.Kind, UID: c.status.UID}, c.status.State == engine.StateRunning
}

// finish runs a command that did not end yet.
func (f *fakeWindsor) finish(
	name string,
	input func(engine.CommandRef) (engine.Input, error),
	outcome func(engine.CommandRef, engine.Report) error,
) error {
	ref, running := f.ref(name)
	if !running {
		return nil
	}
	in, err := input(ref)
	switch {
	case errors.Is(err, engine.ErrRefused):
		f.end(name, engine.StateLost, "it got no input")
		return nil
	case err != nil:
		return err
	}
	command := f.received(name)
	report := f.act(command, in)
	if report.Document == nil {
		f.end(name, engine.StateExited, "it wrote no outcome")
		return nil
	}
	err = outcome(ref, report)
	if err != nil && !errors.Is(err, engine.ErrRefused) {
		return err
	}
	if err != nil {
		f.end(name, engine.StateLost, "its outcome was refused")
		return nil
	}
	f.end(name, engine.StateExited, "its exit code is "+fmt.Sprint(report.ExitCode))
	return nil
}

// received records that a command got its input.
func (f *fakeWindsor) received(name string) engine.Command {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := f.commands[name]
	c.inputs++
	if c.inputs > 1 {
		f.problems = append(f.problems, "command "+name+" got its input again")
	}
	if c.Kind == engine.CommandApply {
		f.applies = append(f.applies, c.Run)
		for _, other := range f.commands {
			if other != c && other.Kind == engine.CommandApply && other.inputs > 0 && other.status.State == engine.StateRunning {
				f.problems = append(f.problems, "commands "+name+" and "+other.Name+" apply at the same time")
			}
		}
	}
	return c.Command
}

// applied returns the runs whose apply got its input, in order.
func (f *fakeWindsor) applied() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.applies...)
}

// startedCommands returns the names of every command, in order.
func (f *fakeWindsor) startedCommands() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.order...)
}

func (f *fakeWindsor) allProblems() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.problems...)
}

// goodWindsor plans and applies with no error.
func goodWindsor(c engine.Command, input engine.Input) engine.Report {
	return engine.Report{Document: goodDocument(c.Kind, input, nil)}
}

// goodDocument returns the outcome document of a good command, after edit
// changed it.
func goodDocument(kind engine.CommandKind, input engine.Input, edit func(map[string]any)) []byte {
	var in struct {
		Context   map[string]any `json:"context"`
		Blueprint struct {
			Sources   []map[string]any `json:"sources"`
			Kustomize []map[string]any `json:"kustomize"`
		} `json:"blueprint"`
	}
	mustJSON(json.Unmarshal(input.Document, &in))
	kustomizations := []any{}
	for _, k := range in.Blueprint.Kustomize {
		kustomizations = append(kustomizations, map[string]any{"name": k["name"], "namespace": "system-gitops", "deletes": map[string]any{"status": "known"}})
	}
	document := map[string]any{
		"schemaVersion":  1,
		"command":        kind,
		"windsorVersion": "v0.10.0",
		"context":        map[string]any{"name": in.Context["name"], "id": in.Context["id"]},
		"startedAt":      "2027-03-02T09:14:05Z",
		"finishedAt":     "2027-03-02T09:14:19Z",
		"result":         "Succeeded",
		"planDigest":     digest(string(input.Document)),
		"sources":        append([]map[string]any{}, in.Blueprint.Sources...),
		"changes":        []any{map[string]any{"action": "create"}, map[string]any{"action": "change"}},
		"kustomizations": kustomizations,
		"orphans":        []any{map[string]any{"namespace": "system-dns", "name": "old"}},
	}
	if kind == engine.CommandApply {
		var plan map[string]any
		mustJSON(json.Unmarshal(input.Plan, &plan))
		document["planDigest"] = plan["planDigest"]
		document["clusterChanged"] = true
	}
	if edit != nil {
		edit(document)
	}
	data, err := json.Marshal(document)
	mustJSON(err)
	return data
}

// editDocument returns a windsor whose document of the kind the function
// changes.
func editDocument(kind engine.CommandKind, edit func(map[string]any)) func(engine.Command, engine.Input) engine.Report {
	return func(c engine.Command, input engine.Input) engine.Report {
		if c.Kind != kind {
			return goodWindsor(c, input)
		}
		return engine.Report{Document: goodDocument(c.Kind, input, edit)}
	}
}

// failWith returns a windsor that reports the error in each command of the kind.
func failWith(kind engine.CommandKind, class string, retryable bool) func(engine.Command, engine.Input) engine.Report {
	return func(c engine.Command, input engine.Input) engine.Report {
		if c.Kind != kind {
			return goodWindsor(c, input)
		}
		return engine.Report{ExitCode: 1, Document: goodDocument(kind, input, func(d map[string]any) {
			d["result"] = "Failed"
			d["error"] = map[string]any{"class": class, "message": "windsor failed", "retryable": retryable}
		})}
	}
}

// mustJSON panics, because a test document that has no JSON form is an error in
// the test.
func mustJSON(err error) {
	if err != nil {
		panic(err)
	}
}

type lockedBuffer struct {
	mu   sync.Mutex
	data bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.data.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.data.String()
}

// tap calls after when a call to the store or the runner returned.
type tap struct {
	store  engine.Store
	runner engine.Runner
	after  func(call string)
}

func tapped[T any](t *tap, call string, value T, err error) (T, error) {
	t.after(call)
	return value, err
}

func (t *tap) Context(ctx context.Context, name string) (engine.Context, error) {
	v, err := t.store.Context(ctx, name)
	return tapped(t, "Context", v, err)
}

func (t *tap) Contexts(ctx context.Context) ([]engine.Context, error) {
	v, err := t.store.Contexts(ctx)
	return tapped(t, "Contexts", v, err)
}

func (t *tap) UpdateContextStatus(ctx context.Context, c engine.Context) (engine.Context, error) {
	v, err := t.store.UpdateContextStatus(ctx, c)
	return tapped(t, "UpdateContextStatus", v, err)
}

func (t *tap) CreateRun(ctx context.Context, r engine.Run) (engine.Run, error) {
	v, err := t.store.CreateRun(ctx, r)
	return tapped(t, "CreateRun", v, err)
}

func (t *tap) Run(ctx context.Context, name string) (engine.Run, error) {
	v, err := t.store.Run(ctx, name)
	return tapped(t, "Run", v, err)
}

func (t *tap) Runs(ctx context.Context, contextName string) ([]engine.Run, error) {
	v, err := t.store.Runs(ctx, contextName)
	return tapped(t, "Runs", v, err)
}

func (t *tap) UpdateRunStatus(ctx context.Context, r engine.Run) (engine.Run, error) {
	v, err := t.store.UpdateRunStatus(ctx, r)
	return tapped(t, "UpdateRunStatus", v, err)
}

func (t *tap) DeleteRun(ctx context.Context, name string) error {
	_, err := tapped(t, "DeleteRun", struct{}{}, t.store.DeleteRun(ctx, name))
	return err
}

func (t *tap) Approvals(ctx context.Context, run string) ([]engine.Approval, error) {
	v, err := t.store.Approvals(ctx, run)
	return tapped(t, "Approvals", v, err)
}

func (t *tap) Secret(ctx context.Context, name string) (engine.Secret, error) {
	v, err := t.store.Secret(ctx, name)
	return tapped(t, "Secret", v, err)
}

func (t *tap) CreatePlan(ctx context.Context, run string, document []byte) (string, error) {
	v, err := t.store.CreatePlan(ctx, run, document)
	return tapped(t, "CreatePlan", v, err)
}

func (t *tap) Plan(ctx context.Context, ref string) ([]byte, error) {
	v, err := t.store.Plan(ctx, ref)
	return tapped(t, "Plan", v, err)
}

func (t *tap) Start(ctx context.Context, c engine.Command) (string, error) {
	v, err := t.runner.Start(ctx, c)
	return tapped(t, "Start", v, err)
}

func (t *tap) Status(ctx context.Context, name string) (engine.Status, error) {
	v, err := t.runner.Status(ctx, name)
	return tapped(t, "Status", v, err)
}

func (t *tap) Wait(ctx context.Context, name string) (engine.Status, error) {
	v, err := t.runner.Wait(ctx, name)
	return tapped(t, "Wait", v, err)
}

func (t *tap) Stop(ctx context.Context, name string) error {
	_, err := tapped(t, "Stop", struct{}{}, t.runner.Stop(ctx, name))
	return err
}
