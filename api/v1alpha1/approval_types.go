package v1alpha1

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// ApprovalSpec releases one held Run. It cannot change, so that it stays the
// decision of the user who made it.
//
// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="an Approval cannot change; create another one"
type ApprovalSpec struct {
	// RunRef names the Run.
	// +required
	RunRef RunReference `json:"runRef"`

	// PlanDigest is the full digest of the plan that the user saw. The Run
	// continues only when its plan has the same digest.
	// +required
	PlanDigest Digest `json:"planDigest"`

	// ApprovedBy is the user who approves the plan.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=1024
	// +required
	ApprovedBy string `json:"approvedBy"`
}

// RunReference names a Run in the same namespace.
type RunReference struct {
	// Name of the Run.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +required
	Name string `json:"name"`
}

// Approval permits a held Run to continue with the plan that a user saw.
//
// +kubebuilder:object:root=true
// +kubebuilder:resource:path=approvals,scope=Namespaced
// +kubebuilder:printcolumn:name="Run",type=string,JSONPath=`.spec.runRef.name`
// +kubebuilder:printcolumn:name="Approved By",type=string,JSONPath=`.spec.approvedBy`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type Approval struct {
	metav1.TypeMeta `json:",inline"`

	// +optional
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// +required
	Spec ApprovalSpec `json:"spec"`
}

// ApprovalList is a list of Approvals.
//
// +kubebuilder:object:root=true
type ApprovalList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Approval `json:"items"`
}
