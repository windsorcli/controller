package engine

import (
	"encoding/json"
	"time"
)

// Trigger is the reason why a run exists.
type Trigger string

const (
	// TriggerHandoff is a new input from windsor.
	TriggerHandoff Trigger = "Handoff"
	// TriggerDriftCheck is a plan of the last applied input, with no apply.
	TriggerDriftCheck Trigger = "DriftCheck"
	// TriggerRepair is a plan and an apply of the last applied input.
	TriggerRepair Trigger = "Repair"
)

// ConditionReady is the type of the condition that tells why a run is in its
// phase.
const ConditionReady = "Ready"

// ConditionStatus is the value of a condition.
type ConditionStatus string

const (
	// StatusTrue means that the condition holds.
	StatusTrue ConditionStatus = "True"
	// StatusFalse means that the condition does not hold.
	StatusFalse ConditionStatus = "False"
	// StatusUnknown means that nothing decided the condition yet.
	StatusUnknown ConditionStatus = "Unknown"
)

// Reasons of the condition Ready of a run.
const (
	ReasonPlanning   = "Planning"
	ReasonHeld       = "Held"
	ReasonApplying   = "Applying"
	ReasonApplied    = "Applied"
	ReasonChecked    = "Checked"
	ReasonSuperseded = "Superseded"
	// ReasonPlanFailed means that the plan command reported an error, sent no
	// outcome, or sent one that the engine cannot use.
	ReasonPlanFailed = "PlanFailed"
	// ReasonApplyFailed is ReasonPlanFailed for the apply command.
	ReasonApplyFailed = "ApplyFailed"
	// ReasonCommandLost means that a command disappeared with no outcome.
	ReasonCommandLost = "CommandLost"
	// ReasonSecretReplaced means that the handoff Secret of the run is gone, or
	// that another Secret has its name.
	ReasonSecretReplaced = "SecretReplaced"
	// ReasonPlanNotJudged means that no rule can tell yet if the plan is safe to
	// apply.
	ReasonPlanNotJudged = "PlanNotJudged"
)

// Condition is one observation about a context or a run.
type Condition struct {
	Type               string
	Status             ConditionStatus
	ObservedGeneration int64
	LastTransitionTime time.Time
	Reason             string
	Message            string
}

// ObjectName is the name of an object of a known kind.
type ObjectName struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
}

// ObjectReference names one object of any kind.
type ObjectReference struct {
	Group     string `json:"group"`
	Kind      string `json:"kind"`
	Namespace string `json:"namespace,omitempty"`
	Name      string `json:"name"`
}

// Origin tells which windsor and which commit composed an input.
type Origin struct {
	Windsor string
	Commit  string
}

// Context is the cluster layer of one Windsor context.
type Context struct {
	Name string
	// UID differs between two contexts that had the same name.
	UID string
	// Generation increases with each change of Spec.
	Generation int64
	// Version changes with each write. See [Store].
	Version string
	Spec    ContextSpec
	Status  ContextStatus
}

// ContextSpec is what windsor writes. The engine only reads it.
type ContextSpec struct {
	ID string
	// Blueprint is the composed blueprint as JSON.
	Blueprint json.RawMessage
	// Secret is the name of the handoff Secret, or empty when the input has no
	// secrets.
	Secret   string
	Prune    bool
	Removals []ObjectReference
	Origin   *Origin
	Suspend  bool
	Drift    Drift
}

// Drift tells how to check a context for drift. A zero field is not set.
type Drift struct {
	Action     string
	Interval   time.Duration
	MaxChanges int32
	MaxRepairs int32
}

// ContextStatus is what the engine knows about a context.
type ContextStatus struct {
	// ObservedGeneration is the newest generation that the engine acted on.
	ObservedGeneration int64
	Conditions         []Condition
	Blueprint          string
	// CurrentRun is the name of the only run that may start a command.
	CurrentRun        string
	LastApplied       *LastApplied
	Drift             *DriftStatus
	Orphans           []ObjectName
	DeletesNotChecked []string
}

// LastApplied is the last run that ended in the phase Applied.
type LastApplied struct {
	Run     string
	Time    time.Time
	Sources []AppliedSource
}

