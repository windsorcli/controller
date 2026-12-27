package v1alpha1

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// Blueprint is the cluster layer that windsor composed, with every expression
// resolved. It MUST NOT hold a secret value.
//
// +kubebuilder:validation:XValidation:rule="!has(self.kustomize) || self.kustomize.all(k, has(self.sources) && self.sources.exists(s, s.name == k.source))",message="each kustomize entry must name a source in sources"
type Blueprint struct {
	// Sources are the artifacts and repositories that the Kustomizations use,
	// including the repository of the context itself.
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=100
	// +optional
	Sources []Source `json:"sources,omitempty"`

	// Kustomize lists the Kustomizations. It has the CRD layers and the
	// Kustomizations of each Flux system, which windsor compiles.
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=500
	// +optional
	Kustomize []Kustomization `json:"kustomize,omitempty"`

	// ConfigMaps maps the name of a ConfigMap in the namespace of Flux to its
	// contents. Each Kustomization reads its substitutions from them.
	// +optional
	ConfigMaps map[string]ConfigMap `json:"configMaps,omitempty"`
}

// Source is an OCI artifact or a Git repository. A URL that starts with
// "oci://" is an OCI artifact.
//
// An OCI source needs a digest, so that a tag that moves does not change a run.
// Flux follows a Git source, and its commit can change after the handoff.
//
// +kubebuilder:validation:XValidation:rule="!self.url.lowerAscii().startsWith('oci://') || has(self.digest)",message="an OCI source must have a digest"
// +kubebuilder:validation:XValidation:rule="!has(self.digest) || !self.url.contains('@sha256:') || self.url.endsWith('@' + self.digest)",message="the digest in url must be equal to digest"
// +kubebuilder:validation:XValidation:rule="!self.url.matches('(?i)^(https?|oci)://[^/]*@') && !self.url.matches('(?i)^([a-z][a-z0-9+.-]*://)?[^/@:]*:[^/@]*@')",message="url must not have credentials; name a Secret in secretName"
type Source struct {
	// Name of the source, which is also the name of its Flux object.
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$`
	// +required
	Name string `json:"name"`

	// URL of the source.
	// +kubebuilder:validation:MaxLength=2048
	// +kubebuilder:validation:Pattern=`^\S+$`
	// +required
	URL string `json:"url"`

	// Digest of the OCI artifact that windsor resolved for the tag in url.
	// +optional
	Digest Digest `json:"digest,omitempty"`

	// Ref is the version of the source, when url does not have it.
	// +optional
	Ref *SourceRef `json:"ref,omitempty"`

	// SecretName is the Secret that Flux uses to sign in to the source.
	// +kubebuilder:validation:MaxLength=253
	// +optional
	SecretName string `json:"secretName,omitempty"`

	// PathPrefix is a prefix for the paths in the source.
	// +optional
	PathPrefix string `json:"pathPrefix,omitempty"`
}

// SourceRef selects a version of a source.
type SourceRef struct {
	// Branch to follow.
	// +optional
	Branch string `json:"branch,omitempty"`

	// Tag to use.
	// +optional
	Tag string `json:"tag,omitempty"`

	// SemVer is a range of versions.
	// +optional
	SemVer string `json:"semver,omitempty"`

	// Name of the Git reference.
	// +optional
	Name string `json:"name,omitempty"`

	// Commit to use.
	// +optional
	Commit string `json:"commit,omitempty"`
}

// Kustomization is the input for one Flux Kustomization. windsor sets the
// default of each absent field when it applies the blueprint.
type Kustomization struct {
	// Name of the Kustomization.
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$`
	// +required
	Name string `json:"name"`

	// Source is the name of an entry in sources.
	// +kubebuilder:validation:MaxLength=63
	// +required
	Source string `json:"source"`

	// Path in the source. The default is the name of the Kustomization.
	// +optional
	Path string `json:"path,omitempty"`

	// Namespace of the Flux Kustomization. The default is the namespace of Flux.
	// +kubebuilder:validation:MaxLength=63
	// +optional
	Namespace string `json:"namespace,omitempty"`

	// TargetNamespace replaces the namespace of each object in the Kustomization.
	// +kubebuilder:validation:MaxLength=63
	// +optional
	TargetNamespace string `json:"targetNamespace,omitempty"`

	// DependsOn names the Kustomizations that must be ready first.
	// +listType=atomic
	// +optional
	DependsOn []string `json:"dependsOn,omitempty"`

	// Interval between two reconciliations.
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:MaxLength=32
	// +kubebuilder:validation:Pattern=`^([0-9]+(\.[0-9]+)?(ms|s|m|h))+$`
	// +kubebuilder:validation:XValidation:rule="duration(self) >= duration('0s')",message="must be a duration such as 10m"
	// +optional
	Interval *metav1.Duration `json:"interval,omitempty"`

	// RetryInterval is the time between a failure and the next attempt.
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:MaxLength=32
	// +kubebuilder:validation:Pattern=`^([0-9]+(\.[0-9]+)?(ms|s|m|h))+$`
	// +kubebuilder:validation:XValidation:rule="duration(self) >= duration('0s')",message="must be a duration such as 2m"
	// +optional
	RetryInterval *metav1.Duration `json:"retryInterval,omitempty"`

	// Timeout of one reconciliation.
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:MaxLength=32
	// +kubebuilder:validation:Pattern=`^([0-9]+(\.[0-9]+)?(ms|s|m|h))+$`
	// +kubebuilder:validation:XValidation:rule="duration(self) >= duration('0s')",message="must be a duration such as 5m"
	// +optional
	Timeout *metav1.Duration `json:"timeout,omitempty"`

	// DeleteTimeout is the time that windsor waits when it deletes the
	// Kustomization.
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:MaxLength=32
	// +kubebuilder:validation:Pattern=`^([0-9]+(\.[0-9]+)?(ms|s|m|h))+$`
	// +kubebuilder:validation:XValidation:rule="duration(self) >= duration('0s')",message="must be a duration such as 30m"
	// +optional
	DeleteTimeout *metav1.Duration `json:"deleteTimeout,omitempty"`

	// Patches that Flux applies to the objects.
	// +listType=atomic
	// +optional
	Patches []Patch `json:"patches,omitempty"`

	// Wait makes Flux wait until each object is ready.
	// +optional
	Wait *bool `json:"wait,omitempty"`

	// Force makes Flux delete and create an object when a change touches an
	// immutable field.
	// +optional
	Force *bool `json:"force,omitempty"`

	// Prune makes Flux delete an object that leaves the source.
	// +optional
	Prune *bool `json:"prune,omitempty"`

	// Destroy makes Flux wait for the deletes when the Kustomization is deleted.
	// When it is false, Flux deletes only if prune is true, and does not wait.
	// +optional
	Destroy *bool `json:"destroy,omitempty"`

	// HealthCheckExprs are health checks for custom resources.
	// +listType=atomic
	// +optional
	HealthCheckExprs []HealthCheckExpr `json:"healthCheckExprs,omitempty"`

	// HealthChecks are objects that must be ready before the Kustomization is.
	// +listType=atomic
	// +optional
	HealthChecks []HealthCheck `json:"healthChecks,omitempty"`

	// Components of the Kustomization.
	// +listType=atomic
	// +optional
	Components []string `json:"components,omitempty"`

	// Substitutions are the values that Flux puts into the objects.
	// +optional
	Substitutions map[string]string `json:"substitutions,omitempty"`

	// ConfigMaps maps the name of a ConfigMap to its contents and the
	// namespaces that get it.
	// +optional
	ConfigMaps map[string]NamespacedConfigMap `json:"configMaps,omitempty"`

	// Decryption tells Flux how to decrypt files in the source.
	// +optional
	Decryption *Decryption `json:"decryption,omitempty"`
}

