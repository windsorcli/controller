package kube

import (
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/windsorcli/controller/api/v1alpha1"
)

func TestGauges(t *testing.T) {
	at := metav1.NewTime(time.Unix(1800000000, 0))
	contexts := []v1alpha1.Context{{
		ObjectMeta: metav1.ObjectMeta{Name: "smoke"},
		Status: v1alpha1.ContextStatus{CurrentRun: "smoke-2", LastApplied: &v1alpha1.LastApplied{Run: "smoke-1", Time: &at},
			Drift:      &v1alpha1.DriftStatus{Count: 2},
			Conditions: []metav1.Condition{{Type: v1alpha1.ConditionReady, Status: metav1.ConditionFalse, Reason: reasonUnhealthy}}},
	}}
	held := v1alpha1.Run{Spec: v1alpha1.RunSpec{ContextRef: v1alpha1.ContextReference{Name: "smoke"}}}
	held.Name, held.Status.Phase = "smoke-2", "Held"
	g := &gauges{}

	g.set(contexts, []v1alpha1.Run{held})

	want := `
# HELP windsor_context_held_runs The runs of a context that wait for an approval.
# TYPE windsor_context_held_runs gauge
windsor_context_held_runs{context="smoke"} 1
# HELP windsor_context_last_applied_timestamp_seconds When the last applied run of a context finished.
# TYPE windsor_context_last_applied_timestamp_seconds gauge
windsor_context_last_applied_timestamp_seconds{context="smoke"} 1.8e+09
# HELP windsor_context_drift_objects The objects of a context that differ from the applied input.
# TYPE windsor_context_drift_objects gauge
windsor_context_drift_objects{context="smoke"} 2
# HELP windsor_context_unhealthy 1 when an object of the last applied run of a context is not ready.
# TYPE windsor_context_unhealthy gauge
windsor_context_unhealthy{context="smoke"} 1
`
	if err := testutil.CollectAndCompare(g, strings.NewReader(want), "windsor_context_held_runs",
		"windsor_context_last_applied_timestamp_seconds", "windsor_context_drift_objects", "windsor_context_unhealthy"); err != nil {
		t.Error(err)
	}
	if got := testutil.CollectAndCount(g, "windsor_context_phase"); got != len(phases) {
		t.Errorf("windsor_context_phase has %d series, want %d", got, len(phases))
	}

	g.set(nil, nil)

	if got := testutil.CollectAndCount(g); got != 0 {
		t.Errorf("%d series of a deleted context stay", got)
	}
}
