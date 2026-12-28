package engine_test

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/windsorcli/controller/internal/engine"
)

var (
	settings = object("", "ConfigMap", "apps", "settings")
	routes   = object("", "ConfigMap", "apps", "routes")
)

func entry(action string, o engine.ObjectReference) map[string]any {
	c := deleteOf(o)
	c["action"] = action
	return c
}

func changeOf(o engine.ObjectReference) map[string]any { return entry("change", o) }

// changesOf returns n changes of different objects.
func changesOf(n int) []map[string]any {
	var changes []map[string]any
	for i := range n {
		changes = append(changes, changeOf(object("", "ConfigMap", "apps", fmt.Sprintf("settings-%02d", i))))
	}
	return changes
}

func driftSpec(action string) engine.ContextSpec {
	spec := inputSpec("v1")
	spec.Drift.Action = action
	return spec
}

// driftWorld returns a world where the input applied, and where each later plan
// has the changes.
func driftWorld(t *testing.T, spec engine.ContextSpec, changes ...map[string]any) *world {
	t.Helper()
	w := newWorld(t)
	w.write(spec)
	w.settle()
	w.wantApplied(spec)
	w.find(changes...)
	return w
}

// find makes each later plan have the changes.
func (w *world) find(changes ...map[string]any) {
	w.windsor.act = editDocument(engine.CommandPlan, withChanges(changes...))
}

// check waits until the next drift check is due, and brings the context to rest
// again. It returns the newest check.
func (w *world) check() engine.Run {
	w.Helper()
	w.pass(w.checkDue().Sub(w.time()))
	before := len(w.triggered(engine.TriggerDriftCheck))
	w.settle()
	checks := w.triggered(engine.TriggerDriftCheck)
	if len(checks) == 0 || len(checks) == before && before < 20 {
		w.Fatal("no drift check ran")
	}
	return checks[len(checks)-1]
}

// triggered returns the runs with the trigger, the oldest first.
func (w *world) triggered(trigger engine.Trigger) []engine.Run {
	w.Helper()
	runs := slices.DeleteFunc(w.runs(), func(r engine.Run) bool { return r.Spec.Trigger != trigger })
	slices.SortStableFunc(runs, func(a, b engine.Run) int {
		return cmp.Or(a.Status.FinishedAt.Compare(b.Status.FinishedAt), cmp.Compare(a.Name, b.Name))
	})
	return runs
}

// wantDrift wants the result of the last good check in the status of the
// context.
func (w *world) wantDrift(count int32, objects ...engine.ObjectReference) {
	w.Helper()
	c := w.context()
	drift := c.Status.Drift
	if drift == nil {
		w.Fatal("the context has no result of a drift check")
	}
	if drift.Count != count || !slices.Equal(drift.Objects, objects) {
		w.Errorf("the drift is %+v, want %d of %+v", drift, count, objects)
	}
	status, reason := engine.StatusFalse, engine.ReasonNoDrift
	if count > 0 {
		status, reason = engine.StatusTrue, engine.ReasonDriftFound
	}
	drifted := c.Status.Condition(engine.ConditionDrifted)
	if drifted.Status != status || drifted.Reason != reason {
		w.Errorf("the condition Drifted is %+v, want %s and %s", drifted, status, reason)
	}
	if !strings.Contains(drifted.Message, "Terraform layer not observed") {
		w.Errorf("the message %q does not say what the check leaves out", drifted.Message)
	}
	for _, o := range objects[:min(len(objects), 5)] {
		if !strings.Contains(drifted.Message, o.Name) {
			w.Errorf("the message %q does not name %s", drifted.Message, o.Name)
		}
	}
}

// wantRepairs wants the number of repairs that applied, and that windsor applied
// nothing else after the first handoff.
func (w *world) wantRepairs(n int) {
	w.Helper()
	applied := 0
	for _, r := range w.triggered(engine.TriggerRepair) {
		if r.Status.Phase == engine.PhaseApplied {
			applied++
		}
	}
	if applied != n {
		w.Errorf("%d repairs applied, want %d", applied, n)
	}
	if got := w.windsor.applied(); len(got) != n+1 {
		w.Errorf("windsor applied the runs %q, want the handoff and %d repairs", got, n)
	}
}

