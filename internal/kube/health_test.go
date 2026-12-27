package kube

import (
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/windsorcli/controller/api/v1alpha1"
)

func applied(status metav1.ConditionStatus, reason string, at metav1.Time) *v1alpha1.Context {
	return &v1alpha1.Context{
		ObjectMeta: metav1.ObjectMeta{Namespace: "flux", Name: "smoke"},
		Spec: v1alpha1.ContextSpec{Blueprint: v1alpha1.Blueprint{
			Sources:   []v1alpha1.Source{{Name: "core", URL: "oci://registry/blueprint:v1"}},
			Kustomize: []v1alpha1.Kustomization{{Name: "app", Source: "core"}},
		}},
		Status: v1alpha1.ContextStatus{
			LastApplied: &v1alpha1.LastApplied{Run: "smoke-1"},
			Conditions: []metav1.Condition{{
				Type: v1alpha1.ConditionReady, Status: status, Reason: reason, Message: "before", LastTransitionTime: at,
			}},
		},
	}
}

func fluxWith(name string, status metav1.ConditionStatus) *unstructured.Unstructured {
	kind := kustomizationKind
	if name == "core" {
		kind = ociRepositoryKind
	}
	u := &unstructured.Unstructured{Object: map[string]any{"status": map[string]any{"conditions": []any{
		map[string]any{"type": "Ready", "status": string(status), "reason": "Why", "message": "token-value"},
	}}}}
	u.SetGroupVersionKind(kind)
	u.SetNamespace("flux")
	u.SetName(name)
	return u
}

func waiting(name string) *unstructured.Unstructured {
	u := fluxWith(name, "False")
	conditions, _, _ := unstructured.NestedSlice(u.Object, "status", "conditions")
	conditions[0].(map[string]any)["reason"] = reasonDependencyNotReady
	u.Object["status"] = map[string]any{"conditions": conditions}
	return u
}

func TestHealth(t *testing.T) {
	then := metav1.NewTime(time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC))
	tests := []struct {
		name string
		// stored is the Ready condition of the context, and summarized is the one
		// that the run gives before health looks at it.
		stored, summarized string
		objects            []*unstructured.Unstructured
		status             metav1.ConditionStatus
		reason             string
		sameTime           bool
	}{
		{"all ready", "Applied", "Applied",
			[]*unstructured.Unstructured{fluxWith("core", "True"), fluxWith("app", "True")}, "True", "Applied", true},
		{"one fails", "Applied", "Applied",
			[]*unstructured.Unstructured{fluxWith("core", "True"), fluxWith("app", "False")}, "False", reasonUnhealthy, false},
		{"still failing", reasonUnhealthy, "Applied",
			[]*unstructured.Unstructured{fluxWith("app", "False")}, "False", reasonUnhealthy, true},
		{"recovers", reasonUnhealthy, "Applied",
			[]*unstructured.Unstructured{fluxWith("app", "True")}, "True", "Applied", false},
		{"recovers while a run plans", reasonUnhealthy, reasonUnhealthy,
			[]*unstructured.Unstructured{fluxWith("app", "True")}, "True", "Applied", false},
		{"reconciling keeps a failure", reasonUnhealthy, "Applied",
			[]*unstructured.Unstructured{fluxWith("app", "Unknown")}, "False", reasonUnhealthy, true},
		{"reconciling keeps a success", "Applied", "Applied",
			[]*unstructured.Unstructured{fluxWith("app", "Unknown")}, "True", "Applied", true},
		{"waiting for a dependency keeps a success", "Applied", "Applied",
			[]*unstructured.Unstructured{waiting("app")}, "True", "Applied", true},
		{"missing objects", "Applied", "Applied", nil, "True", "Applied", true},
		{"a failed run stays", "PlanFailed", "PlanFailed",
			[]*unstructured.Unstructured{fluxWith("app", "False")}, "False", "PlanFailed", false},
		{"a run in progress stays", "Planning", "Planning",
			[]*unstructured.Unstructured{fluxWith("app", "False")}, "Unknown", "Planning", false},
	}
	statusOf := map[string]metav1.ConditionStatus{
		"Applied": "True", reasonUnhealthy: "False", "PlanFailed": "False", "Planning": "Unknown",
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			scheme, err := NewScheme()
			if err != nil {
				t.Fatal(err)
			}
			builder := fake.NewClientBuilder().WithScheme(scheme)
			for _, o := range tt.objects {
				builder = builder.WithObjects(o)
			}
			c := applied(statusOf[tt.stored], tt.stored, then)
			status := *c.Status.DeepCopy()
			ready := meta.FindStatusCondition(status.Conditions, v1alpha1.ConditionReady)
			ready.Status, ready.Reason, ready.LastTransitionTime = statusOf[tt.summarized], tt.summarized, metav1.Now()

			r := &Reconciler{client: builder.Build(), namespace: "flux"}
			if err := r.health(t.Context(), c, &status); err != nil {
				t.Fatal(err)
			}

			got := meta.FindStatusCondition(status.Conditions, v1alpha1.ConditionReady)
			if got.Status != tt.status || got.Reason != tt.reason {
				t.Errorf("Ready = %s %s, want %s %s", got.Status, got.Reason, tt.status, tt.reason)
			}
			if same := got.LastTransitionTime.Equal(&then); tt.sameTime && !same {
				t.Errorf("the time of the last transition changed")
			}
			if strings.Contains(got.Message, "token-value") {
				t.Errorf("the message %q has the message of Flux", got.Message)
			}
			if got.Reason == reasonUnhealthy && got.Message != "before" && !strings.Contains(got.Message, "Kustomization flux/app (Why)") {
				t.Errorf("the message %q does not name the Kustomization", got.Message)
			}
		})
	}
}
