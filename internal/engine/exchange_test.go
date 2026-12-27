package engine_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/windsorcli/controller/internal/engine"
)

// startCommand brings a new run to the command of the kind, which waits for its
// input.
func (w *world) startCommand(kind engine.CommandKind) (name string, ref engine.CommandRef) {
	w.Helper()
	w.write(inputSpec("v1"))
	if kind == engine.CommandApply {
		w.next()
	}
	name = w.reconcile().Command
	ref, _ = w.windsor.ref(name)
	return name, ref
}

func (w *world) wantRefused(err error) {
	w.Helper()
	if !errors.Is(err, engine.ErrRefused) {
		w.Errorf("the engine returns %v, want ErrRefused", err)
	}
}

// commandOf returns what a run records about a command.
func commandOf(r engine.Run, kind engine.CommandKind) *engine.CommandStatus {
	if kind == engine.CommandApply {
		return r.Status.Apply
	}
	return r.Status.Plan
}

func eachKind(t *testing.T, test func(w *world, kind engine.CommandKind)) {
	t.Helper()
	for _, kind := range []engine.CommandKind{engine.CommandPlan, engine.CommandApply} {
		t.Run(string(kind), func(t *testing.T) { test(newWorld(t), kind) })
	}
}

func TestInputIsGivenOnce(t *testing.T) {
	eachKind(t, func(w *world, kind engine.CommandKind) {
		_, ref := w.startCommand(kind)
		input, err := w.engine.Input(w.ctx, ref)
		w.must(err)
		if !bytes.Equal(input.Secrets, handoffValues("db")) {
			w.Error("the command got other secret values than the handoff Secret has")
		}
		if hasPlan := input.Plan != nil; hasPlan != (kind == engine.CommandApply) {
			w.Errorf("the input has a plan: %t", hasPlan)
		}
		again, err := w.engine.Input(w.ctx, ref)
		w.wantRefused(err)
		if again.Document != nil || again.Secrets != nil || again.Plan != nil {
			w.Error("the refused request got an input")
		}
		_, err = w.newEngine().Input(w.ctx, ref)
		w.wantRefused(err)
	})
}

// TestInputIsRecordedFirst stops the engine right after the update that records
// the input, and before the command gets it.
func TestInputIsRecordedFirst(t *testing.T) {
	eachKind(t, func(w *world, kind engine.CommandKind) {
		_, ref := w.startCommand(kind)
		given := func() bool {
			c := commandOf(w.run(ref.Run), kind)
			return !c.InputGivenAt.IsZero() && c.UID == ref.UID
		}
		recorded := false
		w.after = func(call string) {
			if call == "UpdateRunStatus" && given() {
				recorded = true
				w.after = nil
				stop()
			}
		}
		w.wantRefused(w.survive(func() error {
			input, err := w.engine.Input(w.ctx, ref)
			if err == nil && !recorded {
				w.Errorf("the command got %d bytes with no record", len(input.Document))
			}
			return err
		}))
		if !recorded {
			w.Error("the engine did not record the input")
		}
	})
}

func TestInputNeedsItsRecord(t *testing.T) {
	w := newWorld(t)
	_, ref := w.startCommand(engine.CommandPlan)
	refused := errors.New("the store is not available")
	e := engine.New(engine.Options{Store: failingStore{w.store, refused}, Runner: w.windsor, Now: w.time})
	input, err := e.Input(w.ctx, ref)
	if !errors.Is(err, refused) || input.Document != nil || input.Secrets != nil {
		t.Errorf("the engine returns %v and %d bytes when it cannot record the input", err, len(input.Document))
	}
}

// failingStore fails each update of a run.
type failingStore struct {
	engine.Store
	err error
}

func (s failingStore) UpdateRunStatus(context.Context, engine.Run) (engine.Run, error) {
	return engine.Run{}, s.err
}

