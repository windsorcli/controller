package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// RunTrigger is the event that made a Run.
//
// +kubebuilder:validation:Enum=Handoff;DriftCheck;Repair
type RunTrigger string

const (
	// TriggerHandoff is a change to the spec of the Context.
	TriggerHandoff RunTrigger = "Handoff"
	// TriggerDriftCheck compares the cluster with the last applied input. The
	// Run has a plan Job and no apply Job.
	TriggerDriftCheck RunTrigger = "DriftCheck"
	// TriggerRepair writes the last applied input again.
	TriggerRepair RunTrigger = "Repair"
)

// RunPhase is the step that a Run is at.
type RunPhase string

const (
	// RunPlanning is a Run that waits for its plan Job.
	RunPlanning RunPhase = "Planning"
	// RunHeld is a Run that waits for an Approval or a new input.
	RunHeld RunPhase = "Held"
	// RunApplying is a Run that waits for its apply Job.
	RunApplying RunPhase = "Applying"
	// RunApplied is a Run whose apply Job succeeded.
	RunApplied RunPhase = "Applied"
	// RunChecked is a drift check that completed.
	RunChecked RunPhase = "Checked"
	// RunFailed is a Run that stopped with an error.
	RunFailed RunPhase = "Failed"
	// RunSuperseded is a Run that a newer Run replaced before it applied.
	RunSuperseded RunPhase = "Superseded"
)

// HoldReason is the rule that holds a Run.
type HoldReason string

const (
	// HoldDeleteNotShown is a delete that is not in the removals.
	HoldDeleteNotShown HoldReason = "DeleteNotShown"
	// HoldPlanUnknown is a Kustomization whose deletes the plan cannot find.
	HoldPlanUnknown HoldReason = "PlanUnknown"
	// HoldSourceChanged is an OCI source with a new digest for the same version.
	HoldSourceChanged HoldReason = "SourceChanged"
	// HoldEmptyInput is an input with no Kustomizations after a Run that had some.
	HoldEmptyInput HoldReason = "EmptyInput"
	// HoldTooManyChanges is a repair with more changes than the Context permits.
	HoldTooManyChanges HoldReason = "TooManyChanges"
)

// RunSpec is the input of a Run. It cannot change, so that a plan, its
// approval, and the apply have the same input.
//
// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="the spec of a Run cannot change"
type RunSpec struct {
	// ContextRef is the Context that the input came from.
	// +required
	ContextRef ContextReference `json:"contextRef"`

	// Trigger is the event that made the Run.
	// +required
	Trigger RunTrigger `json:"trigger"`

	// RetryOf names the Run that this one plans again, because its apply Job
	// disappeared or found another plan.
	// +kubebuilder:validation:MaxLength=253
	// +optional
	RetryOf string `json:"retryOf,omitempty"`

	// Input is a copy of the input in the Context.
	// +required
	Input RunInput `json:"input"`
}

// ContextReference names a Context and the generation of its spec.
type ContextReference struct {
	// Name of the Context.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +required
	Name string `json:"name"`

	// UID of the Context.
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +required
	UID types.UID `json:"uid"`

	// Generation of the Context that has the input.
	// +kubebuilder:validation:Minimum=1
	// +required
	Generation int64 `json:"generation"`
}

// RunInput is the input of a Run. It has the names of Secrets and no secret
// value.
type RunInput struct {
	// ID of the Windsor context.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +required
	ID string `json:"id"`

	// Blueprint is the composed cluster layer.
	// +required
	Blueprint Blueprint `json:"blueprint"`

	// SecretRef names the handoff Secret and its UID.
	// +optional
	SecretRef *HandoffSecretReference `json:"secretRef,omitempty"`

	// Prune permits the delete of a Kustomization that is not in the blueprint.
	// +required
	Prune bool `json:"prune"`

	// Removals are the deletes that windsor showed.
	// +listType=atomic
	// +optional
	Removals []ObjectReference `json:"removals,omitempty"`

	// PreviousSecrets are the Secrets of the last applied Run and of each later
	// Run that started an apply Job. windsor deletes only Secrets in this list.
	// +listType=atomic
	// +optional
	PreviousSecrets []ObjectName `json:"previousSecrets,omitempty"`

	// Origin tells where the handoff came from.
	// +optional
	Origin *Origin `json:"origin,omitempty"`
}

// HandoffSecretReference names a handoff Secret and its UID.
type HandoffSecretReference struct {
	SecretReference `json:",inline"`

	// UID of the Secret. A Secret that was deleted and created again under the
	// same name has another UID, and the Run fails.
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +required
	UID types.UID `json:"uid"`
}

