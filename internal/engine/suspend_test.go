package engine_test

import (
	"testing"

	"github.com/windsorcli/controller/internal/engine"
)

func suspended(spec engine.ContextSpec) engine.ContextSpec {
	spec.Suspend = true
	return spec
}

// wantSuspended wants the condition Suspended with the status and the reason,
// and the status of the context at its present generation. An empty status
// wants no condition.
func (w *world) wantSuspended(status engine.ConditionStatus, reason string) {
	w.Helper()
	c := w.context()
	got := c.Status.Condition(engine.ConditionSuspended)
	if got.Status != status || got.Reason != reason {
		w.Errorf("the condition Suspended is %q with the reason %q, want %q and %q", got.Status, got.Reason, status, reason)
	}
	if c.Status.ObservedGeneration != c.Generation {
		w.Errorf("the observed generation is %d, want %d", c.Status.ObservedGeneration, c.Generation)
	}
}

func (w *world) wantRuns(n int) {
	w.Helper()
	if runs := w.runs(); len(runs) != n {
		w.Errorf("there are %d runs, want %d: %+v", len(runs), n, runs)
	}
}

func TestSuspend(t *testing.T) {
	t.Run("a change of suspend alone makes no run", func(t *testing.T) {
		w := newWorld(t)
		w.write(inputSpec("v1"))
		w.settle()
		w.write(suspended(inputSpec("v1")))
		w.settle()
		w.wantSuspended(engine.StatusTrue, engine.ReasonSuspended)
		w.wantRuns(1)
		w.write(inputSpec("v1"))
		w.settle()
		w.wantSuspended(engine.StatusFalse, engine.ReasonAwaitingHandoff)
		w.wantRuns(1)
		spec := inputSpec("v1")
		spec.Drift.Action = "Repair"
		w.write(spec)
		w.settle()
		w.wantSuspended(engine.StatusFalse, engine.ReasonAwaitingHandoff)
		w.wantRuns(1)
	})

	t.Run("a handoff that arrives while suspended starts nothing", func(t *testing.T) {
		w := newWorld(t)
		w.write(inputSpec("v1"))
		w.settle()
		w.write(suspended(inputSpec("v2")))
		w.settle()
		w.wantRuns(1)
		w.write(inputSpec("v2"))
		w.settle()
		w.wantSuspended(engine.StatusFalse, engine.ReasonAwaitingHandoff)
		w.wantRuns(1)
	})

	t.Run("a new handoff applies and ends the condition", func(t *testing.T) {
		w := newWorld(t)
		w.write(inputSpec("v1"))
		w.settle()
		w.write(suspended(inputSpec("v1")))
		w.settle()
		w.write(inputSpec("v1"))
		w.settle()
		w.write(inputSpec("v2"))
		w.next()
		w.wantSuspended(engine.StatusFalse, engine.ReasonAwaitingApply)
		w.settle()
		w.wantSuspended("", "")
		w.wantApplied(inputSpec("v2"))
	})

	t.Run("a handoff that lifts suspend runs", func(t *testing.T) {
		w := newWorld(t)
		w.write(suspended(inputSpec("v1")))
		w.settle()
		w.wantRuns(0)
		w.write(inputSpec("v2"))
		w.settle()
		w.wantSuspended("", "")
		w.wantApplied(inputSpec("v2"))
	})

	t.Run("a context that starts suspended waits for a new handoff", func(t *testing.T) {
		w := newWorld(t)
		w.write(suspended(inputSpec("v1")))
		w.settle()
		w.write(inputSpec("v1"))
		w.settle()
		w.wantSuspended(engine.StatusFalse, engine.ReasonAwaitingHandoff)
		w.wantRuns(0)
	})

	t.Run("a run that plans ends", func(t *testing.T) {
		w := newWorld(t)
		w.write(inputSpec("v1"))
		plan := w.reconcile().Command
		name := w.current().Name
		w.write(suspended(inputSpec("v1")))
		w.settle()
		w.wantPhase(name, engine.PhaseSuperseded, engine.ReasonSuperseded)
		if status, err := w.windsor.Status(w.ctx, plan); err != nil || status.State == engine.StateRunning {
			t.Errorf("the plan command is %+v, %v", status, err)
		}
		if got := w.context().Status.Condition(engine.ConditionReady); got.Status != engine.StatusFalse || got.Reason != engine.ReasonSuspended {
			t.Errorf("the condition Ready is %+v", got)
		}
		w.write(inputSpec("v1"))
		w.settle()
		w.wantRuns(1)
	})

	t.Run("an apply goes on, and the status follows the spec", func(t *testing.T) {
		w := newWorld(t)
		w.write(inputSpec("v1"))
		w.next()
		apply := w.reconcile().Command
		name := w.current().Name
		w.write(suspended(inputSpec("v1")))
		if got := w.reconcile().Command; got != apply {
			t.Fatalf("the engine waits for %q, want the apply %q", got, apply)
		}
		w.wantSuspended(engine.StatusTrue, engine.ReasonSuspended)
		w.finish(apply)
		w.settle()
		w.wantPhase(name, engine.PhaseApplied, engine.ReasonApplied)
		if last := w.context().Status.LastApplied; last == nil || last.Run != name {
			t.Errorf("the last applied run is %+v, want %s", last, name)
		}
		w.wantSuspended(engine.StatusTrue, engine.ReasonSuspended)
	})

	t.Run("a failed run is not tried again after it", func(t *testing.T) {
		w := newWorld(t)
		w.write(inputSpec("v1"))
		w.windsor.act = failWith(engine.CommandPlan, "Timeout", true)
		w.next()
		if result := w.reconcile(); result.After == 0 {
			t.Fatalf("the engine waits for no retry: %+v", result)
		}
		w.write(suspended(inputSpec("v1")))
		w.settle()
		w.write(inputSpec("v1"))
		w.settle()
		w.wantRuns(1)
	})

	t.Run("the apply of a deleted run ends before the next handoff starts", func(t *testing.T) {
		w := newWorld(t)
		w.write(inputSpec("v1"))
		w.next()
		apply := w.reconcile().Command
		name := w.current().Name
		w.write(suspended(inputSpec("v1")))
		w.reconcile()
		if err := w.store.DeleteRun(w.ctx, name); err != nil {
			t.Fatal(err)
		}
		w.write(inputSpec("v2"))
		if got := w.reconcile().Command; got != apply {
			t.Fatalf("the engine waits for %q, want the apply %q", got, apply)
		}
		w.wantRuns(0)
		w.finish(apply)
		w.settle()
		w.wantApplied(inputSpec("v2"))
	})
}