func (w *world) wantReady(status engine.ConditionStatus, reason string) {
	w.Helper()
	if got := w.context().Status.Condition(engine.ConditionReady); got.Status != status || got.Reason != reason {
		w.Errorf("the condition Ready is %+v, want %q and %q", got, status, reason)
	}
}

func TestDriftReport(t *testing.T) {
	w := driftWorld(t, inputSpec("v1"), changeOf(settings), entry("create", routes), entry("unknown", object("", "Secret", "apps", "token")))
	if c := w.context(); c.Status.Drift != nil || c.Status.Condition(engine.ConditionDrifted).Type != "" {
		t.Errorf("the context has drift before its first check: %+v", c.Status)
	}
	r := w.check()
	w.wantPhase(r.Name, engine.PhaseChecked, engine.ReasonChecked)
	if r.Spec.Context.Generation != 1 || r.Status.Apply != nil {
		t.Errorf("the check is %+v", r)
	}
	w.wantDrift(2, routes, settings)
	first := w.context().Status.Drift.CheckedAt

	w.check()
	if second := w.context().Status.Drift.CheckedAt; !second.After(first) {
		t.Errorf("the second check was at %s, and the first at %s", second, first)
	}
	w.find(entry("unknown", object("", "Secret", "apps", "token")))
	w.check()
	w.wantDrift(0)
	w.wantRepairs(0)
	if repairs := w.triggered(engine.TriggerRepair); len(repairs) != 0 {
		t.Errorf("the engine made the repairs %+v", repairs)
	}
}

func TestDriftInterval(t *testing.T) {
	for name, test := range map[string]struct{ interval, want time.Duration }{
		"the default": {0, time.Hour},
		"a short one": {10 * time.Second, 10 * time.Second},
	} {
		t.Run(name, func(t *testing.T) {
			spec := inputSpec("v1")
			spec.Drift.Interval = test.interval
			w := driftWorld(t, spec)
			w.pass(test.want - time.Second)
			if result := w.reconcile(); result.After != time.Second || result.Command != "" {
				t.Errorf("the engine returns %+v one second before the check is due", result)
			}
			w.wantRuns(1)
			w.pass(time.Second)
			if result := w.reconcile(); result.Command == "" {
				t.Errorf("the engine returns %+v when the check is due", result)
			}
			w.wantRuns(2)
		})
	}
}

func TestDriftNamesALimitedNumberOfObjects(t *testing.T) {
	w := driftWorld(t, inputSpec("v1"), changesOf(120)...)
	w.check()
	drift := w.context().Status.Drift
	if drift.Count != 120 || len(drift.Objects) != 100 {
		t.Errorf("the drift has the count %d and %d objects", drift.Count, len(drift.Objects))
	}
	if message := w.context().Status.Condition(engine.ConditionDrifted).Message; !strings.Contains(message, "and 115 more") {
		t.Errorf("the message is %q", message)
	}
}