// AppliedSource is a source at the version that a run applied.
type AppliedSource struct {
	Name   string
	URL    string
	Digest string
	Ref    string
}

// DriftStatus is the result of the last drift check.
type DriftStatus struct {
	Count     int32
	Objects   []ObjectReference
	CheckedAt time.Time
}

// Run is one plan of an input and its apply.
type Run struct {
	Name string
	// Version changes with each write. See [Store].
	Version string
	Spec    RunSpec
	Status  RunStatus
}

// RunSpec is set when the run is created and never changes.
type RunSpec struct {
	Context ContextReference
	Trigger Trigger
	// RetryOf is the name of the run that this run plans again.
	RetryOf string
	Input   RunInput
}

// ContextReference names the context of a run, at the generation that the input
// came from.
type ContextReference struct {
	Name       string
	UID        string
	Generation int64
}

// RunInput is the copy of the input that the run plans and applies.
type RunInput struct {
	ID        string
	Blueprint json.RawMessage
	Secret    *SecretReference
	Prune     bool
	Removals  []ObjectReference
	// PreviousSecrets are the Secrets that windsor may delete.
	PreviousSecrets []ObjectName
	Origin          *Origin
}

// SecretReference names one handoff Secret. Another Secret with the same name
// has another UID.
type SecretReference struct {
	Name string
	UID  string
}

// RunStatus is how far a run is.
type RunStatus struct {
	Phase      Phase
	Conditions []Condition
	// Secrets are the names of the Secrets that windsor writes in this run.
	Secrets    []ObjectName
	PlanDigest string
	// PlanRef names the stored plan document. See [Store].
	PlanRef    string
	Changes    *ChangeCounts
	Holds      []Hold
	Approval   *ApprovalRecord
	Plan       *CommandStatus
	Apply      *CommandStatus
	StartedAt  time.Time
	FinishedAt time.Time
}

// ChangeCounts are the numbers of changes in a plan.
type ChangeCounts struct {
	Create  int32
	Change  int32
	Delete  int32
	Unknown int32
}

// HoldReason is the rule that holds a run.
type HoldReason string

const (
	// HoldDeleteNotShown is a delete that windsor did not show to a user.
	HoldDeleteNotShown HoldReason = "DeleteNotShown"
	// HoldPlanUnknown is a plan that does not know its deletes.
	HoldPlanUnknown HoldReason = "PlanUnknown"
	// HoldSourceChanged is a source with another digest for the same version.
	HoldSourceChanged HoldReason = "SourceChanged"
	// HoldEmptyInput is an input with no Kustomizations.
	HoldEmptyInput HoldReason = "EmptyInput"
	// HoldTooManyChanges is a repair above the limit of the context.
	HoldTooManyChanges HoldReason = "TooManyChanges"
)

// Hold is one reason why a run waits for an approval.
type Hold struct {
	Reason   HoldReason
	Message  string
	Object   *ObjectReference
	Cascades bool
	Recreate bool
}

// Approval is the decision of a user to release a held run.
type Approval struct {
	Name       string
	Run        string
	PlanDigest string
	ApprovedBy string
}

// ApprovalRecord is the copy of the approval that released a run.
type ApprovalRecord struct {
	Name       string
	ApprovedBy string
}

// CommandStatus is what the engine knows about one command of a run. It is
// stored before the command starts.
type CommandStatus struct {
	Name string
	// UID is empty until the engine knows which command the runner started.
	UID string
	// InputGivenAt is stored before the engine gives the input.
	InputGivenAt time.Time
	Outcome      *Outcome
}

// Outcome is the part of an outcome document that a run keeps.
type Outcome struct {
	// Digest of the bytes of the document.
	Digest         string
	Result         string
	WindsorVersion string
	ClusterChanged *bool
	StartedAt      time.Time
	FinishedAt     time.Time
	Error          *OutcomeError
}

// OutcomeError is an error that windsor reports, or that the engine found in
// the document.
type OutcomeError struct {
	Class     string
	Message   string
	Retryable bool
	Object    *ObjectReference
}

// Secret is a handoff Secret.
type Secret struct {
	Name string
	UID  string
	// Values are the bytes of its key secrets.json.
	Values Values
}
