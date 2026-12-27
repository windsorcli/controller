package v1alpha1

// Digest is a full SHA-256 digest: "sha256:" and 64 lowercase hex characters.
//
// +kubebuilder:validation:MaxLength=71
// +kubebuilder:validation:Pattern=`^sha256:[0-9a-f]{64}$`
type Digest string

// ObjectName is the name of an object of a known kind.
type ObjectName struct {
	// Namespace of the object.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +required
	Namespace string `json:"namespace"`

	// Name of the object.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +required
	Name string `json:"name"`
}

// ObjectReference names one object of any kind. It has no API version, because
// the version does not change which object it names.
type ObjectReference struct {
	// Group is the API group of the object, without a version. When it is
	// absent or empty, the object is in the core API group.
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^([a-z0-9]([-a-z0-9.]*[a-z0-9])?)?$`
	// +optional
	Group string `json:"group,omitempty"`

	// Kind of the object.
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[A-Za-z][-A-Za-z0-9]*$`
	// +required
	Kind string `json:"kind"`

	// Namespace of the object. It is absent for a cluster-scoped object.
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^([a-z0-9]([-a-z0-9]*[a-z0-9])?)?$`
	// +optional
	Namespace string `json:"namespace,omitempty"`

	// Name of the object. It is the exact name, and a "*" is refused.
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[^*/%]+$`
	// +required
	Name string `json:"name"`
}
