package v1alpha1

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// The condition types of a Context. Ready, Reconciling, and Stalled have the
// meaning that kstatus gives them.
const (
	ConditionReady       = "Ready"
	ConditionReconciling = "Reconciling"
	ConditionStalled     = "Stalled"
	// ConditionDrifted is True when the last check found an object that differs
	// from the last applied input.
	ConditionDrifted = "Drifted"
	// ConditionConflict is True on a Context that does not run, because the
	// cluster has an older one.
	ConditionConflict = "Conflict"
	// ConditionSuspended is True while spec.suspend is true, and False after that
	// until a new handoff applied. No drift check repairs a Context that has it.
	ConditionSuspended = "Suspended"
)

// The condition reasons that this API fixes.
const (
	ReasonHeld       = "Held"
	ReasonConflict   = "Conflict"
	ReasonPlanFailed = "PlanFailed"
	ReasonRepairLoop = "RepairLoop"
)

// DriftAction is what the controller does when it finds drift.
//
// +kubebuilder:validation:Enum=Report;Repair
type DriftAction string

const (
	// DriftReport sets the Drifted condition and sends an alert.
	DriftReport DriftAction = "Report"
	// DriftRepair also writes the objects again. It never deletes an object.
	DriftRepair DriftAction = "Repair"
)

// ContextSpec is the input that windsor hands over.
type ContextSpec struct {
	// ID of the Windsor context. It is the value of the label
	// windsorcli.dev/context-id. It starts with a lowercase letter and has
	// lowercase letters, digits, and single hyphens.
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z][a-z0-9]*(-[a-z0-9]+)*$`
	// +required
	ID string `json:"id"`

	// Blueprint is the composed cluster layer.
	// +required
	Blueprint Blueprint `json:"blueprint"`

	// SecretRef names the immutable Secret with the secret values of this
	// handoff. It is absent when the blueprint has no secrets.
	// +optional
	SecretRef *SecretReference `json:"secretRef,omitempty"`

	// Prune permits the delete of a Kustomization that is not in the blueprint.
	// When it is false, the Kustomization stays and the status lists it as an
	// orphan.
	// +kubebuilder:default=false
	// +optional
	Prune bool `json:"prune"`

	// Removals are the deletes that windsor showed. A run that deletes another
	// object is held.
	// +listType=atomic
	// +optional
	Removals []ObjectReference `json:"removals,omitempty"`

	// Origin tells where the handoff came from.
	// +optional
	Origin *Origin `json:"origin,omitempty"`

	// Suspend stops new runs, drift checks, and repair.
	// +kubebuilder:default=false
	// +optional
	Suspend bool `json:"suspend"`

	// Drift sets how the controller looks for drift and what it does about it.
	// +kubebuilder:default={}
	// +optional
	Drift DriftSpec `json:"drift,omitzero"`
}

// Origin tells where a handoff came from.
type Origin struct {
	// Windsor is the version of windsor that wrote the Context.
	// +kubebuilder:validation:MinLength=1
	// +required
	Windsor string `json:"windsor"`

	// Commit of the repository of the context. It is absent when the context
	// does not come from a repository.
	// +optional
	Commit string `json:"commit,omitempty"`
}

// DriftSpec sets how the controller looks for drift and what it does about it.
type DriftSpec struct {
	// Action is what the controller does when it finds drift.
	// +kubebuilder:default=Report
	// +optional
	Action DriftAction `json:"action,omitempty"`

	// Interval between two checks. The minimum is 10s.
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:MaxLength=32
	// +kubebuilder:validation:Pattern=`^([0-9]+(\.[0-9]+)?(ms|s|m|h))+$`
	// +kubebuilder:validation:XValidation:rule="duration(self) >= duration('10s')",message="must be a duration of at least 10s"
	// +kubebuilder:default="1h"
	// +optional
	Interval *metav1.Duration `json:"interval,omitempty"`

	// MaxChanges is the largest number of changes in a repair that runs. A
	// repair with more changes is held.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:default=10
	// +optional
	MaxChanges int32 `json:"maxChanges,omitempty"`

	// MaxRepairs is the number of repairs of the same difference. When the
	// difference returns after them, the controller stops the repair and
	// reports RepairLoop.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:default=3
	// +optional
	MaxRepairs int32 `json:"maxRepairs,omitempty"`
}

// ContextStatus is the state of a Context.
type ContextStatus struct {
	// ObservedGeneration is the generation of the spec that the controller read
	// last.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Conditions of the Context.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// Blueprint is a short name for the blueprint in the spec, such as
	// "core:v0.10.0".
	// +optional
	Blueprint string `json:"blueprint,omitempty"`

	// CurrentRun is the name of the newest Run.
	// +optional
	CurrentRun string `json:"currentRun,omitempty"`

	// LastApplied is the last Run that applied.
	// +optional
	LastApplied *LastApplied `json:"lastApplied,omitempty"`

	// Drift is the result of the last drift check that completed. A check that
	// fails does not change it.
	// +optional
	Drift *DriftStatus `json:"drift,omitempty"`

	// Orphans are the Kustomizations that are in the cluster and not in the
	// blueprint, and that stay because prune is false.
	// +listType=atomic
	// +optional
	Orphans []ObjectName `json:"orphans,omitempty"`

	// DeletesNotChecked names the Kustomizations in the newest plan whose
	// deletes the plan does not know, because their source is a Git repository.
	// They do not change the Ready condition.
	// +listType=atomic
	// +optional
	DeletesNotChecked []string `json:"deletesNotChecked,omitempty"`
}

// LastApplied is the last Run that applied.
type LastApplied struct {
	// Run is the name of the Run.
	// +required
	Run string `json:"run"`

	// Time when the Run finished.
	// +optional
	Time *metav1.Time `json:"time,omitempty"`

	// Sources that the Run applied.
	// +listType=map
	// +listMapKey=name
	// +optional
	Sources []AppliedSource `json:"sources,omitempty"`
}

// AppliedSource is a source that a Run applied.
type AppliedSource struct {
	// Name of the source.
	// +required
	Name string `json:"name"`

	// URL of the source.
	// +required
	URL string `json:"url"`

	// Digest of an OCI source.
	// +optional
	Digest Digest `json:"digest,omitempty"`

	// Ref is the branch, tag, version range, or commit of a Git source.
	// +optional
	Ref string `json:"ref,omitempty"`
}

// DriftStatus is the result of a drift check.
type DriftStatus struct {
	// Count is the number of objects that differ.
	// +required
	Count int32 `json:"count"`

	// Objects that differ. The controller can leave out names when there are
	// many, so the list can be shorter than count.
	// +listType=atomic
	// +optional
	Objects []ObjectReference `json:"objects,omitempty"`

	// CheckedAt is the time of the check.
	// +optional
	CheckedAt *metav1.Time `json:"checkedAt,omitempty"`
}

// Context is the cluster layer of one Windsor context. windsor writes the spec,
// and the controller applies it.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:path=contexts,scope=Namespaced
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Reason",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].reason`
// +kubebuilder:printcolumn:name="Blueprint",type=string,JSONPath=`.status.blueprint`
// +kubebuilder:printcolumn:name="Drift",type=integer,JSONPath=`.status.drift.count`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type Context struct {
	metav1.TypeMeta `json:",inline"`

	// +optional
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// +required
	Spec ContextSpec `json:"spec"`

	// +optional
	Status ContextStatus `json:"status,omitzero"`
}

// ContextList is a list of Contexts.
//
// +kubebuilder:object:root=true
type ContextList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Context `json:"items"`
}