func TestSenderIsChecked(t *testing.T) {
	eachKind(t, func(w *world, kind engine.CommandKind) {
		_, ref := w.startCommand(kind)
		for name, change := range map[string]func(*engine.CommandRef){
			"another UID": func(r *engine.CommandRef) { r.UID = "uid-other" },
			"no UID":      func(r *engine.CommandRef) { r.UID = "" },
			"another run": func(r *engine.CommandRef) { r.Run = "prod-other" },
			"another kind": func(r *engine.CommandRef) {
				if r.Kind = engine.CommandPlan; kind == engine.CommandPlan {
					r.Kind = engine.CommandApply
				}
			},
			"no kind": func(r *engine.CommandRef) { r.Kind = "" },
		} {
			other := ref
			change(&other)
			if _, err := w.engine.Input(w.ctx, other); !errors.Is(err, engine.ErrRefused) {
				w.Errorf("with %s the request for the input returns %v", name, err)
			}
			if err := w.engine.Outcome(w.ctx, other, engine.Report{Document: []byte("{}")}); !errors.Is(err, engine.ErrRefused) {
				w.Errorf("with %s the outcome returns %v", name, err)
			}
		}
		if _, err := w.engine.Input(w.ctx, ref); err != nil {
			w.Errorf("the refused requests used up the input: %v", err)
		}
	})
}

func TestSameOutcomeTwice(t *testing.T) {
	eachKind(t, func(w *world, kind engine.CommandKind) {
		name, ref := w.startCommand(kind)
		input, err := w.engine.Input(w.ctx, ref)
		w.must(err)
		report := goodWindsor(w.windsor.received(name), input)

		w.must(w.engine.Outcome(w.ctx, ref, report))
		stored := w.run(ref.Run)
		w.must(w.engine.Outcome(w.ctx, ref, report))
		if again := w.run(ref.Run); again.Version != stored.Version {
			w.Error("the second outcome with the same bytes changed the run")
		}

		other := engine.Report{Document: append(slices.Clone(report.Document), '\n')}
		w.wantRefused(w.engine.Outcome(w.ctx, ref, other))
		w.windsor.end(name, engine.StateExited, "it ended")
		w.settle()
		w.wantApplied(inputSpec("v1"))
		w.must(w.engine.Outcome(w.ctx, ref, report))
		w.wantRefused(w.engine.Outcome(w.ctx, ref, other))
	})
}

func TestOutcomeWithNoInput(t *testing.T) {
	eachKind(t, func(w *world, kind engine.CommandKind) {
		_, ref := w.startCommand(kind)
		w.wantRefused(w.engine.Outcome(w.ctx, ref, engine.Report{Document: []byte("{}")}))
		if c := commandOf(w.run(ref.Run), kind); c.Outcome != nil {
			w.Errorf("the run has the outcome %+v", c.Outcome)
		}
	})
}

func TestReplacedRunGetsNoInput(t *testing.T) {
	w := newWorld(t)
	_, ref := w.startCommand(engine.CommandPlan)
	w.write(inputSpec("v2"))
	w.reconcile()
	_, err := w.engine.Input(w.ctx, ref)
	w.wantRefused(err)
}