// TestAFailedCheckIsNoDrift lets a check fail after one that found drift.
func TestAFailedCheckIsNoDrift(t *testing.T) {
	newSecret := func(w *world) {
		w.must(w.store.DeleteSecret(w.ctx, secretName))
		w.must(w.store.CreateSecret(w.ctx, secretName, handoffValues("db")))
	}
	for _, test := range []struct {
		name, reason string
		fail         func(w *world)
	}{
		{"an error that can pass", engine.ReasonPlanFailed, func(w *world) {
			w.windsor.act = failWith(engine.CommandPlan, "ClusterUnavailable", true)
		}},
		{"an error that stays", engine.ReasonPlanFailed, func(w *world) {
			w.windsor.act = failWith(engine.CommandPlan, "Internal", false)
		}},
		{"a limit", engine.ReasonPlanFailed, func(w *world) {
			w.windsor.act = editDocument(engine.CommandPlan, func(d map[string]any) { delete(d, "changes") })
		}},
		{"another Secret with the same name", engine.ReasonSecretReplaced, newSecret},
	} {
		t.Run(test.name, func(t *testing.T) {
			w := driftWorld(t, driftSpec(engine.DriftReport), changeOf(settings))
			w.check()
			before := w.context().Status
			test.fail(w)
			w.pass(time.Hour)
			for w.current().Status.Phase != engine.PhaseFailed {
				if result := w.reconcile(); result.Command != "" {
					w.finish(result.Command)
				}
			}
			w.wantPhase(w.current().Name, engine.PhaseFailed, test.reason)
			after := w.context().Status
			if !after.Drift.CheckedAt.Equal(before.Drift.CheckedAt) || after.Drift.Count != 1 {
				t.Errorf("the drift changed from %+v to %+v", before.Drift, after.Drift)
			}
			if got, want := after.Condition(engine.ConditionDrifted), before.Condition(engine.ConditionDrifted); got != want {
				t.Errorf("the condition Drifted changed from %+v to %+v", want, got)
			}
			w.wantRepairs(0)
			if result := w.reconcile(); result.After == 0 || result.After > time.Hour {
				t.Errorf("the engine waits %s for the next check", result.After)
			}
		})
	}
}

func TestRepair(t *testing.T) {
	spec := driftSpec(engine.DriftRepair)
	w := driftWorld(t, spec, changeOf(settings))
	handoff := w.current()
	w.check()
	w.wantRepairs(1)
	w.wantApplied(spec)
	r := w.current()
	if r.Spec.Trigger != engine.TriggerRepair || !r.Spec.Input.SameAs(spec) || r.Spec.Context.Generation != handoff.Spec.Context.Generation {
		t.Errorf("the repair is %+v", r.Spec)
	}
	if len(r.Status.Holds) != 0 {
		t.Errorf("the repair has the holds %+v", r.Status.Holds)
	}
	if c := w.context(); c.Status.Drift != nil || c.Status.Condition(engine.ConditionDrifted).Type != "" {
		t.Errorf("the context still has the drift that the repair removed: %+v", c.Status)
	}
	w.find()
	w.check()
	w.wantDrift(0)
	w.wantRepairs(1)
}

func TestARepairNeverDeletes(t *testing.T) {
	recreated := changeOf(settings)
	recreated["action"], recreated["recreate"] = "delete", true
	for name, forbidden := range map[string]map[string]any{
		"a delete":                          deleteOf(oldConfigMap),
		"an object that is created again":   recreated,
		"a change that has to create again": deleteOf(settings, "recreate"),
	} {
		spec := driftSpec(engine.DriftRepair)
		spec.Removals = []engine.ObjectReference{oldConfigMap, settings}
		t.Run(name+" in the plan of the check", func(t *testing.T) {
			w := driftWorld(t, spec, changeOf(routes), forbidden)
			w.check()
			if drift := w.context().Status.Drift; drift == nil || drift.Count != 2 {
				t.Errorf("the drift is %+v", drift)
			}
			if message := w.context().Status.Condition(engine.ConditionDrifted).Message; !strings.Contains(message, "No repair starts") {
				t.Errorf("the message is %q", message)
			}
			if repairs := w.triggered(engine.TriggerRepair); len(repairs) != 0 {
				t.Errorf("the engine made the repairs %+v", repairs)
			}
			w.wantRepairs(0)
		})
		t.Run(name+" in the plan of the repair", func(t *testing.T) {
			w := driftWorld(t, spec)
			w.windsor.act = func(c engine.Command, input engine.Input) engine.Report {
				changes := []map[string]any{changeOf(routes)}
				if w.run(c.Run).Spec.Trigger == engine.TriggerRepair {
					changes = append(changes, forbidden)
				}
				return editDocument(engine.CommandPlan, withChanges(changes...))(c, input)
			}
			w.check()
			repairs := w.triggered(engine.TriggerRepair)
			if len(repairs) != 1 {
				t.Fatalf("the engine made the repairs %+v", repairs)
			}
			w.wantPhase(repairs[0].Name, engine.PhaseSuperseded, engine.ReasonSuperseded)
			if repairs[0].Status.Apply != nil {
				t.Errorf("the repair has the apply command %+v", repairs[0].Status.Apply)
			}
			w.wantRepairs(0)
			w.wantDrift(1, routes)
		})
	}
}