// ConfigMap is the contents of a ConfigMap.
type ConfigMap struct {
	// Data of the ConfigMap.
	// +optional
	Data map[string]string `json:"data,omitempty"`
}

// NamespacedConfigMap is the contents of a ConfigMap and the namespaces that
// get it.
type NamespacedConfigMap struct {
	// Namespaces that get the ConfigMap. When there are none, it goes to the one
	// namespace that the Kustomization creates.
	// +listType=atomic
	// +optional
	Namespaces []string `json:"namespaces,omitempty"`

	// Data of the ConfigMap.
	// +optional
	Data map[string]string `json:"data,omitempty"`
}

// Patch changes objects of a Kustomization.
type Patch struct {
	// Patch is a strategic merge patch or a JSON patch, as YAML.
	// +kubebuilder:validation:MinLength=1
	// +required
	Patch string `json:"patch"`

	// Target selects the objects. When it is absent, the patch names its object.
	// +optional
	Target *PatchTarget `json:"target,omitempty"`
}

// PatchTarget selects objects for a patch.
type PatchTarget struct {
	// Kind of the objects.
	// +optional
	Kind string `json:"kind,omitempty"`

	// Name of the objects.
	// +optional
	Name string `json:"name,omitempty"`

	// Namespace of the objects.
	// +optional
	Namespace string `json:"namespace,omitempty"`
}

// HealthCheckExpr finds the health of a custom resource with CEL expressions.
type HealthCheckExpr struct {
	// APIVersion of the custom resource.
	// +kubebuilder:validation:MinLength=1
	// +required
	APIVersion string `json:"apiVersion"`

	// Kind of the custom resource.
	// +kubebuilder:validation:MinLength=1
	// +required
	Kind string `json:"kind"`

	// Current is true when the object is ready.
	// +kubebuilder:validation:MinLength=1
	// +required
	Current string `json:"current"`

	// InProgress is true while the object is not ready yet.
	// +optional
	InProgress string `json:"inProgress,omitempty"`

	// Failed is true when the object cannot become ready.
	// +optional
	Failed string `json:"failed,omitempty"`
}

// HealthCheck names an object that must be ready.
type HealthCheck struct {
	// APIVersion of the object.
	// +optional
	APIVersion string `json:"apiVersion,omitempty"`

	// Kind of the object.
	// +kubebuilder:validation:MinLength=1
	// +required
	Kind string `json:"kind"`

	// Name of the object.
	// +kubebuilder:validation:MinLength=1
	// +required
	Name string `json:"name"`

	// Namespace of the object. The default is the namespace of the Kustomization.
	// +optional
	Namespace string `json:"namespace,omitempty"`
}

// Decryption tells Flux how to decrypt files in a source.
type Decryption struct {
	// Provider of the decryption, such as "sops".
	// +kubebuilder:validation:MinLength=1
	// +required
	Provider string `json:"provider"`

	// SecretRef names the Secret with the key.
	// +optional
	SecretRef *SecretReference `json:"secretRef,omitempty"`
}

// SecretReference names a Secret in the namespace of the object that refers to it.
type SecretReference struct {
	// Name of the Secret.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +required
	Name string `json:"name"`
}