// TestUnusableOutcome has the outcomes that prove nothing. Each one fails the
// run, and none of them applies.
func TestUnusableOutcome(t *testing.T) {
	document := func(edit func(map[string]any)) func(engine.CommandKind, engine.Input) engine.Report {
		return func(kind engine.CommandKind, input engine.Input) engine.Report {
			return engine.Report{Document: goodDocument(kind, input, edit)}
		}
	}
	raw := func(text string) func(engine.CommandKind, engine.Input) engine.Report {
		return func(engine.CommandKind, engine.Input) engine.Report { return engine.Report{Document: []byte(text)} }
	}
	for _, test := range []struct {
		name   string
		report func(engine.CommandKind, engine.Input) engine.Report
	}{
		{"an unknown schemaVersion", document(func(d map[string]any) { d["schemaVersion"] = 2 })},
		{"no schemaVersion", document(func(d map[string]any) { delete(d, "schemaVersion") })},
		{"no JSON", raw("windsor crashed")},
		{"an empty document", raw("{}")},
		{"half a document", func(kind engine.CommandKind, input engine.Input) engine.Report {
			full := goodDocument(kind, input, nil)
			return engine.Report{Document: full[:len(full)/2]}
		}},
		{"the other command", document(func(d map[string]any) {
			if d["command"] == engine.CommandPlan {
				d["command"] = "apply"
			} else {
				d["command"] = "plan"
			}
		})},
		{"another context", document(func(d map[string]any) { d["context"] = map[string]any{"name": contextName, "id": "other"} })},
		{"an unknown result", document(func(d map[string]any) { d["result"] = "Skipped" })},
		{"no changes", document(func(d map[string]any) { delete(d, "changes") })},
		{"no kustomizations", document(func(d map[string]any) { delete(d, "kustomizations") })},
		{"another plan digest", document(func(d map[string]any) { d["planDigest"] = "none" })},
		{"another exit code", func(kind engine.CommandKind, input engine.Input) engine.Report {
			return engine.Report{ExitCode: 1, Document: goodDocument(kind, input, nil)}
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			eachKind(t, func(w *world, kind engine.CommandKind) {
				w.windsor.act = func(c engine.Command, input engine.Input) engine.Report {
					if c.Kind != kind {
						return goodWindsor(c, input)
					}
					return test.report(kind, input)
				}
				w.write(inputSpec("v1"))
				w.settle()
				r := w.current()
				reason := engine.ReasonPlanFailed
				if kind == engine.CommandApply {
					reason = engine.ReasonApplyFailed
				}
				w.wantPhase(r.Name, engine.PhaseFailed, reason)
				if n := len(w.runs()); n != 1 {
					w.Errorf("there are %d runs", n)
				}
				outcome := commandOf(r, kind).Outcome
				if outcome == nil || outcome.Error == nil || outcome.Error.Class != engine.ClassOutcomeInvalid {
					w.Errorf("the outcome is %+v", outcome)
				}
				if kind == engine.CommandPlan && len(w.windsor.applied()) != 0 {
					w.Error("windsor applied the plan")
				}
				if w.context().Status.LastApplied != nil {
					w.Error("the context has an applied input")
				}
			})
		})
	}
}

// TestPlanLists has the sources and orphans that the API refuses in the status
// of a context, and those at its limits.
func TestPlanLists(t *testing.T) {
	source := func(name, url, digest string) any {
		return map[string]any{"name": name, "url": url, "digest": digest}
	}
	orphan := func(namespace, name string) any {
		return map[string]any{"namespace": namespace, "name": name}
	}
	good := digest("core")
	for _, test := range []struct {
		name  string
		field string
		value []any
		valid bool
	}{
		{"a source with no name", "sources", []any{source("", "oci://core", good)}, false},
		{"a source with no URL", "sources", []any{source("core", "", good)}, false},
		{"a source with another digest", "sources", []any{source("core", "oci://core", "sha256:1")}, false},
		{"two sources with one name", "sources", []any{source("core", "oci://a", good), source("core", "oci://b", good)}, false},
		{"a source with no digest", "sources", []any{source("core", "https://example.com/core", "")}, true},
		{"an orphan with no namespace", "orphans", []any{orphan("", "old")}, false},
		{"an orphan with no name", "orphans", []any{orphan("system-dns", "")}, false},
		{"an orphan with a long namespace", "orphans", []any{orphan(strings.Repeat("n", 64), "old")}, false},
		{"an orphan with a long name", "orphans", []any{orphan("system-dns", strings.Repeat("n", 254))}, false},
		{"an orphan at the limits", "orphans", []any{orphan(strings.Repeat("n", 63), strings.Repeat("n", 253))}, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			w := newWorld(t)
			w.windsor.act = editDocument(engine.CommandPlan, func(d map[string]any) { d[test.field] = test.value })
			w.write(inputSpec("v1"))
			w.settle()
			r := w.current()
			if test.valid {
				w.wantPhase(r.Name, engine.PhaseApplied, engine.ReasonApplied)
				return
			}
			w.wantPhase(r.Name, engine.PhaseFailed, engine.ReasonPlanFailed)
			if failure := r.Status.Plan.Outcome.Error; failure == nil || failure.Class != engine.ClassOutcomeInvalid {
				t.Errorf("the error is %+v", failure)
			}
			if len(w.windsor.applied()) != 0 {
				t.Error("windsor applied the plan")
			}
		})
	}
}

