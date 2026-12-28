package engine_test

import (
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/windsorcli/controller/internal/engine"
)

const approver = "first@example.com"

var oldConfigMap = object("", "ConfigMap", "apps", "old")

// holdDeletes makes every plan delete an object that no user saw. Every plan has
// the same digest.
func (w *world) holdDeletes() {
	w.windsor.act = heldWindsor
}

func heldWindsor(c engine.Command, input engine.Input) engine.Report {
	return editDocument(engine.CommandPlan, func(d map[string]any) {
		withChanges(deleteOf(oldConfigMap))(d)
		d["planDigest"] = digest("the plan")
	})(c, input)
}

// approve creates an approval of the run with its full plan digest.
func (w *world) approve(name string, r engine.Run) {
	w.Helper()
	w.approveDigest(name, r.Name, r.Status.PlanDigest)
}

func (w *world) approveDigest(name, run, planDigest string) {
	w.Helper()
	w.must(w.store.CreateApproval(w.ctx, engine.Approval{
		Name: name, Run: run, PlanDigest: planDigest, ApprovedBy: approver,
	}))
}

// heldWorld returns a world with a held run.
func heldWorld(t *testing.T) (*world, engine.Run) {
	t.Helper()
	w := newWorld(t)
	w.holdDeletes()
	r := w.hand(inputSpec("v1").Blueprint)
	w.wantStillHeld(r.Name)
	return w, r
}

func (w *world) wantStillHeld(run string) {
	w.Helper()
	r := w.run(run)
	w.wantHeld(r, engine.Hold{Reason: engine.HoldDeleteNotShown, Object: &oldConfigMap})
	if r.Status.Approval != nil {
		w.Errorf("the held run %s has the approval %+v", run, r.Status.Approval)
	}
}

// wantApprovedBy wants that the run applied its plan once because of the
// approval.
func (w *world) wantApprovedBy(run, approval string) {
	w.Helper()
	r := w.run(run)
	w.wantPhase(run, engine.PhaseApplied, engine.ReasonApplied)
	if want := (engine.ApprovalRecord{Name: approval, ApprovedBy: approver}); r.Status.Approval == nil || *r.Status.Approval != want {
		w.Errorf("the run %s has the approval %+v, want %+v", run, r.Status.Approval, want)
	}
	if applied := w.windsor.applied(); !slices.Contains(applied, run) {
		w.Errorf("windsor applied the runs %q, want %s", applied, run)
	}
}

func TestApproval(t *testing.T) {
	t.Run("only the full digest releases the run", func(t *testing.T) {
		w, r := heldWorld(t)
		w.approveDigest("a", r.Name, digest("another plan"))
		w.approveDigest("b", r.Name, r.Status.PlanDigest[:len("sha256:")+12])
		w.approveDigest("c", r.Name, "")
		w.settle()
		w.wantStillHeld(r.Name)
		w.approve("d", r)
		w.settle()
		w.wantApprovedBy(r.Name, "d")
	})

	t.Run("an approval of another run releases nothing", func(t *testing.T) {
		w, r := heldWorld(t)
		w.approveDigest("a", "prod-other", r.Status.PlanDigest)
		w.settle()
		w.wantStillHeld(r.Name)
	})

	t.Run("one approval covers every hold", func(t *testing.T) {
		w := newWorld(t)
		w.windsor.act = editDocument(engine.CommandPlan, func(d map[string]any) {
			withChanges(deleteOf(oldConfigMap), deleteOf(object("", "ConfigMap", "apps", "older")))(d)
			deletesOf("unknown")(d)
		})
		r := w.hand(inputSpec("v1").Blueprint)
		if len(r.Status.Holds) != 3 {
			t.Fatalf("the run has the holds %+v, want 3", r.Status.Holds)
		}
		w.approve("a", r)
		w.settle()
		w.wantApprovedBy(r.Name, "a")
		if got := w.run(r.Name).Status.Holds; len(got) != 3 {
			t.Errorf("the applied run has the holds %+v, want 3", got)
		}
	})

	t.Run("the first name of several approvals counts", func(t *testing.T) {
		w, r := heldWorld(t)
		w.approve("b", r)
		w.approve("a", r)
		w.settle()
		w.wantApprovedBy(r.Name, "a")
	})

	t.Run("an approval can come before the hold", func(t *testing.T) {
		w := newWorld(t)
		w.holdDeletes()
		w.write(inputSpec("v1"))
		w.reconcile()
		run := w.current().Name
		w.wantPhase(run, engine.PhasePlanning, engine.ReasonPlanning)
		w.approveDigest("a", run, digest("the plan"))
		w.settle()
		w.wantApprovedBy(run, "a")
		if holds := w.run(run).Status.Holds; len(holds) != 1 {
			t.Errorf("the run has the holds %+v, want 1", holds)
		}
	})

	t.Run("a deleted approval releases nothing", func(t *testing.T) {
		w, r := heldWorld(t)
		w.approve("a", r)
		w.must(w.store.DeleteApproval(w.ctx, "a"))
		w.settle()
		w.wantStillHeld(r.Name)
	})

	t.Run("a delete after the release changes nothing", func(t *testing.T) {
		w, r := heldWorld(t)
		w.approve("a", r)
		w.after = func(call string) {
			if call == "UpdateRunStatus" {
				w.must(w.store.DeleteApproval(w.ctx, "a"))
			}
		}
		w.settle()
		w.wantApprovedBy(r.Name, "a")
	})

	t.Run("an approval of a superseded run releases nothing", func(t *testing.T) {
		w, first := heldWorld(t)
		second := w.hand(inputSpec("v2").Blueprint)
		if first.Status.PlanDigest != second.Status.PlanDigest {
			t.Fatal("the plans have different digests")
		}
		w.approve("a", first)
		w.settle()
		w.wantPhase(first.Name, engine.PhaseSuperseded, engine.ReasonSuperseded)
		w.wantStillHeld(second.Name)
		w.approve("b", second)
		w.settle()
		w.wantApprovedBy(second.Name, "b")
		if applied := w.windsor.applied(); len(applied) != 1 {
			t.Errorf("windsor applied the runs %q, want only %s", applied, second.Name)
		}
	})

	t.Run("an approval of a suspended context releases nothing", func(t *testing.T) {
		w, r := heldWorld(t)
		w.write(suspended(inputSpec("v1")))
		w.approve("a", r)
		w.settle()
		w.wantPhase(r.Name, engine.PhaseSuperseded, engine.ReasonSuperseded)
		if applied := w.windsor.applied(); len(applied) != 0 {
			t.Errorf("windsor applied the runs %q", applied)
		}
	})

	t.Run("a run with no handoff Secret fails", func(t *testing.T) {
		w, r := heldWorld(t)
		w.must(w.store.DeleteSecret(w.ctx, secretName))
		w.approve("a", r)
		w.settle()
		w.wantPhase(r.Name, engine.PhaseFailed, engine.ReasonSecretReplaced)
		if status := w.run(r.Name).Status; status.Approval != nil || status.Apply != nil {
			t.Errorf("the run has the approval %+v and the apply %+v", status.Approval, status.Apply)
		}
	})
}

