package kube

import (
	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/tools/events"

	"github.com/windsorcli/controller/api/v1alpha1"
	"github.com/windsorcli/controller/internal/engine"
)

// eventAction is what the controller does when it reports a phase.
const eventAction = "Run"

// RecordEvents makes the store record an event on a Run for each phase that it
// stores.
func (s *Store) RecordEvents(recorder events.EventRecorder) { s.events = recorder }

// announce records the phase of run when it differs from the one before. The
// reason of the event is the phase, and a phase that stops the run is a
// warning. The note has the reason of the run and never its message, because a
// message can have text of windsor in it.
func (s *Store) announce(before, run *v1alpha1.Run) {
	if s.events == nil || before.Status.Phase == run.Status.Phase {
		return
	}
	phase := engine.Phase(run.Status.Phase)
	kind := corev1.EventTypeNormal
	if phase == engine.PhaseHeld || phase == engine.PhaseFailed {
		kind = corev1.EventTypeWarning
	}
	reason := ""
	for _, c := range run.Status.Conditions {
		if c.Type == v1alpha1.ConditionReady {
			reason = c.Reason
		}
	}
	s.events.Eventf(run, nil, kind, string(phase), eventAction, "run %s of the context %s is %s, reason %s",
		run.Name, run.Spec.ContextRef.Name, phase, reason)
}
