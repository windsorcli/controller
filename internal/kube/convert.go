package kube

import (
	"bytes"
	"encoding/json"
	"fmt"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/windsorcli/controller/api/v1alpha1"
	"github.com/windsorcli/controller/internal/engine"
)

// contextToEngine returns the context as the engine sees it. The version is the
// resourceVersion of the object.
func contextToEngine(c *v1alpha1.Context) (engine.Context, error) {
	blueprint, err := json.Marshal(c.Spec.Blueprint)
	if err != nil {
		return engine.Context{}, fmt.Errorf("encode the blueprint of the context %s: %w", c.Name, err)
	}
	spec := engine.ContextSpec{
		ID:        c.Spec.ID,
		Blueprint: blueprint,
		Prune:     c.Spec.Prune,
		Removals:  convertAll(c.Spec.Removals, referenceToEngine),
		Origin:    convertPointer(c.Spec.Origin, originToEngine),
		Suspend:   c.Spec.Suspend,
		Drift: engine.Drift{
			Action:     string(c.Spec.Drift.Action),
			MaxChanges: c.Spec.Drift.MaxChanges,
			MaxRepairs: c.Spec.Drift.MaxRepairs,
		},
	}
	if c.Spec.SecretRef != nil {
		spec.Secret = c.Spec.SecretRef.Name
	}
	if c.Spec.Drift.Interval != nil {
		spec.Drift.Interval = c.Spec.Drift.Interval.Duration
	}
	return engine.Context{
		Name:       c.Name,
		UID:        string(c.UID),
		Generation: c.Generation,
		Version:    c.ResourceVersion,
		Spec:       spec,
		Status:     contextStatusToEngine(c.Status),
	}, nil
}

func contextStatusToEngine(s v1alpha1.ContextStatus) engine.ContextStatus {
	return engine.ContextStatus{
		ObservedGeneration: s.ObservedGeneration,
		Conditions:         convertAll(s.Conditions, conditionToEngine),
		Blueprint:          s.Blueprint,
		CurrentRun:         s.CurrentRun,
		LastApplied: convertPointer(s.LastApplied, func(a v1alpha1.LastApplied) engine.LastApplied {
			return engine.LastApplied{
				Run:  a.Run,
				Time: timeToEngine(a.Time),
				Sources: convertAll(a.Sources, func(s v1alpha1.AppliedSource) engine.AppliedSource {
					return engine.AppliedSource{Name: s.Name, URL: s.URL, Digest: string(s.Digest), Ref: s.Ref}
				}),
			}
		}),
		Drift: convertPointer(s.Drift, func(d v1alpha1.DriftStatus) engine.DriftStatus {
			return engine.DriftStatus{
				Count:     d.Count,
				Objects:   convertAll(d.Objects, referenceToEngine),
				CheckedAt: timeToEngine(d.CheckedAt),
			}
		}),
		Orphans:           convertAll(s.Orphans, nameToEngine),
		DeletesNotChecked: append([]string(nil), s.DeletesNotChecked...),
	}
}

func contextStatusFromEngine(s engine.ContextStatus) v1alpha1.ContextStatus {
	return v1alpha1.ContextStatus{
		ObservedGeneration: s.ObservedGeneration,
		Conditions:         convertAll(s.Conditions, conditionFromEngine),
		Blueprint:          s.Blueprint,
		CurrentRun:         s.CurrentRun,
		LastApplied: convertPointer(s.LastApplied, func(a engine.LastApplied) v1alpha1.LastApplied {
			return v1alpha1.LastApplied{
				Run:  a.Run,
				Time: timeFromEngine(a.Time),
				Sources: convertAll(a.Sources, func(s engine.AppliedSource) v1alpha1.AppliedSource {
					return v1alpha1.AppliedSource{Name: s.Name, URL: s.URL, Digest: v1alpha1.Digest(s.Digest), Ref: s.Ref}
				}),
			}
		}),
		Drift: convertPointer(s.Drift, func(d engine.DriftStatus) v1alpha1.DriftStatus {
			return v1alpha1.DriftStatus{
				Count:     d.Count,
				Objects:   convertAll(d.Objects, referenceFromEngine),
				CheckedAt: timeFromEngine(d.CheckedAt),
			}
		}),
		Orphans:           convertAll(s.Orphans, nameFromEngine),
		DeletesNotChecked: append([]string(nil), s.DeletesNotChecked...),
	}
}