// RunStatus is the state of a Run.
type RunStatus struct {
	// Phase is the step that the Run is at.
	// +optional
	Phase RunPhase `json:"phase,omitempty"`

	// Conditions of the Run.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// Secrets are the names of the Secrets that windsor writes in this Run. The
	// controller fills previousSecrets of later Runs from them.
	// +listType=atomic
	// +optional
	Secrets []ObjectName `json:"secrets,omitempty"`

	// PlanDigest covers the input and the list of changes. An Approval names it.
	// +optional
	PlanDigest Digest `json:"planDigest,omitempty"`

	// PlanRef names the immutable ConfigMap with the plan document.
	// +optional
	PlanRef *ConfigMapReference `json:"planRef,omitempty"`

	// Changes are the numbers of changes in the plan.
	// +optional
	Changes *ChangeCounts `json:"changes,omitempty"`

	// Holds are the reasons why the Run is held.
	// +listType=atomic
	// +optional
	Holds []Hold `json:"holds,omitempty"`

	// Approval is the Approval that released the Run.
	// +optional
	Approval *ApprovalRecord `json:"approval,omitempty"`

	// Plan is the plan Job and its outcome.
	// +optional
	Plan *JobStatus `json:"plan,omitempty"`

	// Apply is the apply Job and its outcome. It is present as soon as the
	// controller starts the Job.
	// +optional
	Apply *JobStatus `json:"apply,omitempty"`

	// StartedAt is the time when the Run started.
	// +optional
	StartedAt *metav1.Time `json:"startedAt,omitempty"`

	// FinishedAt is the time when the Run reached its last phase.
	// +optional
	FinishedAt *metav1.Time `json:"finishedAt,omitempty"`
}

// ConfigMapReference names a ConfigMap in the namespace of the Run.
type ConfigMapReference struct {
	// Name of the ConfigMap.
	// +required
	Name string `json:"name"`
}

// ChangeCounts are the numbers of changes in a plan.
type ChangeCounts struct {
	// Create is the number of objects that windsor creates.
	// +required
	Create int32 `json:"create"`

	// Change is the number of objects that windsor changes.
	// +required
	Change int32 `json:"change"`

	// Delete is the number of objects that windsor or Flux deletes.
	// +required
	Delete int32 `json:"delete"`

	// Unknown is the number of objects that the plan Job cannot read. They are
	// not a change and not drift.
	// +required
	Unknown int32 `json:"unknown"`
}

// Hold is one reason why a Run is held.
type Hold struct {
	// Reason is the rule that holds the Run.
	// +required
	Reason HoldReason `json:"reason"`

	// Message describes the hold.
	// +optional
	Message string `json:"message,omitempty"`

	// Object is the object that the hold is about.
	// +optional
	Object *ObjectReference `json:"object,omitempty"`

	// Cascades is true when the delete of the object also deletes the objects in
	// it.
	// +optional
	Cascades bool `json:"cascades,omitempty"`

	// Recreate is true when windsor deletes the object to create it again.
	// +optional
	Recreate bool `json:"recreate,omitempty"`
}

// ApprovalRecord is a copy of the Approval that released a Run.
type ApprovalRecord struct {
	// Name of the Approval.
	// +required
	Name string `json:"name"`

	// ApprovedBy is the user who approved the Run.
	// +required
	ApprovedBy string `json:"approvedBy"`
}

// JobStatus is a Job of a Run and its outcome.
type JobStatus struct {
	// Name of the Job.
	// +required
	Name string `json:"name"`

	// UID of the Job. The controller gives the input only to a pod of this Job.
	// +optional
	UID types.UID `json:"uid,omitempty"`

	// InputGivenAt is the time when the controller gave the input to the Job. The
	// controller records it before it sends the input, and refuses a second
	// request.
	// +optional
	InputGivenAt *metav1.Time `json:"inputGivenAt,omitempty"`

	// Outcome that the Job sent. It is absent when the Job stopped without one.
	// +optional
	Outcome *Outcome `json:"outcome,omitempty"`
}

// Outcome is the part of an outcome document that the Run keeps.
type Outcome struct {
	// Digest of the bytes of the document. The controller accepts the same bytes
	// again and refuses others.
	// +required
	Digest Digest `json:"digest"`

	// Result that windsor reports.
	// +required
	Result string `json:"result"`

	// WindsorVersion is the version of windsor in the Job.
	// +optional
	WindsorVersion string `json:"windsorVersion,omitempty"`

	// ClusterChanged is false when windsor changed nothing in the cluster.
	// +optional
	ClusterChanged *bool `json:"clusterChanged,omitempty"`

	// StartedAt is the time when windsor started.
	// +optional
	StartedAt *metav1.Time `json:"startedAt,omitempty"`

	// FinishedAt is the time when windsor finished.
	// +optional
	FinishedAt *metav1.Time `json:"finishedAt,omitempty"`

	// Error that stopped windsor.
	// +optional
	Error *OutcomeError `json:"error,omitempty"`
}

// OutcomeError is an error that windsor reports.
type OutcomeError struct {
	// Class of the error, such as "ClusterUnavailable". A later windsor can add
	// a class.
	// +required
	Class string `json:"class"`

	// Message describes the error.
	// +optional
	Message string `json:"message,omitempty"`

	// Retryable is true when the same input can succeed later.
	// +optional
	Retryable bool `json:"retryable,omitempty"`

	// Object that the error is about.
	// +optional
	Object *ObjectReference `json:"object,omitempty"`
}

// Run is one plan of an input and its apply. Only the controller writes a Run.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:path=runs,scope=Namespaced
// +kubebuilder:printcolumn:name="Trigger",type=string,JSONPath=`.spec.trigger`
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Create",type=integer,JSONPath=`.status.changes.create`
// +kubebuilder:printcolumn:name="Change",type=integer,JSONPath=`.status.changes.change`
// +kubebuilder:printcolumn:name="Delete",type=integer,JSONPath=`.status.changes.delete`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type Run struct {
	metav1.TypeMeta `json:",inline"`

	// +optional
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// +required
	Spec RunSpec `json:"spec"`

	// +optional
	Status RunStatus `json:"status,omitzero"`
}

// RunList is a list of Runs.
//
// +kubebuilder:object:root=true
type RunList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Run `json:"items"`
}
