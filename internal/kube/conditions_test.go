package kube

import (
	"errors"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/windsorcli/controller/api/v1alpha1"
	"github.com/windsorcli/controller/internal/engine"
)

// TestSummaryOfDrift checks the conditions of a context that applied an input,
// while a drift check or a repair is its current run.
func TestSummaryOfDrift(t *testing.T) {
	const (
		yes = metav1.ConditionTrue
		no  = metav1.ConditionFalse
	)
	waits := engine.Result{After: time.Hour}
	for _, test := range []struct {
		name       string
		trigger    v1alpha1.RunTrigger
		phase      v1alpha1.RunPhase
		reason     string
		before     metav1.Condition
		result     engine.Result
		failure    error
		ready      metav1.ConditionStatus
		want       string
		reconciles bool
	}{
		{name: "a check that runs", trigger: v1alpha1.TriggerDriftCheck, phase: "Planning", reason: "Planning",
			before: metav1.Condition{Status: yes, Reason: engine.ReasonApplied}, ready: yes, want: engine.ReasonApplied},
		{name: "a check that runs after a failed one", trigger: v1alpha1.TriggerDriftCheck, phase: "Planning", reason: "Planning",
			before: metav1.Condition{Status: no, Reason: engine.ReasonPlanFailed}, ready: no, want: engine.ReasonPlanFailed},
		{name: "a good check", trigger: v1alpha1.TriggerDriftCheck, phase: "Checked", reason: engine.ReasonChecked,
			before: metav1.Condition{Status: yes, Reason: engine.ReasonApplied}, result: waits, ready: yes, want: engine.ReasonApplied},
		{name: "a good check after a failed one", trigger: v1alpha1.TriggerDriftCheck, phase: "Checked", reason: engine.ReasonChecked,
			before: metav1.Condition{Status: no, Reason: engine.ReasonPlanFailed}, result: waits, ready: yes, want: engine.ReasonApplied},
		{name: "a check of a repair loop", trigger: v1alpha1.TriggerDriftCheck, phase: "Checked", reason: engine.ReasonChecked,
			before: metav1.Condition{Status: no, Reason: engine.ReasonRepairLoop}, result: waits, ready: no, want: engine.ReasonRepairLoop},
		{name: "a good check when the pass failed", trigger: v1alpha1.TriggerDriftCheck, phase: "Checked", reason: engine.ReasonChecked,
			before: metav1.Condition{Status: no, Reason: engine.ReasonPlanFailed}, failure: errors.New("no answer"), ready: no, want: engine.ReasonPlanFailed},
		{name: "a failed check", trigger: v1alpha1.TriggerDriftCheck, phase: "Failed", reason: engine.ReasonPlanFailed,
			before: metav1.Condition{Status: yes, Reason: engine.ReasonApplied}, result: waits, ready: no, want: engine.ReasonPlanFailed},
		{name: "a check with a replaced Secret", trigger: v1alpha1.TriggerDriftCheck, phase: "Failed", reason: engine.ReasonSecretReplaced,
			before: metav1.Condition{Status: yes, Reason: engine.ReasonApplied}, result: waits, ready: no, want: engine.ReasonPlanFailed},
		{name: "a repair that applies", trigger: v1alpha1.TriggerRepair, phase: "Applying", reason: engine.ReasonApplying,
			before: metav1.Condition{Status: yes, Reason: engine.ReasonApplied}, ready: yes, want: engine.ReasonApplied, reconciles: true},
		{name: "a held repair", trigger: v1alpha1.TriggerRepair, phase: "Held", reason: engine.ReasonHeld,
			before: metav1.Condition{Status: yes, Reason: engine.ReasonApplied}, ready: no, want: engine.ReasonHeld},
		{name: "a repair that stops at the loop limit", trigger: v1alpha1.TriggerRepair, phase: "Failed", reason: engine.ReasonRepairLoop,
			before: metav1.Condition{Status: yes, Reason: engine.ReasonApplied}, result: waits, ready: no, want: engine.ReasonRepairLoop},
		{name: "a repair that would delete", trigger: v1alpha1.TriggerRepair, phase: "Superseded", reason: engine.ReasonSuperseded,
			before: metav1.Condition{Status: yes, Reason: engine.ReasonApplied}, result: waits, ready: yes, want: engine.ReasonApplied},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := &v1alpha1.Context{ObjectMeta: metav1.ObjectMeta{Name: "prod", Generation: 1}}
			c.Status.ObservedGeneration, c.Status.CurrentRun = 1, "prod-2"
			c.Status.LastApplied = &v1alpha1.LastApplied{Run: "prod-1"}
			test.before.Type = v1alpha1.ConditionReady
			c.Status.Conditions = []metav1.Condition{test.before}
			run := &v1alpha1.Run{ObjectMeta: metav1.ObjectMeta{Name: "prod-2"}, Spec: v1alpha1.RunSpec{Trigger: test.trigger}}
			run.Status.Phase = test.phase
			run.Status.Conditions = []metav1.Condition{{Type: v1alpha1.ConditionReady, Reason: test.reason, Message: "the message"}}

			got := summary(c, run, test.result, test.failure)

			ready := meta.FindStatusCondition(got.Conditions, v1alpha1.ConditionReady)
			if ready.Status != test.ready || ready.Reason != test.want {
				t.Errorf("the condition Ready is %+v, want %s and %s", ready, test.ready, test.want)
			}
			if reconciles := meta.IsStatusConditionTrue(got.Conditions, v1alpha1.ConditionReconciling); reconciles != test.reconciles {
				t.Errorf("Reconciling is %t, want %t", reconciles, test.reconciles)
			}
			if meta.IsStatusConditionTrue(got.Conditions, v1alpha1.ConditionStalled) {
				t.Error("the context is Stalled, and the next check can change its state")
			}
		})
	}
}