// runToEngine returns the run as the engine sees it.
func runToEngine(r *v1alpha1.Run) (engine.Run, error) {
	blueprint, err := json.Marshal(r.Spec.Input.Blueprint)
	if err != nil {
		return engine.Run{}, fmt.Errorf("encode the blueprint of the run %s: %w", r.Name, err)
	}
	return engine.Run{
		Name:    r.Name,
		Version: r.ResourceVersion,
		Spec: engine.RunSpec{
			Context: engine.ContextReference{
				Name:       r.Spec.ContextRef.Name,
				UID:        string(r.Spec.ContextRef.UID),
				Generation: r.Spec.ContextRef.Generation,
			},
			Trigger: engine.Trigger(r.Spec.Trigger),
			RetryOf: r.Spec.RetryOf,
			Input: engine.RunInput{
				ID:        r.Spec.Input.ID,
				Blueprint: blueprint,
				Secret: convertPointer(r.Spec.Input.SecretRef, func(s v1alpha1.HandoffSecretReference) engine.SecretReference {
					return engine.SecretReference{Name: s.Name, UID: string(s.UID)}
				}),
				Prune:           r.Spec.Input.Prune,
				Removals:        convertAll(r.Spec.Input.Removals, referenceToEngine),
				PreviousSecrets: convertAll(r.Spec.Input.PreviousSecrets, nameToEngine),
				Origin:          convertPointer(r.Spec.Input.Origin, originToEngine),
			},
		},
		Status: runStatusToEngine(r.Status),
	}, nil
}

// runSpecFromEngine refuses a blueprint with a field that the API does not have,
// because the API server would drop it.
func runSpecFromEngine(s engine.RunSpec) (v1alpha1.RunSpec, error) {
	var blueprint v1alpha1.Blueprint
	decoder := json.NewDecoder(bytes.NewReader(s.Input.Blueprint))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&blueprint); err != nil {
		return v1alpha1.RunSpec{}, fmt.Errorf("decode the blueprint: %w", err)
	}
	return v1alpha1.RunSpec{
		ContextRef: v1alpha1.ContextReference{
			Name:       s.Context.Name,
			UID:        types.UID(s.Context.UID),
			Generation: s.Context.Generation,
		},
		Trigger: v1alpha1.RunTrigger(s.Trigger),
		RetryOf: s.RetryOf,
		Input: v1alpha1.RunInput{
			ID:        s.Input.ID,
			Blueprint: blueprint,
			SecretRef: convertPointer(s.Input.Secret, func(r engine.SecretReference) v1alpha1.HandoffSecretReference {
				return v1alpha1.HandoffSecretReference{
					SecretReference: v1alpha1.SecretReference{Name: r.Name},
					UID:             types.UID(r.UID),
				}
			}),
			Prune:           s.Input.Prune,
			Removals:        convertAll(s.Input.Removals, referenceFromEngine),
			PreviousSecrets: convertAll(s.Input.PreviousSecrets, nameFromEngine),
			Origin: convertPointer(s.Input.Origin, func(o engine.Origin) v1alpha1.Origin {
				return v1alpha1.Origin(o)
			}),
		},
	}, nil
}

func runStatusToEngine(s v1alpha1.RunStatus) engine.RunStatus {
	status := engine.RunStatus{
		Phase:      engine.Phase(s.Phase),
		Conditions: convertAll(s.Conditions, conditionToEngine),
		Secrets:    convertAll(s.Secrets, nameToEngine),
		PlanDigest: string(s.PlanDigest),
		Changes: convertPointer(s.Changes, func(c v1alpha1.ChangeCounts) engine.ChangeCounts {
			return engine.ChangeCounts(c)
		}),
		Holds: convertAll(s.Holds, func(h v1alpha1.Hold) engine.Hold {
			return engine.Hold{
				Reason:   engine.HoldReason(h.Reason),
				Message:  h.Message,
				Object:   convertPointer(h.Object, referenceToEngine),
				Cascades: h.Cascades,
				Recreate: h.Recreate,
			}
		}),
		Approval: convertPointer(s.Approval, func(a v1alpha1.ApprovalRecord) engine.ApprovalRecord {
			return engine.ApprovalRecord(a)
		}),
		Plan:       convertPointer(s.Plan, commandToEngine),
		Apply:      convertPointer(s.Apply, commandToEngine),
		StartedAt:  timeToEngine(s.StartedAt),
		FinishedAt: timeToEngine(s.FinishedAt),
	}
	if s.PlanRef != nil {
		status.PlanRef = s.PlanRef.Name
	}
	return status
}

func runStatusFromEngine(s engine.RunStatus) v1alpha1.RunStatus {
	status := v1alpha1.RunStatus{
		Phase:      v1alpha1.RunPhase(s.Phase),
		Conditions: convertAll(s.Conditions, conditionFromEngine),
		Secrets:    convertAll(s.Secrets, nameFromEngine),
		PlanDigest: v1alpha1.Digest(s.PlanDigest),
		Changes: convertPointer(s.Changes, func(c engine.ChangeCounts) v1alpha1.ChangeCounts {
			return v1alpha1.ChangeCounts(c)
		}),
		Holds: convertAll(s.Holds, func(h engine.Hold) v1alpha1.Hold {
			return v1alpha1.Hold{
				Reason:   v1alpha1.HoldReason(h.Reason),
				Message:  h.Message,
				Object:   convertPointer(h.Object, referenceFromEngine),
				Cascades: h.Cascades,
				Recreate: h.Recreate,
			}
		}),
		Approval: convertPointer(s.Approval, func(a engine.ApprovalRecord) v1alpha1.ApprovalRecord {
			return v1alpha1.ApprovalRecord(a)
		}),
		Plan:       convertPointer(s.Plan, commandFromEngine),
		Apply:      convertPointer(s.Apply, commandFromEngine),
		StartedAt:  timeFromEngine(s.StartedAt),
		FinishedAt: timeFromEngine(s.FinishedAt),
	}
	if s.PlanRef != "" {
		status.PlanRef = &v1alpha1.ConfigMapReference{Name: s.PlanRef}
	}
	return status
}