func TestLargeRepair(t *testing.T) {
	unknown := entry("unknown", object("", "Secret", "apps", "token"))
	for _, test := range []struct {
		name       string
		maxChanges int32
		changes    []map[string]any
		held       bool
	}{
		{"10 changes", 0, append(changesOf(10), unknown), false},
		{"11 changes", 0, changesOf(11), true},
		{"a limit of the spec", 2, changesOf(3), true},
	} {
		t.Run(test.name, func(t *testing.T) {
			spec := driftSpec(engine.DriftRepair)
			spec.Drift.MaxChanges = test.maxChanges
			w := driftWorld(t, spec, test.changes...)
			w.check()
			if !test.held {
				w.wantRepairs(1)
				return
			}
			r := w.current()
			w.wantHeld(r, engine.Hold{Reason: engine.HoldTooManyChanges})
			w.pass(24 * time.Hour)
			w.settle()
			w.wantRepairs(0)

			w.approve("yes", r)
			w.settle()
			w.wantRepairs(1)
			w.wantApprovedBy(r.Name, "yes")
		})
	}
}

func TestRepairLoop(t *testing.T) {
	// The order of the changes differs in each plan.
	alternate := func(w *world) {
		plans := 0
		w.windsor.act = func(c engine.Command, input engine.Input) engine.Report {
			changes := []map[string]any{changeOf(settings), changeOf(routes)}
			if plans++; plans%2 == 0 {
				slices.Reverse(changes)
			}
			return editDocument(engine.CommandPlan, withChanges(changes...))(c, input)
		}
	}
	loop := func(t *testing.T) *world {
		w := driftWorld(t, driftSpec(engine.DriftRepair))
		alternate(w)
		for range 3 {
			w.check()
		}
		w.wantRepairs(3)
		w.check()
		w.wantRepairs(3)
		w.wantReady(engine.StatusFalse, engine.ReasonRepairLoop)
		w.wantDrift(2, routes, settings)
		return w
	}

	t.Run("it stops until something changes", func(t *testing.T) {
		w := loop(t)
		for range 30 {
			w.check()
		}
		w.wantRepairs(3)
		w.wantReady(engine.StatusFalse, engine.ReasonRepairLoop)
	})
	t.Run("a handoff that applies ends it", func(t *testing.T) {
		w := loop(t)
		spec := inputSpec("v2")
		spec.Drift.Action = engine.DriftRepair
		w.write(spec)
		w.settle()
		w.wantApplied(spec)
		w.check()
		w.wantApplied(spec)
		if applied := w.windsor.applied(); len(applied) != 6 {
			t.Errorf("windsor applied the runs %q, want a repair after the second handoff", applied)
		}
	})
	t.Run("a check with no drift ends it", func(t *testing.T) {
		w := loop(t)
		w.find()
		w.check()
		w.wantReady(engine.StatusTrue, engine.ReasonApplied)
		alternate(w)
		w.check()
		w.wantRepairs(4)
	})
	t.Run("another difference is repaired", func(t *testing.T) {
		w := loop(t)
		w.find(changeOf(settings))
		w.check()
		w.wantRepairs(4)
	})
	t.Run("a larger limit in the spec continues", func(t *testing.T) {
		w := loop(t)
		spec := driftSpec(engine.DriftRepair)
		spec.Drift.MaxRepairs = 4
		w.write(spec)
		w.settle()
		w.wantRepairs(4)
	})
	t.Run("equal repairs count when others come between them", func(t *testing.T) {
		w := driftWorld(t, driftSpec(engine.DriftRepair))
		for range 3 {
			for _, o := range []engine.ObjectReference{settings, routes} {
				w.find(changeOf(o))
				w.check()
			}
		}
		w.wantRepairs(6)
		w.find(changeOf(settings))
		w.check()
		w.wantRepairs(6)
		w.wantReady(engine.StatusFalse, engine.ReasonRepairLoop)
	})
	t.Run("a repair that fails counts", func(t *testing.T) {
		w := driftWorld(t, driftSpec(engine.DriftRepair))
		w.windsor.act = func(c engine.Command, input engine.Input) engine.Report {
			if c.Kind == engine.CommandApply {
				return failWith(engine.CommandApply, "ReconcileFailed", false)(c, input)
			}
			return editDocument(engine.CommandPlan, withChanges(changeOf(settings)))(c, input)
		}
		for range 6 {
			w.check()
		}
		if applied := w.windsor.applied(); len(applied) != 4 {
			t.Errorf("windsor applied the runs %q, want the handoff and three repairs", applied)
		}
		w.wantReady(engine.StatusFalse, engine.ReasonRepairLoop)
	})
}

