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
