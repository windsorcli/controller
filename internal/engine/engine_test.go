package engine_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/windsorcli/controller/internal/engine"
)

// TestPhases brings a run to each phase.
func TestPhases(t *testing.T) {
	for _, test := range []struct {
		phase  engine.Phase
		reason string
		reach  func(w *world) (run string)
	}{
		{engine.PhasePlanning, engine.ReasonPlanning, func(w *world) string {
			w.write(inputSpec("v1"))
			w.reconcile()
			return w.current().Name
		}},
		{engine.PhaseHeld, engine.ReasonHeld, func(w *world) string {
			w.engine.HoldEveryPlan()
			w.write(inputSpec("v1"))
			w.settle()
			return w.current().Name
		}},
		{engine.PhaseApplying, engine.ReasonApplying, func(w *world) string {
			w.write(inputSpec("v1"))
			w.next()
			w.reconcile()
			return w.current().Name
		}},
		{engine.PhaseApplied, engine.ReasonApplied, func(w *world) string {
			w.write(inputSpec("v1"))
			w.settle()
			return w.current().Name
		}},
		{engine.PhaseChecked, engine.ReasonChecked, func(w *world) string {
			return w.adopt(engine.TriggerDriftCheck)
		}},
		{engine.PhaseFailed, engine.ReasonPlanFailed, func(w *world) string {
			w.windsor.act = failWith(engine.CommandPlan, "Internal", false)
			w.write(inputSpec("v1"))
			w.settle()
			return w.current().Name
		}},
		{engine.PhaseSuperseded, engine.ReasonSuperseded, func(w *world) string {
			w.write(inputSpec("v1"))
			w.reconcile()
			old := w.current().Name
			w.write(inputSpec("v2"))
			w.reconcile()
			return old
		}},
	} {
		t.Run(string(test.phase), func(t *testing.T) {
			w := newWorld(t)
			w.wantPhase(test.reach(w), test.phase, test.reason)
		})
	}
}

// adopt makes a run with the trigger the current run of the context, because no
// rule starts such a run yet, and brings it to rest. It returns its name.
func (w *world) adopt(trigger engine.Trigger) string {
	w.Helper()
	w.write(inputSpec("v1"))
	w.settle()
	applied := w.current()
	spec := applied.Spec
	spec.Trigger = trigger
	_, err := w.store.CreateRun(w.ctx, engine.Run{Name: "prod-later", Spec: spec})
	w.must(err)
	c := w.context()
	c.Status.CurrentRun = "prod-later"
	_, err = w.store.UpdateContextStatus(w.ctx, c)
	w.must(err)
	w.settle()
	return "prod-later"
}

func TestDriftCheckNeverApplies(t *testing.T) {
	w := newWorld(t)
	name := w.adopt(engine.TriggerDriftCheck)
	w.wantPhase(name, engine.PhaseChecked, engine.ReasonChecked)
	if applied := w.windsor.applied(); len(applied) != 1 {
		t.Errorf("windsor applied the runs %q", applied)
	}
}

func TestRepairIsRefused(t *testing.T) {
	w := newWorld(t)
	name := w.adopt(engine.TriggerRepair)
	w.wantPhase(name, engine.PhaseFailed, engine.ReasonPlanNotJudged)
	if applied := w.windsor.applied(); len(applied) != 1 {
		t.Errorf("windsor applied the runs %q", applied)
	}
}

func TestAppliedRun(t *testing.T) {
	w := newWorld(t)
	spec := inputSpec("v1")
	w.write(spec)
	w.settle()
	w.wantApplied(spec)

	r := w.current()
	if r.Status.PlanRef == "" || r.Status.PlanDigest == "" || r.Status.Changes == nil {
		t.Errorf("the run does not record its plan: %+v", r.Status)
	} else if r.Status.Changes.Create != 1 || r.Status.Changes.Change != 1 || r.Status.Changes.Delete != 0 {
		t.Errorf("the changes are %+v", *r.Status.Changes)
	}
	if started := w.windsor.startedCommands(); len(started) != 2 {
		t.Errorf("the engine started the commands %q", started)
	}
	c := w.context()
	if c.Status.ObservedGeneration != c.Generation {
		t.Errorf("the observed generation is %d, want %d", c.Status.ObservedGeneration, c.Generation)
	}
	sources := c.Status.LastApplied.Sources
	if len(sources) != 1 || sources[0].Digest != digest("v1") {
		t.Errorf("the applied sources are %+v", sources)
	}
	before := len(w.runs())
	w.settle()
	if after := len(w.runs()); after != before {
		t.Errorf("a context at rest got %d more runs", after-before)
	}
}