func TestDriftAndSuspend(t *testing.T) {
	t.Run("no check starts", func(t *testing.T) {
		w := driftWorld(t, driftSpec(engine.DriftRepair), changeOf(settings))
		w.write(suspended(driftSpec(engine.DriftRepair)))
		w.settle()
		w.pass(5 * time.Hour)
		w.settle()
		w.wantRuns(1)
	})
	t.Run("a check that runs ends with its result and gets no repair", func(t *testing.T) {
		w := driftWorld(t, driftSpec(engine.DriftRepair), changeOf(settings))
		w.pass(time.Hour)
		plan := w.reconcile().Command
		w.write(suspended(driftSpec(engine.DriftRepair)))
		if got := w.reconcile().Command; got != plan {
			t.Fatalf("the engine waits for %q, want the check %q", got, plan)
		}
		w.finish(plan)
		w.settle()
		w.wantPhase(w.current().Name, engine.PhaseChecked, engine.ReasonChecked)
		w.wantDrift(1, settings)
		w.wantRuns(2)
	})
	t.Run("a repair that is held ends", func(t *testing.T) {
		w := driftWorld(t, driftSpec(engine.DriftRepair), changesOf(11)...)
		w.check()
		held := w.current().Name
		w.write(suspended(driftSpec(engine.DriftRepair)))
		w.settle()
		w.wantPhase(held, engine.PhaseSuperseded, engine.ReasonSuperseded)
		w.wantRepairs(0)
	})
	t.Run("checks report after it, and a new handoff permits repairs", func(t *testing.T) {
		w := driftWorld(t, driftSpec(engine.DriftRepair), changeOf(settings))
		w.write(suspended(driftSpec(engine.DriftRepair)))
		w.settle()
		w.write(driftSpec(engine.DriftRepair))
		w.settle()
		for range 3 {
			w.check()
		}
		w.wantSuspended(engine.StatusFalse, engine.ReasonAwaitingHandoff)
		w.wantDrift(1, settings)
		if repairs := w.triggered(engine.TriggerRepair); len(repairs) != 0 {
			t.Errorf("the engine made the repairs %+v", repairs)
		}
		spec := inputSpec("v2")
		spec.Drift.Action = engine.DriftRepair
		w.write(spec)
		w.settle()
		w.wantApplied(spec)
		w.check()
		if repairs := w.triggered(engine.TriggerRepair); len(repairs) != 1 {
			t.Errorf("the engine made the repairs %+v, want one", repairs)
		}
	})
	t.Run("checks use the applied input and not one that arrived while suspended", func(t *testing.T) {
		w := driftWorld(t, inputSpec("v1"), changeOf(settings))
		w.write(suspended(inputSpec("v2")))
		w.settle()
		w.write(inputSpec("v2"))
		w.settle()
		if r := w.check(); !r.Spec.Input.SameAs(inputSpec("v1")) || r.Spec.Context.Generation != 1 {
			t.Errorf("the check has the input %+v of generation %d", r.Spec.Input, r.Spec.Context.Generation)
		}
	})
}

