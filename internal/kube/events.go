package kube

import (
	"context"
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/tools/record"

	"github.com/windsorcli/controller/api/v1alpha1"
	"github.com/windsorcli/controller/internal/engine"
)

// RecordEvents makes the store record an event on a Run for each phase that it
// stores.
func (s *Store) RecordEvents(recorder record.EventRecorder) { s.events = recorder }

// maxForcedNames is the largest number of names in one event. The message of an
// event can have 1024 characters, and a name 63.
const maxForcedNames = 10

// RecordForced records an event that names the Kustomizations in which Flux can
// delete and create objects again. It has the signature of Forced in
// [engine.Options].
func (s *Store) RecordForced(ctx context.Context, name string, kustomizations []string) error {
	if s.events == nil || len(kustomizations) == 0 {
		return nil
	}
	var run v1alpha1.Run
	if err := s.client.Get(ctx, s.key(name), &run); err != nil {
		return storeError(err, "read the run %s", name)
	}
	names := strings.Join(kustomizations[:min(len(kustomizations), maxForcedNames)], ", ")
	if more := len(kustomizations) - maxForcedNames; more > 0 {
		names = fmt.Sprintf("%s, and %d more", names, more)
	}
	s.events.Eventf(&run, corev1.EventTypeWarning, "Force",
		"run %s changes Kustomizations with force: true, and Flux can delete and create their objects again: %s", name, names)
	return nil
}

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
	s.events.Eventf(run, kind, string(phase), "run %s of the context %s is %s, reason %s",
		run.Name, run.Spec.ContextRef.Name, phase, reason)
}