// TestApplyLists has an apply that changed the cluster and reports a list that
// no context can store. The run is Applied, with the lists of its plan.
func TestApplyLists(t *testing.T) {
	w := newWorld(t)
	w.windsor.act = editDocument(engine.CommandApply, func(d map[string]any) {
		d["orphans"] = []any{map[string]any{"namespace": "", "name": "old"}}
	})
	w.write(inputSpec("v1"))
	w.settle()
	w.wantPhase(w.current().Name, engine.PhaseApplied, engine.ReasonApplied)
	want := []engine.ObjectName{{Namespace: "system-dns", Name: "old"}}
	if got := w.context().Status.Orphans; !slices.Equal(got, want) {
		t.Errorf("the orphans are %v, want %v", got, want)
	}
}

// TestUnusableSecret has handoff Secrets with names that no run can store. A
// newer input with a good Secret applies.
func TestUnusableSecret(t *testing.T) {
	for name, secrets := range map[string]string{
		"no name":          `[{"name":"","namespaces":["system-dns"]}]`,
		"no namespace":     `[{"name":"db","namespaces":[""]}]`,
		"a long name":      `[{"name":"` + strings.Repeat("n", 254) + `","namespaces":["system-dns"]}]`,
		"a long namespace": `[{"name":"db","namespaces":["` + strings.Repeat("n", 64) + `"]}]`,
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			w.must(w.store.DeleteSecret(w.ctx, secretName))
			w.must(w.store.CreateSecret(w.ctx, secretName, engine.Values(`{"schemaVersion":1,"secrets":`+secrets+`}`)))
			w.write(inputSpec("v1"))
			w.settle()
			first := w.current().Name
			w.wantPhase(first, engine.PhaseFailed, engine.ReasonPlanFailed)
			if started := w.windsor.startedCommands(); len(started) != 0 {
				t.Errorf("the engine started %v", started)
			}

			w.must(w.store.DeleteSecret(w.ctx, secretName))
			w.must(w.store.CreateSecret(w.ctx, secretName, handoffValues("db")))
			w.write(inputSpec("v2"))
			w.settle()
			w.wantPhase(w.current().Name, engine.PhaseApplied, engine.ReasonApplied)
		})
	}
}

func TestMissingOutcome(t *testing.T) {
	eachKind(t, func(w *world, kind engine.CommandKind) {
		w.windsor.act = func(c engine.Command, input engine.Input) engine.Report {
			if c.Kind == kind {
				return engine.Report{ExitCode: 1}
			}
			return goodWindsor(c, input)
		}
		w.write(inputSpec("v1"))
		w.settle()
		reason := engine.ReasonPlanFailed
		if kind == engine.CommandApply {
			reason = engine.ReasonApplyFailed
		}
		w.wantPhase(w.current().Name, engine.PhaseFailed, reason)
		if n := len(w.runs()); n != 1 {
			w.Errorf("there are %d runs", n)
		}
	})
}

func TestPlanTooLarge(t *testing.T) {
	w := newWorldWithLimit(t, 64)
	w.write(inputSpec("v1"))
	w.settle()
	r := w.current()
	w.wantPhase(r.Name, engine.PhaseFailed, engine.ReasonPlanFailed)
	if class := r.Status.Plan.Outcome.Error.Class; class != engine.ClassPlanTooLarge {
		t.Errorf("the error class is %s", class)
	}
	if len(w.windsor.applied()) != 0 {
		t.Error("windsor applied a plan that has no document")
	}
}