func TestApplyGetsTheStoredPlan(t *testing.T) {
	w := newWorld(t)
	var planned, given string
	w.windsor.act = func(c engine.Command, input engine.Input) engine.Report {
		report := goodWindsor(c, input)
		if c.Kind == engine.CommandPlan {
			planned = string(report.Document)
		} else {
			given = string(input.Plan)
		}
		return report
	}
	w.write(inputSpec("v1"))
	w.settle()
	if planned == "" || planned != given {
		t.Errorf("the apply got the plan %q, want %q", given, planned)
	}
}

func TestNewInput(t *testing.T) {
	newer := inputSpec("v2")
	t.Run("after an apply, the context is not ready", func(t *testing.T) {
		w := newWorld(t)
		w.write(inputSpec("v1"))
		w.settle()
		w.write(newer)
		w.reconcile()
		c := w.context()
		if len(c.Status.Conditions) != 1 {
			t.Fatalf("the conditions are %+v", c.Status.Conditions)
		}
		got := c.Status.Conditions[0]
		if got.Type != engine.ConditionReady || got.Status != engine.StatusUnknown || got.ObservedGeneration != c.Generation {
			t.Errorf("the condition is %+v, want Ready Unknown for the generation %d", got, c.Generation)
		}
	})
	t.Run("while a run plans", func(t *testing.T) {
		w := newWorld(t)
		w.write(inputSpec("v1"))
		plan := w.reconcile().Command
		old := w.current().Name
		w.write(newer)
		w.reconcile()
		w.wantPhase(old, engine.PhaseSuperseded, engine.ReasonSuperseded)
		if _, running := w.windsor.ref(plan); running {
			t.Error("the plan of the replaced run still runs")
		}
		w.settle()
		w.wantApplied(newer)
		if applied := w.windsor.applied(); len(applied) != 1 {
			t.Errorf("windsor applied the runs %q", applied)
		}
	})
	t.Run("after the plan and before the apply", func(t *testing.T) {
		w := newWorld(t)
		w.write(inputSpec("v1"))
		w.next()
		old := w.current().Name
		w.write(newer)
		w.settle()
		w.wantPhase(old, engine.PhaseSuperseded, engine.ReasonSuperseded)
		w.wantApplied(newer)
		if applied := w.windsor.applied(); len(applied) != 1 {
			t.Errorf("windsor applied the runs %q", applied)
		}
	})
	t.Run("while a run is held", func(t *testing.T) {
		w := newWorld(t)
		w.engine.HoldEveryPlan()
		w.write(inputSpec("v1"))
		w.settle()
		old := w.current().Name
		w.write(newer)
		w.settle()
		w.wantPhase(old, engine.PhaseSuperseded, engine.ReasonSuperseded)
		w.wantPhase(w.current().Name, engine.PhaseHeld, engine.ReasonHeld)
		if applied := w.windsor.applied(); len(applied) != 0 {
			t.Errorf("windsor applied the held runs %q", applied)
		}
	})
	t.Run("while a run applies", func(t *testing.T) {
		w := newWorld(t)
		w.write(inputSpec("v1"))
		w.next()
		apply := w.reconcile().Command
		old := w.current().Name
		w.write(inputSpec("v1.5"))
		if got := w.reconcile().Command; got != apply {
			t.Errorf("the engine waits for %q, want the apply %q", got, apply)
		}
		w.write(newer)
		w.wantPhase(old, engine.PhaseApplying, engine.ReasonApplying)
		if n := len(w.runs()); n != 1 {
			t.Errorf("there are %d runs during the apply", n)
		}
		w.settle()
		w.wantPhase(old, engine.PhaseApplied, engine.ReasonApplied)
		w.wantApplied(newer)
		if applied := w.windsor.applied(); len(applied) != 2 {
			t.Errorf("windsor applied the runs %q, want the old input and the newest", applied)
		}
	})
	t.Run("after a run failed", func(t *testing.T) {
		w := newWorld(t)
		w.windsor.act = failWith(engine.CommandPlan, "Internal", false)
		w.write(inputSpec("v1"))
		w.settle()
		w.windsor.act = goodWindsor
		w.write(newer)
		w.settle()
		w.wantApplied(newer)
	})
}