// TestApprovedPlanDiffers wants a new approval for the run that replaces an
// approved one, also when both plans have the same digest.
func TestApprovedPlanDiffers(t *testing.T) {
	w, first := heldWorld(t)
	w.windsor.act = func(c engine.Command, input engine.Input) engine.Report {
		if c.Kind == engine.CommandPlan {
			return heldWindsor(c, input)
		}
		return failWith(engine.CommandApply, engine.ClassPlanDiffers, false)(c, input)
	}
	w.approve("a", first)
	w.settle()
	w.wantPhase(first.Name, engine.PhaseFailed, engine.ReasonApplyFailed)
	second := w.current()
	if second.Spec.RetryOf != first.Name {
		t.Errorf("the run %s is a retry of %q, want %s", second.Name, second.Spec.RetryOf, first.Name)
	}
	w.wantStillHeld(second.Name)
	w.holdDeletes()
	w.approve("b", second)
	w.settle()
	w.wantApprovedBy(second.Name, "b")
}

// TestNewInputWhileARunIsReleased writes a newer input between each two calls
// that release a held run. The approval never releases the newer run.
func TestNewInputWhileARunIsReleased(t *testing.T) {
	for call, more := 1, true; more; call++ {
		w, first := heldWorld(t)
		w.approve("a", first)
		happened := w.atCall(call, func() { w.write(inputSpec("v2")) })
		w.settle()
		if more = happened(); !more {
			return
		}
		w.settle()
		w.wantStillHeld(w.current().Name)
		if w.current().Name == first.Name {
			t.Error("the newer input has no run")
		}
		if w.run(first.Name).Status.Phase == engine.PhaseApplied {
			w.wantApprovedBy(first.Name, "a")
		} else {
			w.wantPhase(first.Name, engine.PhaseSuperseded, engine.ReasonSuperseded)
		}
		if t.Failed() {
			t.Fatalf("the newer input came after call %d", call)
		}
	}
}

// TestSecretsOfAFailedApply wants that a held run knows the Secrets of the last
// applied run and of a later run that failed while it applied.
func TestSecretsOfAFailedApply(t *testing.T) {
	w := newWorld(t)
	hand := func(version, secret string, values ...string) engine.Run {
		w.pass(time.Minute)
		entries := []any{}
		for _, name := range values {
			entries = append(entries, map[string]any{
				"name": name, "kustomization": "dns", "namespaces": []string{"apps"}, "data": map[string]string{"password": canary},
			})
		}
		data, err := json.Marshal(map[string]any{"schemaVersion": 1, "salt": canary, "secrets": entries})
		w.must(err)
		w.must(w.store.CreateSecret(w.ctx, secret, data))
		spec := inputSpec(version)
		spec.Secret = secret
		w.write(spec)
		w.settle()
		return w.current()
	}
	w.wantRan(hand("v1", "one", "app-token", "old-token"))

	w.windsor.act = failWith(engine.CommandApply, "Internal", false)
	failed := hand("v2", "two", "app-token", "new-token")
	w.wantPhase(failed.Name, engine.PhaseFailed, engine.ReasonApplyFailed)

	w.holdDeletes()
	held := hand("v3", "three", "app-token")
	w.wantStillHeld(held.Name)
	want := []engine.ObjectName{
		{Namespace: "apps", Name: "app-token"}, {Namespace: "apps", Name: "new-token"}, {Namespace: "apps", Name: "old-token"},
	}
	if got := held.Spec.Input.PreviousSecrets; !slices.Equal(got, want) {
		t.Errorf("the previous Secrets are %+v, want %+v", got, want)
	}
	w.approve("a", held)
	w.settle()
	w.wantApprovedBy(held.Name, "a")

	w.windsor.act = goodWindsor
	next := hand("v4", "four", "app-token")
	if got, want := next.Spec.Input.PreviousSecrets, want[:1]; !slices.Equal(got, want) {
		t.Errorf("the previous Secrets after the approved run are %+v, want %+v", got, want)
	}
}
