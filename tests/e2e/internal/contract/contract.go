// Package contract has the files that windsor and the controller exchange: the
// input directory, and the outcome document that a plan or an apply writes.
package contract

import (
	"slices"
	"strings"

	"github.com/windsorcli/controller/api/v1alpha1"
)

// SchemaVersion is the version of the outcome document, input.json, and
// secrets.json.
const SchemaVersion = 1

// WindsorVersion is the version of windsor that the stub and the handoff
// command report.
const WindsorVersion = "v0.0.0-stub"

// DefaultNamespace is the namespace of Flux when input.json gives none.
const DefaultNamespace = "system-gitops"

// Values of Document.Command and Document.Result.
const (
	CommandPlan  = "plan"
	CommandApply = "apply"

	ResultSucceeded = "Succeeded"
	ResultFailed    = "Failed"
)

// Values of Change.Action and Change.By.
const (
	ActionCreate  = "create"
	ActionChange  = "change"
	ActionDelete  = "delete"
	ActionUnknown = "unknown"

	ByWindsor = "windsor"
	ByFlux    = "flux"
)

// Values of Deletes.Status and Deletes.Reason.
const (
	DeletesKnown      = "known"
	DeletesUnknown    = "unknown"
	DeletesNotChecked = "notChecked"

	ReasonBuildFailed      = "BuildFailed"
	ReasonInventoryMissing = "InventoryMissing"
	ReasonGitSource        = "GitSource"
)

// Values of Source.Type.
const (
	SourceOCI = "OCI"
	SourceGit = "Git"
)

// API groups of the Flux objects.
const (
	KustomizeGroup = "kustomize.toolkit.fluxcd.io"
	SourceGroup    = "source.toolkit.fluxcd.io"
	HelmGroup      = "helm.toolkit.fluxcd.io"
)

// Input is input.json.
type Input struct {
	SchemaVersion   int                `json:"schemaVersion"`
	Context         InputContext       `json:"context"`
	Prune           bool               `json:"prune"`
	Blueprint       v1alpha1.Blueprint `json:"blueprint"`
	PreviousSecrets []ObjectName       `json:"previousSecrets,omitempty"`
}

// InputContext identifies the context in input.json.
type InputContext struct {
	Name            string `json:"name"`
	ID              string `json:"id"`
	GitopsNamespace string `json:"gitopsNamespace,omitempty"`
}

// Namespace is the namespace of Flux.
func (c InputContext) Namespace() string {
	if c.GitopsNamespace == "" {
		return DefaultNamespace
	}
	return c.GitopsNamespace
}

// Secrets is secrets.json.
type Secrets struct {
	SchemaVersion int      `json:"schemaVersion"`
	Salt          []byte   `json:"salt"`
	Secrets       []Secret `json:"secrets"`
}

// Secret has the resolved values of one Secret of the blueprint.
type Secret struct {
	Name          string            `json:"name"`
	Kustomization string            `json:"kustomization"`
	Namespaces    []string          `json:"namespaces"`
	Data          map[string]string `json:"data"`
}

// ObjectName is the name of an object whose kind is known.
type ObjectName struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
}

// Document is the outcome document. A nil list is absent from the JSON, and an
// empty one is [].
type Document struct {
	SchemaVersion  int             `json:"schemaVersion"`
	Command        string          `json:"command"`
	WindsorVersion string          `json:"windsorVersion"`
	Context        *Context        `json:"context,omitempty"`
	StartedAt      string          `json:"startedAt"`
	FinishedAt     string          `json:"finishedAt"`
	Result         string          `json:"result"`
	Error          *Error          `json:"error,omitempty"`
	ClusterChanged *bool           `json:"clusterChanged,omitempty"`
	InputDigest    string          `json:"inputDigest,omitempty"`
	PlanDigest     string          `json:"planDigest,omitempty"`
	Sources        []Source        `json:"sources,omitzero"`
	Counts         *Counts         `json:"counts,omitempty"`
	Changes        []Change        `json:"changes,omitzero"`
	Kustomizations []Kustomization `json:"kustomizations,omitzero"`
	Orphans        []ObjectName    `json:"orphans,omitzero"`
}

// Context is the name and the ID that the document copies from the input.
type Context struct {
	Name string `json:"name"`
	ID   string `json:"id"`
}

// Error is the reason for a failed command.
type Error struct {
	Class     string  `json:"class"`
	Message   string  `json:"message"`
	Retryable bool    `json:"retryable"`
	Object    *Object `json:"object,omitempty"`
}

// Object identifies the object that caused a failure.
type Object struct {
	Group     string `json:"group"`
	Kind      string `json:"kind"`
	Namespace string `json:"namespace,omitempty"`
	Name      string `json:"name"`
}