// TestPlansThatNoRuleJudges has each good plan that this version refuses.
func TestPlansThatNoRuleJudges(t *testing.T) {
	change := func(action string) func(map[string]any) {
		return func(d map[string]any) { d["changes"] = []any{map[string]any{"action": action}} }
	}
	deletes := func(status string) func(map[string]any) {
		return func(d map[string]any) {
			d["kustomizations"] = []any{map[string]any{"name": "dns", "deletes": map[string]any{"status": status}}}
		}
	}
	for name, edit := range map[string]func(map[string]any){
		"a delete":             change("delete"),
		"an unknown action":    change("replace"),
		"unknown deletes":      deletes("unknown"),
		"deletes not checked":  deletes("notChecked"),
		"a new deletes status": deletes("guessed"),
		"a delete among others": func(d map[string]any) {
			d["changes"] = append(d["changes"].([]any), map[string]any{"action": "delete"})
		},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			w.windsor.act = editDocument(engine.CommandPlan, edit)
			w.write(inputSpec("v1"))
			w.settle()
			w.wantNotJudged()
		})
	}
	t.Run("no Kustomizations after an apply", func(t *testing.T) {
		w := newWorld(t)
		w.write(inputSpec("v1"))
		w.settle()
		spec := inputSpec("v2")
		spec.Blueprint = json.RawMessage(`{"sources":[],"kustomize":[]}`)
		w.write(spec)
		w.settle()
		w.wantNotJudged()
	})
	t.Run("another digest for an applied version", func(t *testing.T) {
		w := newWorld(t)
		w.write(inputSpec("v1"))
		w.settle()
		spec := inputSpec("v1")
		spec.Blueprint = json.RawMessage(strings.ReplaceAll(string(spec.Blueprint), digest("v1"), digest("moved")))
		w.write(spec)
		w.settle()
		w.wantNotJudged()
	})
}

// wantNotJudged wants that the current run stopped before its apply, for good.
func (w *world) wantNotJudged() {
	w.Helper()
	r := w.current()
	w.wantPhase(r.Name, engine.PhaseFailed, engine.ReasonPlanNotJudged)
	for _, applied := range w.windsor.applied() {
		if applied == r.Name {
			w.Error("windsor applied the plan")
		}
	}
	if r.Status.Apply != nil {
		w.Errorf("the run has an apply: %+v", r.Status.Apply)
	}
	if r.Status.PlanRef == "" {
		w.Error("the run does not record the plan that it refused")
	}
}

func TestRetries(t *testing.T) {
	for _, test := range []struct {
		name    string
		windsor func(engine.Command, engine.Input) engine.Report
		reason  string
		retried bool
	}{
		{"a plan that can succeed later", failWith(engine.CommandPlan, "Timeout", true), engine.ReasonPlanFailed, true},
		{"a plan that cannot", failWith(engine.CommandPlan, "InvalidInput", false), engine.ReasonPlanFailed, false},
		{"an apply that can succeed later", failWith(engine.CommandApply, "Timeout", true), engine.ReasonApplyFailed, true},
		{"an apply that cannot", failWith(engine.CommandApply, "NotReady", false), engine.ReasonApplyFailed, false},
		{"an apply that finds another plan", failWith(engine.CommandApply, engine.ClassPlanDiffers, false), engine.ReasonApplyFailed, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			w := newWorld(t)
			w.windsor.act = test.windsor
			w.write(inputSpec("v1"))
			result := w.reconcile()
			for result.Command != "" {
				w.finish(result.Command)
				result = w.reconcile()
			}
			failed := w.current().Name
			w.wantPhase(failed, engine.PhaseFailed, test.reason)
			if retried := result.After > 0; retried != test.retried {
				t.Fatalf("after the failure the engine returns %+v", result)
			}
			if !test.retried {
				return
			}
			w.windsor.act = goodWindsor
			w.settle()
			w.wantApplied(inputSpec("v1"))
			if retry := w.current(); retry.Spec.RetryOf != failed {
				t.Errorf("the new run names %q in RetryOf, want %q", retry.Spec.RetryOf, failed)
			}
			w.wantPhase(failed, engine.PhaseFailed, test.reason)
			if started := w.windsor.startedCommands(); !strings.HasSuffix(started[len(started)-2], "-plan") {
				t.Errorf("the retry did not plan again: %q", started)
			}
		})
	}
}

