package kube

import (
	"errors"
	"fmt"

	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/windsorcli/controller/api/v1alpha1"
	"github.com/windsorcli/controller/internal/engine"
)

const reasonSecretNotFound = "SecretNotFound"

func equalStatus(a, b v1alpha1.ContextStatus) bool {
	return equality.Semantic.DeepEqual(a, b)
}

// conflict is the status of a context that does not run because another one has
// the cluster. It keeps what an earlier run of the context left.
func conflict(c *v1alpha1.Context, winner string) v1alpha1.ContextStatus {
	status := *c.Status.DeepCopy()
	status.Blueprint = blueprintName(c.Spec.Blueprint)
	if status.CurrentRun == "" {
		status.ObservedGeneration = c.Generation
	}
	message := fmt.Sprintf("the context %s is older and has this cluster, and a cluster runs one context", winner)
	set := setter(&status, c.Generation)
	set(v1alpha1.ConditionConflict, metav1.ConditionTrue, v1alpha1.ReasonConflict, message)
	set(v1alpha1.ConditionReady, metav1.ConditionFalse, v1alpha1.ReasonConflict, message)
	meta.RemoveStatusCondition(&status.Conditions, v1alpha1.ConditionReconciling)
	meta.RemoveStatusCondition(&status.Conditions, v1alpha1.ConditionStalled)
	return status
}

// summary is the status of the context that runs. run is its current run, or nil
// when there is none. The context stays as ready as it was while the controller
// plans the same input again and while it checks for drift. A drift check that
// ended with a result, and a repair that was stopped, give the condition Ready
// that the last applied run has, unless the repairs stopped in a loop.
func summary(c *v1alpha1.Context, run *v1alpha1.Run, result engine.Result, failure error) v1alpha1.ContextStatus {
	status := *c.Status.DeepCopy()
	status.Blueprint = blueprintName(c.Spec.Blueprint)
	set := setter(&status, c.Status.ObservedGeneration)
	remove := func(kind string) { meta.RemoveStatusCondition(&status.Conditions, kind) }

	remove(v1alpha1.ConditionConflict)
	if ready := meta.FindStatusCondition(status.Conditions, v1alpha1.ConditionReady); ready != nil && ready.Reason == v1alpha1.ReasonConflict {
		remove(v1alpha1.ConditionReady)
	}
	if errors.Is(failure, engine.ErrNotFound) && (c.Generation != c.Status.ObservedGeneration || c.Status.CurrentRun == "") {
		set(v1alpha1.ConditionReady, metav1.ConditionFalse, reasonSecretNotFound, failure.Error())
		set(v1alpha1.ConditionReconciling, metav1.ConditionTrue, reasonSecretNotFound, "the controller waits for the handoff Secret")
		remove(v1alpha1.ConditionStalled)
		return status
	}
	if run == nil {
		return status
	}

	reason, message := string(run.Status.Phase), ""
	if ready := meta.FindStatusCondition(run.Status.Conditions, v1alpha1.ConditionReady); ready != nil {
		reason, message = ready.Reason, ready.Message
	}
	message = fmt.Sprintf("run %s: %s", run.Name, message)
	phase, stalled := engine.Phase(run.Status.Phase), false
	trigger := engine.Trigger(run.Spec.Trigger)
	settle := func(name, message string) {
		if unapplied(c, run) {
			set(v1alpha1.ConditionReady, metav1.ConditionFalse, engine.ReasonSuspended,
				fmt.Sprintf("the input of this generation did not apply, and run %s applied an earlier one", name))
			return
		}
		set(v1alpha1.ConditionReady, metav1.ConditionTrue, engine.ReasonApplied, message)
	}
	switch phase {
	case engine.PhasePlanning, engine.PhaseApplying:
		if trigger == engine.TriggerDriftCheck {
			break
		}
		set(v1alpha1.ConditionReconciling, metav1.ConditionTrue, reason, message)
		if trigger == engine.TriggerHandoff && run.Spec.RetryOf == "" {
			set(v1alpha1.ConditionReady, metav1.ConditionUnknown, reason, message)
		}
	case engine.PhaseApplied:
		settle(run.Name, message)
	case engine.PhaseChecked, engine.PhaseSuperseded:
		ready := meta.FindStatusCondition(status.Conditions, v1alpha1.ConditionReady)
		looped := ready != nil && ready.Reason == engine.ReasonRepairLoop
		if trigger != engine.TriggerHandoff && c.Status.LastApplied != nil && failure == nil && !looped {
			name := c.Status.LastApplied.Run
			settle(name, fmt.Sprintf("run %s: windsor applied the plan", name))
		}
	case engine.PhaseHeld, engine.PhaseFailed:
		if phase == engine.PhaseFailed && trigger == engine.TriggerDriftCheck {
			reason = engine.ReasonPlanFailed
		}
		set(v1alpha1.ConditionReady, metav1.ConditionFalse, reason, message)
		stalled = phase == engine.PhaseFailed && result.After == 0 && failure == nil
	}
	if stalled {
		set(v1alpha1.ConditionStalled, metav1.ConditionTrue, reason, message)
	} else {
		remove(v1alpha1.ConditionStalled)
	}
	if phase.Finished() || phase == engine.PhaseHeld {
		remove(v1alpha1.ConditionReconciling)
	}
	return status
}

// unapplied is true when the engine acted on the present generation of the
// context and the run has another input. Only a suspension leaves a context in
// that state: without one, a new input has a run of its own.
func unapplied(c *v1alpha1.Context, run *v1alpha1.Run) bool {
	if c.Status.ObservedGeneration != c.Generation {
		return false
	}
	current, contextErr := contextToEngine(c)
	applied, runErr := runToEngine(run)
	return contextErr != nil || runErr != nil || !applied.Spec.Input.SameAs(current.Spec)
}

func setter(status *v1alpha1.ContextStatus, generation int64) func(kind string, value metav1.ConditionStatus, reason, message string) {
	return func(kind string, value metav1.ConditionStatus, reason, message string) {
		meta.SetStatusCondition(&status.Conditions, metav1.Condition{
			Type: kind, Status: value, Reason: reason, Message: message, ObservedGeneration: generation,
		})
	}
}

// blueprintName is the name and the tag of the first source.
func blueprintName(b v1alpha1.Blueprint) string {
	if len(b.Sources) == 0 {
		return ""
	}
	first := b.Sources[0]
	if first.Ref != nil && first.Ref.Tag != "" {
		return first.Name + ":" + first.Ref.Tag
	}
	return first.Name
}