func TestPlanDiffers(t *testing.T) {
	w := newWorld(t)
	w.windsor.act = failWith(engine.CommandApply, engine.ClassPlanDiffers, false)
	name, _ := w.startCommand(engine.CommandApply)
	w.finish(name)
	first := w.current().Name
	w.reconcile()
	w.wantPhase(first, engine.PhaseFailed, engine.ReasonApplyFailed)
	if w.context().Status.LastApplied != nil {
		t.Error("the context has an applied input")
	}
	w.windsor.act = goodWindsor
	w.settle()
	retry := w.current()
	if retry.Spec.RetryOf != first || retry.Status.Plan == nil || retry.Status.PlanRef == w.run(first).Status.PlanRef {
		t.Errorf("the retry is %+v", retry)
	}
	w.wantApplied(inputSpec("v1"))
}

// TestSecretValuesStayOut puts a secret value in the handoff Secret and looks
// for it in every error, log line, and stored object, also when windsor and the
// input are wrong.
func TestSecretValuesStayOut(t *testing.T) {
	leak := func(format string, args ...any) engine.Report {
		return engine.Report{ExitCode: 1, Document: fmt.Appendf(nil, format, args...)}
	}
	for name, act := range map[string]func(engine.Command, engine.Input) engine.Report{
		"a good run":        goodWindsor,
		"a failed apply":    failWith(engine.CommandApply, "Timeout", true),
		"no outcome":        func(engine.Command, engine.Input) engine.Report { return engine.Report{} },
		"invalid JSON":      func(_ engine.Command, in engine.Input) engine.Report { return leak("%s", []byte(in.Secrets)) },
		"an invalid field":  func(engine.Command, engine.Input) engine.Report { return leak(`{"schemaVersion":%q}`, canary) },
		"an unknown result": editDocument(engine.CommandPlan, func(d map[string]any) { d["result"] = canary }),
		"an unknown action": editDocument(engine.CommandPlan, func(d map[string]any) {
			d["changes"] = []any{map[string]any{"action": canary}}
		}),
		"another context": editDocument(engine.CommandPlan, func(d map[string]any) {
			d["context"] = map[string]any{"name": canary, "id": canary}
		}),
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			w.windsor.act = act
			w.write(inputSpec("v1"))
			var texts []string
			note := func(values ...any) {
				for _, v := range values {
					texts = append(texts, fmt.Sprintf("%v %+v %#v", v, v, v))
				}
			}
			for range 8 {
				result, err := w.engine.Reconcile(w.ctx, contextName)
				note(result, err)
				if result.After > 0 {
					w.pass(result.After)
				}
				ref, running := w.windsor.ref(result.Command)
				if !running {
					continue
				}
				input, err := w.engine.Input(w.ctx, ref)
				w.must(err)
				note(input.Secrets, struct{ S engine.Values }{input.Secrets})
				if _, err := json.Marshal(input); err == nil {
					t.Error("an input with secret values has a JSON form")
				}
				_, err = w.engine.Input(w.ctx, ref)
				note(err)
				report := act(engine.Command{Kind: ref.Kind}, input)
				if report.Document != nil {
					note(w.engine.Outcome(w.ctx, ref, report))
					note(w.engine.Outcome(w.ctx, ref, engine.Report{Document: []byte(canary)}))
				}
				w.windsor.end(result.Command, engine.StateExited, "it ended")
			}
			stored, err := w.store.Dump()
			w.must(err)
			for where, text := range map[string]string{
				"the errors": strings.Join(texts, "\n"), "the log": w.logs.String(), "the store": string(stored),
			} {
				if i := strings.Index(text, canary); i >= 0 {
					t.Errorf("%s has a secret value: %s", where, text[max(0, i-120):min(len(text), i+40)])
				}
			}
			if w.logs.String() == "" {
				t.Error("the engine wrote no log line")
			}
		})
	}
}