func TestRetryWaitsLonger(t *testing.T) {
	w := newWorld(t)
	w.windsor.act = failWith(engine.CommandPlan, "Timeout", true)
	w.write(inputSpec("v1"))
	var waits []time.Duration
	for len(waits) < 12 {
		result := w.reconcile()
		if result.Command != "" {
			w.finish(result.Command)
			continue
		}
		w.pass(result.After - time.Second)
		runs := len(w.runs())
		if early := w.reconcile(); early.After != time.Second || len(w.runs()) != runs {
			t.Fatalf("a second before the retry the engine returns %+v and there are %d runs", early, len(w.runs()))
		}
		w.pass(time.Second)
		waits = append(waits, result.After)
	}
	if waits[0] != 5*time.Second || waits[1] != 10*time.Second || waits[11] != 10*time.Minute {
		t.Errorf("the engine waits %v", waits)
	}
}

func TestLostCommand(t *testing.T) {
	lose := map[string]func(f *fakeWindsor, name string){
		"stopped": func(f *fakeWindsor, name string) { f.end(name, engine.StateLost, "it was stopped") },
		"deleted": func(f *fakeWindsor, name string) { f.remove(name) },
	}
	for how, lose := range lose {
		for _, kind := range []engine.CommandKind{engine.CommandPlan, engine.CommandApply} {
			for _, gotInput := range []bool{false, true} {
				name := string(kind) + " " + how
				if gotInput {
					name += " after its input"
				}
				t.Run(name, func(t *testing.T) {
					w := newWorld(t)
					w.write(inputSpec("v1"))
					if kind == engine.CommandApply {
						w.next()
					}
					command := w.reconcile().Command
					if gotInput {
						ref, _ := w.windsor.ref(command)
						_, err := w.engine.Input(w.ctx, ref)
						w.must(err)
						w.windsor.received(command)
					}
					lost := w.current().Name
					lose(w.windsor, command)
					w.settle()
					w.wantPhase(lost, engine.PhaseFailed, engine.ReasonCommandLost)
					w.wantApplied(inputSpec("v1"))
					if retry := w.current(); retry.Spec.RetryOf != lost {
						t.Errorf("the new run names %q in RetryOf, want %q", retry.Spec.RetryOf, lost)
					}
				})
			}
		}
	}
}

func TestMissingRun(t *testing.T) {
	t.Run("while it plans", func(t *testing.T) {
		w := newWorld(t)
		w.write(inputSpec("v1"))
		w.reconcile()
		old := w.current().Name
		w.must(w.store.DeleteRun(w.ctx, old))
		w.settle()
		w.wantApplied(inputSpec("v1"))
		if retry := w.current(); retry.Name == old || retry.Spec.RetryOf != old {
			t.Errorf("run %s names %q in RetryOf, want %q", retry.Name, retry.Spec.RetryOf, old)
		}
	})
	t.Run("while its apply runs", func(t *testing.T) {
		w := newWorld(t)
		w.write(inputSpec("v1"))
		w.next()
		apply := w.reconcile().Command
		old := w.current().Name
		ref, _ := w.windsor.ref(apply)
		_, err := w.engine.Input(w.ctx, ref)
		w.must(err)
		w.windsor.received(apply)
		w.must(w.store.DeleteRun(w.ctx, old))
		w.write(inputSpec("v2"))
		if got := w.reconcile().Command; got != apply {
			t.Fatalf("the engine waits for %q, want the apply %q of the deleted run", got, apply)
		}
		w.windsor.end(apply, engine.StateExited, "it ended")
		w.settle()
		w.wantApplied(inputSpec("v2"))
	})
}

func TestReplacedSecret(t *testing.T) {
	w := newWorld(t)
	w.write(inputSpec("v1"))
	w.next()
	apply := w.reconcile().Command
	old := w.current().Name
	w.must(w.store.DeleteSecret(w.ctx, secretName))
	w.must(w.store.CreateSecret(w.ctx, secretName, handoffValues("other")))
	w.finish(apply)
	w.settle()
	if applied := w.windsor.applied(); len(applied) > 0 && applied[0] == old {
		t.Error("windsor applied a plan with the values of another Secret")
	}
	if phase := w.run(old).Status.Phase; phase != engine.PhaseFailed {
		t.Errorf("the run is in the phase %s", phase)
	}
}

func TestDeletedContext(t *testing.T) {
	w := newWorld(t)
	w.write(inputSpec("v1"))
	w.next()
	apply := w.reconcile().Command
	name := w.current().Name
	w.must(w.store.DeleteContext(w.ctx, contextName))
	if got := w.reconcile().Command; got != apply {
		t.Fatalf("the engine waits for %q, want the apply %q", got, apply)
	}
	w.finish(apply)
	w.settle()
	w.wantPhase(name, engine.PhaseApplied, engine.ReasonApplied)
}
