package engine

import (
	"fmt"
	"slices"
	"time"
)

// Phase is the step that a run is in.
type Phase string

const (
	// PhaseNew is a run that no engine began. It is stored as an empty phase.
	PhaseNew Phase = ""
	// PhasePlanning is a run with a plan command.
	PhasePlanning Phase = "Planning"
	// PhaseHeld is a run that waits for an approval.
	PhaseHeld Phase = "Held"
	// PhaseApplying is a run with an apply command.
	PhaseApplying Phase = "Applying"
	// PhaseApplied is a run that applied its plan.
	PhaseApplied Phase = "Applied"
	// PhaseChecked is a drift check with a good plan.
	PhaseChecked Phase = "Checked"
	// PhaseFailed is a run that stopped because of an error.
	PhaseFailed Phase = "Failed"
	// PhaseSuperseded is a run that ended because of a newer one.
	PhaseSuperseded Phase = "Superseded"
)

// next has the phases that can follow each phase. A run in the phase Applying
// is not in the list for Superseded, because its command can have changed the
// cluster.
var next = map[Phase][]Phase{
	PhaseNew:        {PhasePlanning, PhaseFailed, PhaseSuperseded},
	PhasePlanning:   {PhaseHeld, PhaseApplying, PhaseChecked, PhaseFailed, PhaseSuperseded},
	PhaseHeld:       {PhaseApplying, PhaseFailed, PhaseSuperseded},
	PhaseApplying:   {PhaseApplied, PhaseFailed},
	PhaseApplied:    nil,
	PhaseChecked:    nil,
	PhaseFailed:     nil,
	PhaseSuperseded: nil,
}

// Finished is true when no phase can follow.
func (p Phase) Finished() bool {
	following, known := next[p]
	return known && len(following) == 0
}

// CanFollow is true when a run with the trigger may go from one phase to the
// other. A drift check ends in Checked and never applies, and no other run ends
// in Checked.
func CanFollow(trigger Trigger, from, to Phase) bool {
	if !slices.Contains(next[from], to) {
		return false
	}
	switch to {
	case PhaseHeld, PhaseApplying:
		return trigger == TriggerHandoff || trigger == TriggerRepair
	case PhaseChecked:
		return trigger == TriggerDriftCheck
	}
	return true
}

// move changes the phase of a run and its condition Ready. It returns an error,
// and leaves the run as it was, when [CanFollow] refuses the change.
func (r *Run) move(to Phase, now time.Time, reason, message string) error {
	from := r.Status.Phase
	if !CanFollow(r.Spec.Trigger, from, to) {
		return fmt.Errorf("run %s has the trigger %s and must not go from the phase %q to %q", r.Name, r.Spec.Trigger, from, to)
	}
	r.Status.Phase = to
	if from == PhaseNew {
		r.Status.StartedAt = now
	}
	ready := StatusUnknown
	switch to {
	case PhaseApplied, PhaseChecked:
		ready = StatusTrue
	case PhaseHeld, PhaseFailed, PhaseSuperseded:
		ready = StatusFalse
	}
	if to.Finished() {
		r.Status.FinishedAt = now
	}
	r.Status.Conditions = setCondition(r.Status.Conditions, Condition{
		Type:               ConditionReady,
		Status:             ready,
		LastTransitionTime: now,
		Reason:             reason,
		Message:            message,
	})
	return nil
}

// Condition returns the condition of the type, or a zero one.
func (s RunStatus) Condition(kind string) Condition {
	for _, c := range s.Conditions {
		if c.Type == kind {
			return c
		}
	}
	return Condition{}
}

// setCondition returns a copy of the list with the condition in it. The time of
// the last transition stays when the status does.
func setCondition(list []Condition, c Condition) []Condition {
	list = slices.Clone(list)
	i := slices.IndexFunc(list, func(old Condition) bool { return old.Type == c.Type })
	if i < 0 {
		return append(list, c)
	}
	if list[i].Status == c.Status {
		c.LastTransitionTime = list[i].LastTransitionTime
	}
	list[i] = c
	return list
}