// Source is a source of the blueprint, as windsor used it.
type Source struct {
	Name   string `json:"name"`
	Type   string `json:"type"`
	URL    string `json:"url"`
	Digest string `json:"digest,omitempty"`
	Ref    string `json:"ref,omitempty"`
}

// Counts is the number of changes with each action.
type Counts struct {
	Create  int `json:"create"`
	Change  int `json:"change"`
	Delete  int `json:"delete"`
	Unknown int `json:"unknown"`
}

// Change is one object that windsor writes or deletes, or that Flux deletes.
type Change struct {
	Action        string `json:"action"`
	By            string `json:"by"`
	Group         string `json:"group"`
	Kind          string `json:"kind"`
	Namespace     string `json:"namespace,omitempty"`
	Name          string `json:"name"`
	Kustomization string `json:"kustomization,omitempty"`
	Recreate      bool   `json:"recreate,omitempty"`
	Cascades      bool   `json:"cascades,omitempty"`
	Applied       *bool  `json:"applied,omitempty"`
}

// Kustomization is what the command knows about one Flux Kustomization.
type Kustomization struct {
	Name            string  `json:"name"`
	Namespace       string  `json:"namespace"`
	Deletes         Deletes `json:"deletes"`
	InventoryDigest string  `json:"inventoryDigest,omitempty"`
	Force           bool    `json:"force,omitempty"`
	Health          *Health `json:"health,omitempty"`
}

// Deletes says if the changes have every object that Flux deletes.
type Deletes struct {
	Status string `json:"status"`
	Reason string `json:"reason,omitempty"`
}

// Health is the Ready condition of a Kustomization at the end of an apply.
type Health struct {
	Ready   string `json:"ready"`
	Reason  string `json:"reason"`
	Message string `json:"message,omitempty"`
}

// Classes of Error.
const (
	InputInvalid        = "InputInvalid"
	ClusterUnavailable  = "ClusterUnavailable"
	ClusterForbidden    = "ClusterForbidden"
	RegistryUnavailable = "RegistryUnavailable"
	RegistryDenied      = "RegistryDenied"
	SourceNotFound      = "SourceNotFound"
	PlanDiffers         = "PlanDiffers"
	WriteRefused        = "WriteRefused"
	NotReady            = "NotReady"
	Stopped             = "Stopped"
	Internal            = "Internal"
)

// Class has the fixed properties of an error class.
type Class struct {
	Commands  []string
	Retryable bool
}

// Classes has each error class of the contract.
var Classes = map[string]Class{
	InputInvalid:        {[]string{CommandPlan, CommandApply}, false},
	ClusterUnavailable:  {[]string{CommandPlan, CommandApply}, true},
	ClusterForbidden:    {[]string{CommandPlan, CommandApply}, false},
	RegistryUnavailable: {[]string{CommandPlan}, true},
	RegistryDenied:      {[]string{CommandPlan}, false},
	SourceNotFound:      {[]string{CommandPlan}, false},
	PlanDiffers:         {[]string{CommandApply}, false},
	WriteRefused:        {[]string{CommandApply}, false},
	NotReady:            {[]string{CommandApply}, false},
	Stopped:             {[]string{CommandPlan, CommandApply}, true},
	Internal:            {[]string{CommandPlan, CommandApply}, false},
}

// Cascades reports if the delete of an object also removes objects that the
// plan does not list. A Kustomization does so when Flux deletes it, because
// then another Kustomization contains it.
func Cascades(c Change) bool {
	if c.Action != ActionDelete {
		return false
	}
	switch c.Kind {
	case "Namespace":
		return c.Group == ""
	case "CustomResourceDefinition":
		return c.Group == "apiextensions.k8s.io"
	case "HelmRelease":
		return c.Group == HelmGroup
	case "Kustomization":
		return c.Group == KustomizeGroup && c.By == ByFlux
	}
	return false
}

// CompareChanges is the order of the changes in a document.
func CompareChanges(a, b Change) int {
	key := func(c Change) []string {
		return []string{c.Kind, c.Group, c.Namespace, c.Name, c.Action, c.By, c.Kustomization}
	}
	return slices.CompareFunc(key(a), key(b), strings.Compare)
}

// Count counts the changes with each action.
func Count(changes []Change) Counts {
	var n Counts
	for _, c := range changes {
		switch c.Action {
		case ActionCreate:
			n.Create++
		case ActionChange:
			n.Change++
		case ActionDelete:
			n.Delete++
		case ActionUnknown:
			n.Unknown++
		}
	}
	return n
}
