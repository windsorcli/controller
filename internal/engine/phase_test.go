package engine

import (
	"reflect"
	"slices"
	"testing"
	"time"
)

var (
	allPhases = []Phase{
		PhaseNew, PhasePlanning, PhaseHeld, PhaseApplying,
		PhaseApplied, PhaseChecked, PhaseFailed, PhaseSuperseded,
	}
	allTriggers = []Trigger{TriggerHandoff, TriggerDriftCheck, TriggerRepair}
)

// permitted has every change of a phase that the design allows, for each
// trigger. It repeats the rules of the engine on purpose, so that a change of
// one of them fails this test.
var permitted = map[Trigger]map[Phase][]Phase{
	TriggerHandoff: {
		PhaseNew:      {PhasePlanning, PhaseFailed, PhaseSuperseded},
		PhasePlanning: {PhaseHeld, PhaseApplying, PhaseFailed, PhaseSuperseded},
		PhaseHeld:     {PhaseApplying, PhaseFailed, PhaseSuperseded},
		PhaseApplying: {PhaseApplied, PhaseFailed},
	},
	TriggerRepair: {
		PhaseNew:      {PhasePlanning, PhaseFailed, PhaseSuperseded},
		PhasePlanning: {PhaseHeld, PhaseApplying, PhaseFailed, PhaseSuperseded},
		PhaseHeld:     {PhaseApplying, PhaseFailed, PhaseSuperseded},
		PhaseApplying: {PhaseApplied, PhaseFailed},
	},
	TriggerDriftCheck: {
		PhaseNew:      {PhasePlanning, PhaseFailed, PhaseSuperseded},
		PhasePlanning: {PhaseChecked, PhaseFailed, PhaseSuperseded},
		// A drift check never gets to these two phases. A run in one of them can
		// still end.
		PhaseHeld:     {PhaseFailed, PhaseSuperseded},
		PhaseApplying: {PhaseApplied, PhaseFailed},
	},
}

func TestEachChangeOfPhase(t *testing.T) {
	now := time.Date(2027, 3, 2, 9, 14, 0, 0, time.UTC)
	for _, trigger := range allTriggers {
		for _, from := range allPhases {
			for _, to := range allPhases {
				t.Run(string(trigger)+" "+string(from)+" to "+string(to), func(t *testing.T) {
					r := Run{Name: "prod-1", Spec: RunSpec{Trigger: trigger}, Status: RunStatus{Phase: from}}
					before := r
					err := r.move(to, now, "Reason", "message")
					if !slices.Contains(permitted[trigger][from], to) {
						if err == nil {
							t.Error("the engine permits the change")
						}
						if !reflect.DeepEqual(r, before) {
							t.Errorf("the refused change left %+v", r)
						}
						return
					}
					if err != nil {
						t.Fatal(err)
					}
					if r.Status.Phase != to {
						t.Errorf("the run is in the phase %q", r.Status.Phase)
					}
					if started := !r.Status.StartedAt.IsZero(); started != (from == PhaseNew) {
						t.Errorf("StartedAt is %v", r.Status.StartedAt)
					}
					if finished := !r.Status.FinishedAt.IsZero(); finished != to.Finished() {
						t.Errorf("FinishedAt is %v", r.Status.FinishedAt)
					}
				})
			}
		}
	}
}

func TestFinished(t *testing.T) {
	finished := []Phase{PhaseApplied, PhaseChecked, PhaseFailed, PhaseSuperseded}
	for _, phase := range allPhases {
		if got, want := phase.Finished(), slices.Contains(finished, phase); got != want {
			t.Errorf("Finished of the phase %q is %t, want %t", phase, got, want)
		}
	}
	if Phase("Paused").Finished() {
		t.Error("an unknown phase is finished")
	}
}

func TestConditionTime(t *testing.T) {
	first := time.Date(2027, 3, 2, 9, 14, 0, 0, time.UTC)
	r := Run{Spec: RunSpec{Trigger: TriggerHandoff}}
	for i, step := range []struct {
		to     Phase
		status ConditionStatus
		since  int
	}{
		{PhasePlanning, StatusUnknown, 0},
		{PhaseApplying, StatusUnknown, 0},
		{PhaseApplied, StatusTrue, 2},
	} {
		if err := r.move(step.to, first.Add(time.Duration(i)*time.Minute), "Reason", "message"); err != nil {
			t.Fatal(err)
		}
		got := r.Status.Condition(ConditionReady)
		want := Condition{
			Type: ConditionReady, Status: step.status, Reason: "Reason", Message: "message",
			LastTransitionTime: first.Add(time.Duration(step.since) * time.Minute),
		}
		if len(r.Status.Conditions) != 1 || got != want {
			t.Errorf("in the phase %s the conditions are %+v, want %+v", step.to, r.Status.Conditions, want)
		}
	}
}