func commandToEngine(c v1alpha1.JobStatus) engine.CommandStatus {
	return engine.CommandStatus{
		Name:         c.Name,
		UID:          string(c.UID),
		InputGivenAt: timeToEngine(c.InputGivenAt),
		Outcome: convertPointer(c.Outcome, func(o v1alpha1.Outcome) engine.Outcome {
			return engine.Outcome{
				Digest:         string(o.Digest),
				Result:         o.Result,
				WindsorVersion: o.WindsorVersion,
				ClusterChanged: convertPointer(o.ClusterChanged, same),
				StartedAt:      timeToEngine(o.StartedAt),
				FinishedAt:     timeToEngine(o.FinishedAt),
				Error: convertPointer(o.Error, func(e v1alpha1.OutcomeError) engine.OutcomeError {
					return engine.OutcomeError{
						Class:     e.Class,
						Message:   e.Message,
						Retryable: e.Retryable,
						Object:    convertPointer(e.Object, referenceToEngine),
					}
				}),
			}
		}),
	}
}

func commandFromEngine(c engine.CommandStatus) v1alpha1.JobStatus {
	return v1alpha1.JobStatus{
		Name:         c.Name,
		UID:          types.UID(c.UID),
		InputGivenAt: timeFromEngine(c.InputGivenAt),
		Outcome: convertPointer(c.Outcome, func(o engine.Outcome) v1alpha1.Outcome {
			return v1alpha1.Outcome{
				Digest:         v1alpha1.Digest(o.Digest),
				Result:         o.Result,
				WindsorVersion: o.WindsorVersion,
				ClusterChanged: convertPointer(o.ClusterChanged, same),
				StartedAt:      timeFromEngine(o.StartedAt),
				FinishedAt:     timeFromEngine(o.FinishedAt),
				Error: convertPointer(o.Error, func(e engine.OutcomeError) v1alpha1.OutcomeError {
					return v1alpha1.OutcomeError{
						Class:     e.Class,
						Message:   e.Message,
						Retryable: e.Retryable,
						Object:    convertPointer(e.Object, referenceFromEngine),
					}
				}),
			}
		}),
	}
}

func approvalToEngine(a *v1alpha1.Approval) engine.Approval {
	return engine.Approval{
		Name:       a.Name,
		Run:        a.Spec.RunRef.Name,
		PlanDigest: string(a.Spec.PlanDigest),
		ApprovedBy: a.Spec.ApprovedBy,
	}
}

func conditionToEngine(c metav1.Condition) engine.Condition {
	return engine.Condition{
		Type:               c.Type,
		Status:             engine.ConditionStatus(c.Status),
		ObservedGeneration: c.ObservedGeneration,
		LastTransitionTime: c.LastTransitionTime.UTC(),
		Reason:             c.Reason,
		Message:            c.Message,
	}
}

func conditionFromEngine(c engine.Condition) metav1.Condition {
	return metav1.Condition{
		Type:               c.Type,
		Status:             metav1.ConditionStatus(c.Status),
		ObservedGeneration: c.ObservedGeneration,
		LastTransitionTime: metav1.NewTime(c.LastTransitionTime),
		Reason:             c.Reason,
		Message:            c.Message,
	}
}

func referenceToEngine(r v1alpha1.ObjectReference) engine.ObjectReference {
	return engine.ObjectReference(r)
}

func referenceFromEngine(r engine.ObjectReference) v1alpha1.ObjectReference {
	return v1alpha1.ObjectReference(r)
}

func nameToEngine(n v1alpha1.ObjectName) engine.ObjectName   { return engine.ObjectName(n) }
func nameFromEngine(n engine.ObjectName) v1alpha1.ObjectName { return v1alpha1.ObjectName(n) }
func originToEngine(o v1alpha1.Origin) engine.Origin         { return engine.Origin(o) }
func same(b bool) bool                                       { return b }

func timeToEngine(t *metav1.Time) time.Time {
	if t == nil {
		return time.Time{}
	}
	return t.UTC()
}

func timeFromEngine(t time.Time) *metav1.Time {
	if t.IsZero() {
		return nil
	}
	return &metav1.Time{Time: t}
}

func convertAll[From, To any](from []From, convert func(From) To) []To {
	if len(from) == 0 {
		return nil
	}
	to := make([]To, len(from))
	for i := range from {
		to[i] = convert(from[i])
	}
	return to
}

func convertPointer[From, To any](from *From, convert func(From) To) *To {
	if from == nil {
		return nil
	}
	to := convert(*from)
	return &to
}
