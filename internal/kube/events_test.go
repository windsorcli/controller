package kube

import (
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"

	"github.com/windsorcli/controller/api/v1alpha1"
)

func TestAnnounce(t *testing.T) {
	run := func(phase, reason string) *v1alpha1.Run {
		r := &v1alpha1.Run{Spec: v1alpha1.RunSpec{ContextRef: v1alpha1.ContextReference{Name: "smoke"}}}
		r.Name, r.Status.Phase = "smoke-1", v1alpha1.RunPhase(phase)
		if reason != "" {
			r.Status.Conditions = append(r.Status.Conditions, metav1.Condition{Type: v1alpha1.ConditionReady, Reason: reason, Message: "token-value"})
		}
		return r
	}
	tests := []struct {
		name          string
		before, after *v1alpha1.Run
		want          string
	}{
		{"a new phase", run("", ""), run("Planning", "Planning"),
			"Normal Planning run smoke-1 of the context smoke is Planning, reason Planning"},
		{"a failure", run("Applying", "Applying"), run("Failed", "ApplyFailed"),
			"Warning Failed run smoke-1 of the context smoke is Failed, reason ApplyFailed"},
		{"the same phase", run("Planning", "Planning"), run("Planning", "Planning"), ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			recorder := record.NewFakeRecorder(1)
			s := &Store{}
			s.RecordEvents(recorder)

			s.announce(tt.before, tt.after)

			got := ""
			select {
			case got = <-recorder.Events:
			default:
			}
			if got != tt.want {
				t.Errorf("event = %q, want %q", got, tt.want)
			}
		})
	}
}