func TestANewHandoffWins(t *testing.T) {
	t.Run("over a check", func(t *testing.T) {
		w := driftWorld(t, inputSpec("v1"), changeOf(settings))
		w.pass(time.Hour)
		w.reconcile()
		check := w.current().Name
		w.write(inputSpec("v2"))
		w.settle()
		w.wantPhase(check, engine.PhaseSuperseded, engine.ReasonSuperseded)
		w.wantApplied(inputSpec("v2"))
	})
	t.Run("over a repair that plans", func(t *testing.T) {
		w := driftWorld(t, driftSpec(engine.DriftRepair), changeOf(settings))
		w.pass(time.Hour)
		w.next()
		w.reconcile()
		repair := w.current()
		if repair.Spec.Trigger != engine.TriggerRepair {
			t.Fatalf("the current run is %+v", repair)
		}
		w.write(inputSpec("v2"))
		w.settle()
		w.wantPhase(repair.Name, engine.PhaseSuperseded, engine.ReasonSuperseded)
		w.wantApplied(inputSpec("v2"))
	})
	t.Run("after a repair that applies", func(t *testing.T) {
		w := driftWorld(t, driftSpec(engine.DriftRepair), changeOf(settings))
		w.pass(time.Hour)
		w.next()
		w.next()
		apply := w.reconcile().Command
		repair := w.current().Name
		w.write(inputSpec("v2"))
		if got := w.reconcile().Command; got != apply {
			t.Fatalf("the engine waits for %q, want the apply %q", got, apply)
		}
		w.settle()
		w.wantPhase(repair, engine.PhaseApplied, engine.ReasonApplied)
		w.wantApplied(inputSpec("v2"))
	})
}

func TestTheActionChanges(t *testing.T) {
	t.Run("to Report while a repair is held", func(t *testing.T) {
		w := driftWorld(t, driftSpec(engine.DriftRepair), changesOf(11)...)
		w.check()
		held := w.current().Name
		w.write(driftSpec(engine.DriftReport))
		w.settle()
		w.wantPhase(held, engine.PhaseSuperseded, engine.ReasonSuperseded)
		w.check()
		w.wantRepairs(0)
	})
	t.Run("to Repair after a check", func(t *testing.T) {
		w := driftWorld(t, driftSpec(engine.DriftReport), changeOf(settings))
		w.check()
		w.write(driftSpec(engine.DriftRepair))
		w.settle()
		w.wantRepairs(1)
	})
}

func TestChecksNeedAnAppliedInput(t *testing.T) {
	t.Run("none before the first apply", func(t *testing.T) {
		w := newWorld(t)
		w.windsor.act = failWith(engine.CommandPlan, "Internal", false)
		w.write(inputSpec("v1"))
		w.settle()
		w.pass(24 * time.Hour)
		w.settle()
		w.wantRuns(1)
	})
	t.Run("none while a newer handoff is held", func(t *testing.T) {
		w := driftWorld(t, inputSpec("v1"), deleteOf(oldConfigMap))
		w.write(inputSpec("v2"))
		w.settle()
		held := w.current().Name
		w.pass(24 * time.Hour)
		w.settle()
		w.wantPhase(held, engine.PhaseHeld, engine.ReasonHeld)
		w.wantRuns(2)
	})
	t.Run("they go on when somebody deletes the current run", func(t *testing.T) {
		w := driftWorld(t, inputSpec("v1"), changeOf(settings))
		check := w.check()
		w.must(w.store.DeleteRun(w.ctx, check.Name))
		w.settle()
		if handoffs := w.triggered(engine.TriggerHandoff); len(handoffs) != 1 {
			t.Errorf("the engine planned the applied input again: %+v", handoffs)
		}
		if checks := w.triggered(engine.TriggerDriftCheck); len(checks) != 1 {
			t.Errorf("the checks are %+v, want a new one", checks)
		}
	})
}
