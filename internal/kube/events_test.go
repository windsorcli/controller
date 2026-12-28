package kube

import (
	"errors"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/windsorcli/controller/api/v1alpha1"
	"github.com/windsorcli/controller/internal/engine"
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

func TestRecordForced(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	run := &v1alpha1.Run{ObjectMeta: metav1.ObjectMeta{Namespace: "system-gitops", Name: "smoke-1"}}
	const text = "Warning Force run smoke-1 changes Kustomizations with force: true, " +
		"and Flux can delete and create their objects again: "
	for _, tt := range []struct {
		name  string
		names []string
		want  string
	}{
		{"no names", nil, ""},
		{"two names", []string{"dns", "ingress-nginx"}, text + "dns, ingress-nginx"},
		{"more names than an event can have", strings.Split("a b c d e f g h i j k l", " "), text + "a, b, c, d, e, f, g, h, i, j, and 2 more"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			recorder := record.NewFakeRecorder(1)
			s := NewStore(fake.NewClientBuilder().WithScheme(scheme).WithObjects(run).Build(), "system-gitops")
			s.RecordEvents(recorder)
			if err := s.RecordForced(t.Context(), "smoke-1", tt.names); err != nil {
				t.Fatal(err)
			}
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
	t.Run("a run that is gone", func(t *testing.T) {
		s := NewStore(fake.NewClientBuilder().WithScheme(scheme).Build(), "system-gitops")
		s.RecordEvents(record.NewFakeRecorder(1))
		if err := s.RecordForced(t.Context(), "smoke-1", []string{"dns"}); !errors.Is(err, engine.ErrNotFound) {
			t.Errorf("the error is %v, want ErrNotFound", err)
		}
	})
}
