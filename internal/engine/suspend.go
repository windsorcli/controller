package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
)

// A context that was suspended keeps the condition Suspended until a new handoff
// applied. While it has the condition, no drift check MAY repair it.
//
// The reasons Suspended and AwaitingHandoff have the digest of the input in
// their message. The engine compares it with the spec, so that lifting suspend
// is not read as a new handoff, and neither is an input that arrived while the
// context was suspended.
const (
	// ConditionSuspended is the type of the condition. Its status is True while
	// spec.suspend is true.
	ConditionSuspended = "Suspended"
	// ReasonSuspended means that spec.suspend is true.
	ReasonSuspended = "Suspended"
	// ReasonAwaitingHandoff means that no run starts before a new handoff.
	ReasonAwaitingHandoff = "AwaitingHandoff"
	// ReasonAwaitingApply means that a new handoff has a run that did not apply
	// yet.
	ReasonAwaitingApply = "AwaitingApply"
)

// Condition returns the condition of the type, or a zero one.
func (s ContextStatus) Condition(kind string) Condition {
	for _, c := range s.Conditions {
		if c.Type == kind {
			return c
		}
	}
	return Condition{}
}

// waitsForHandoff is true when a suspension ended, or has not ended, and no run
// of a later handoff exists.
func waitsForHandoff(c Context) bool {
	reason := c.Status.Condition(ConditionSuspended).Reason
	return reason == ReasonSuspended || reason == ReasonAwaitingHandoff
}

// inputMessage names the input of the spec by a digest of the fields that
// [RunInput.SameAs] compares.
func inputMessage(s ContextSpec) (string, error) {
	data, err := json.Marshal([]any{s.ID, s.Blueprint, s.Secret, s.Prune, s.Removals, s.Origin})
	if err != nil {
		return "", fmt.Errorf("encode the input: %w", err)
	}
	return "no run starts before a new handoff replaces the input " + digestOf(data), nil
}

// setSuspended puts the condition Suspended of the present generation in the
// status of the context.
func (e *Engine) setSuspended(c *Context, status ConditionStatus, reason, message string) {
	c.Status.Conditions = setCondition(c.Status.Conditions, Condition{
		Type: ConditionSuspended, Status: status, ObservedGeneration: c.Generation,
		LastTransitionTime: seconds(e.now()), Reason: reason, Message: message,
	})
}

// recordSuspended stores that the context is suspended, with the generation and
// the input that the engine read. changed is false when the status has it
// already.
func (e *Engine) recordSuspended(ctx context.Context, c Context, runs []Run) (changed bool, err error) {
	message, err := inputMessage(c.Spec)
	if err != nil {
		return false, err
	}
	old := c.Status.Condition(ConditionSuspended)
	if old.Status == StatusTrue && old.Message == message && c.Status.ObservedGeneration == c.Generation {
		return false, nil
	}
	c.Status.ObservedGeneration = c.Generation
	e.setSuspended(&c, StatusTrue, ReasonSuspended, message)
	// The suspension ends this run, so its condition Ready would stay as it is.
	if slices.ContainsFunc(runs, func(r Run) bool {
		return r.Name == c.Status.CurrentRun && r.Spec.Trigger == TriggerHandoff && !r.Status.Phase.Finished() && r.Status.Phase != PhaseApplying
	}) {
		c.Status.Conditions = setCondition(c.Status.Conditions, Condition{
			Type: ConditionReady, Status: StatusFalse, ObservedGeneration: c.Generation,
			LastTransitionTime: seconds(e.now()), Reason: ReasonSuspended,
			Message: "the context is suspended before its input applied",
		})
	}
	return true, e.saveContext(ctx, c)
}

// endRuns supersedes the unfinished runs of a suspended context, one in each
// call. It leaves the current run when that is a drift check, which changes
// nothing. The caller follows a run that applies before it calls endRuns. ended
// is false when there is no run to end.
func (e *Engine) endRuns(ctx context.Context, c Context, runs []Run) (ended bool, err error) {
	for _, r := range runs {
		if r.Name == c.Status.CurrentRun && r.Spec.Trigger == TriggerDriftCheck {
			continue
		}
		if !r.Status.Phase.Finished() {
			return true, e.stop(ctx, r, "the context is suspended")
		}
	}
	return false, nil
}

// awaitHandoff looks for a new handoff after a suspension. isNew is false while
// the input is the one of the suspension. The context then gets the condition
// that says so, and saved is true when this call stored it.
func (e *Engine) awaitHandoff(ctx context.Context, c Context) (isNew, saved bool, err error) {
	old := c.Status.Condition(ConditionSuspended)
	message, err := inputMessage(c.Spec)
	if err != nil {
		return false, false, err
	}
	if message != old.Message {
		return true, false, nil
	}
	if old.Status == StatusFalse && c.Status.ObservedGeneration == c.Generation {
		return false, false, nil
	}
	c.Status.ObservedGeneration = c.Generation
	e.setSuspended(&c, StatusFalse, ReasonAwaitingHandoff, message)
	return false, true, e.saveContext(ctx, c)
}
