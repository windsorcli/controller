package engine_test

import (
	"slices"
	"testing"
	"time"

	"github.com/windsorcli/controller/internal/engine"
)

// kept is the number of finished runs that a context keeps for each trigger.
const kept = 20

// TestDriftChecksDoNotPushOutTheAppliedRun lets a context check for longer than
// it keeps the checks, and then repair the input of its first run.
func TestDriftChecksDoNotPushOutTheAppliedRun(t *testing.T) {
	w := driftWorld(t, inputSpec("v1"))
	applied := w.current()
	for range kept + 10 {
		w.check()
	}
	if checks := w.triggered(engine.TriggerDriftCheck); len(checks) > kept+1 {
		t.Errorf("the context keeps %d checks, want at most %d", len(checks), kept+1)
	}
	if r := w.run(applied.Name); r.Status.Phase != engine.PhaseApplied {
		t.Errorf("the applied run is %+v", r.Status)
	}

	w.find(changeOf(settings))
	w.write(driftSpec(engine.DriftRepair))
	w.settle()
	w.check()
	w.wantRepairs(1)
	w.wantApplied(driftSpec(engine.DriftRepair))
}

// TestRepairsAreKeptForTheCount sets a limit above the number of runs that a
// context keeps.
func TestRepairsAreKeptForTheCount(t *testing.T) {
	spec := driftSpec(engine.DriftRepair)
	spec.Drift.MaxRepairs = kept + 5
	w := driftWorld(t, spec, changeOf(settings))
	for range kept + 10 {
		w.check()
	}
	w.wantRepairs(kept + 5)
	w.wantReady(engine.StatusFalse, engine.ReasonRepairLoop)
}

// TestTheEndOfALoopIsKept starts to count again after a check with no drift that
// is older than all checks that the context keeps.
func TestTheEndOfALoopIsKept(t *testing.T) {
	w := driftWorld(t, driftSpec(engine.DriftRepair), changeOf(settings))
	for range 2 {
		w.check()
	}
	w.find()
	w.check()
	w.find(deleteOf(settings))
	for range kept + 5 {
		w.check()
	}
	w.find(changeOf(settings))
	w.check()
	w.wantRepairs(3)
	w.check()
	w.wantRepairs(4)
}

func TestOldHandoffsAreDeleted(t *testing.T) {
	w := newWorld(t)
	w.windsor.act = failWith(engine.CommandPlan, "Internal", false)
	var names []string
	for range kept + 5 {
		w.write(inputSpec("v1"))
		w.settle()
		w.write(inputSpec("v2"))
		w.settle()
		names = append(names, w.current().Name)
		w.pass(time.Minute)
	}
	runs := w.runs()
	if len(runs) > kept+1 {
		t.Errorf("the context keeps %d runs, want at most %d", len(runs), kept+1)
	}
	for _, name := range names[len(names)-kept/2:] {
		if !slices.ContainsFunc(runs, func(r engine.Run) bool { return r.Name == name }) {
			t.Errorf("the context does not keep the recent run %s", name)
		}
	}
}

// TestFailedPlansDoNotPushOutAppliedHandoffs plans an input again and again
// while windsor cannot, and then hands over an old version with another digest.
func TestFailedPlansDoNotPushOutAppliedHandoffs(t *testing.T) {
	w := newWorld(t)
	for _, version := range []string{"v1", "v2"} {
		w.write(inputSpec(version))
		w.settle()
		w.wantApplied(inputSpec(version))
		w.pass(time.Minute)
	}
	w.windsor.act = failWith(engine.CommandPlan, "Unavailable", true)
	w.write(inputSpec("v3"))
	for range kept + 10 {
		w.next()
		w.pass(w.reconcile().After)
	}
	if runs := w.runs(); len(runs) > kept+4 {
		t.Errorf("the context keeps %d runs, want at most %d", len(runs), kept+4)
	}

	w.windsor.act = goodWindsor
	moved := inputSpec("v1")
	moved.Blueprint = blueprintOf("oci://ghcr.io/windsorcli/core:v1", digest("moved"), "dns")
	w.write(moved)
	w.settle()
	r := w.current()
	w.wantPhase(r.Name, engine.PhaseHeld, engine.ReasonHeld)
	if holds := r.Status.Holds; len(holds) != 1 || holds[0].Reason != engine.HoldSourceChanged {
		t.Errorf("the holds are %+v, want one with the reason %s", holds, engine.HoldSourceChanged)
	}
}

// TestOtherRepairsDoNotPushOutCountedOnes repairs one difference until the
// controller stops, and then has many repairs that this count leaves out.
func TestOtherRepairsDoNotPushOutCountedOnes(t *testing.T) {
	const limit = 3
	unchanged := func(w *world) {
		w.windsor.act = func(c engine.Command, input engine.Input) engine.Report {
			if c.Kind == engine.CommandPlan {
				return editDocument(engine.CommandPlan, withChanges(changeOf(routes)))(c, input)
			}
			return engine.Report{ExitCode: 1, Document: goodDocument(c.Kind, input, func(d map[string]any) {
				d["result"] = "Failed"
				d["clusterChanged"] = false
				d["error"] = map[string]any{"class": "Internal", "message": "windsor failed", "retryable": false}
			})}
		}
		for range kept + 5 {
			w.check()
		}
	}
	others := func(w *world) {
		for _, change := range changesOf(kept + 5) {
			w.find(change)
			w.check()
		}
	}
	for name, more := range map[string]func(*world){
		"repairs that changed nothing":     unchanged,
		"repairs of different differences": others,
	} {
		t.Run(name, func(t *testing.T) {
			w := driftWorld(t, driftSpec(engine.DriftRepair), changeOf(settings))
			for range limit + 1 {
				w.check()
			}
			w.wantRepairs(limit)
			w.wantReady(engine.StatusFalse, engine.ReasonRepairLoop)
			more(w)

			before := len(w.windsor.applied())
			w.find(changeOf(settings))
			w.check()
			if applied := w.windsor.applied(); len(applied) != before {
				t.Errorf("windsor applied %d more runs, want none", len(applied)-before)
			}
			w.wantReady(engine.StatusFalse, engine.ReasonRepairLoop)
		})
	}
}
