package stub

import (
	"encoding/json"
	"errors"
	"fmt"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"

	"github.com/windsorcli/controller/tests/e2e/internal/contract"
)

// The stub reads its script from this key of the ConfigMap that ScriptName
// names, in the namespace of Flux.
const scriptKey = "script.yaml"

// ScriptName is the name of the ConfigMap with the script for a context.
func ScriptName(context string) string { return "windsor-stub-" + context }

// Script tells the stub what it finds in the cluster and how each command
// ends. An empty script gives a good plan and a good apply with no changes.
type Script struct {
	Cluster Cluster  `json:"cluster,omitempty"`
	Plan    Behavior `json:"plan,omitempty"`
	Apply   Behavior `json:"apply,omitempty"`
}

// Cluster is what the stub finds in the cluster. The stub only reports the
// entries of Changes and Kustomizations. It reads and writes the real objects
// for Objects, Removed, and WriteSecrets.
type Cluster struct {
	// Changes are entries for the changes in the document. The stub adds
	// cascades and applied.
	Changes []Change `json:"changes,omitempty"`
	// MoreCreates adds this many creates with long names that do not
	// compress, for a document that is too large.
	MoreCreates int `json:"moreCreates,omitempty"`
	// Kustomizations describes Flux Kustomizations of the context. One that
	// the input does not have is deleted when prune is true, and is an orphan
	// when it is false. One that the input has and this list does not is good.
	Kustomizations []Kustomization `json:"kustomizations,omitempty"`
	// Objects are manifests. The plan compares each one with the cluster, and
	// the apply writes it.
	Objects []map[string]any `json:"objects,omitempty"`
	// Removed are objects that the apply deletes when they exist and prune is
	// true.
	Removed []ObjectRef `json:"removed,omitempty"`
	// WriteSecrets treats each Secret in secrets.json as one of Objects, and
	// each previous Secret that left the input as one of Removed.
	WriteSecrets bool `json:"writeSecrets,omitempty"`
}

// Change is a change that the document lists.
type Change struct {
	Action        string `json:"action"`
	By            string `json:"by"`
	Group         string `json:"group,omitempty"`
	Kind          string `json:"kind"`
	Namespace     string `json:"namespace,omitempty"`
	Name          string `json:"name"`
	Kustomization string `json:"kustomization,omitempty"`
	Recreate      bool   `json:"recreate,omitempty"`
}

// Kustomization is a Flux Kustomization of the context.
type Kustomization struct {
	Name      string `json:"name"`
	Namespace string `json:"namespace,omitempty"`
	// Deletes replaces the status that the stub derives.
	Deletes *contract.Deletes `json:"deletes,omitempty"`
	// Prune is spec.prune of the Kustomization. When it is false, Flux
	// deletes no object of the inventory.
	Prune *bool `json:"prune,omitempty"`
	// Inventory has the Flux identifiers of the objects, in the format
	// <namespace>_<name>_<group>_<kind>. Without it, Flux has recorded no
	// inventory.
	Inventory *[]string `json:"inventory,omitempty"`
	// InventoryDigest gives the digest of an inventory that the script does
	// not have.
	InventoryDigest string `json:"inventoryDigest,omitempty"`
	// Health is the health after the apply. The default is ready.
	Health *contract.Health `json:"health,omitempty"`
}

// ObjectRef names an object of any kind.
type ObjectRef struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Namespace  string `json:"namespace,omitempty"`
	Name       string `json:"name"`
}

// Behavior is how a command runs. The stub does the steps in the order of the
// fields.
type Behavior struct {
	// Log has lines for stdout.
	Log []string `json:"log,omitempty"`
	// Wait is the time that the command sleeps before it does anything.
	Wait metav1.Duration `json:"wait,omitempty"`
	// UseMemory takes memory until the kernel stops the process.
	UseMemory bool `json:"useMemory,omitempty"`
	// ExitWithoutDocument ends the command with no document.
	ExitWithoutDocument bool `json:"exitWithoutDocument,omitempty"`
	// Error ends the command with this failure.
	Error *Failure `json:"error,omitempty"`
	// SkipPull makes a plan accept the OCI sources without a pull.
	SkipPull bool `json:"skipPull,omitempty"`
	// Cluster replaces the cluster of the script for this command. An apply
	// that finds another cluster than the plan fails with PlanDiffers.
	Cluster *Cluster `json:"cluster,omitempty"`
	// WaitAfterWrite is the time that an apply sleeps after its first write.
	WaitAfterWrite metav1.Duration `json:"waitAfterWrite,omitempty"`
	// Patch is a JSON merge patch for the finished document. The stub does
	// not check the result.
	Patch map[string]any `json:"patch,omitempty"`
	// Raw replaces the contents of the finished document.
	Raw *string `json:"raw,omitempty"`
	// ExitCode replaces the exit code.
	ExitCode *int `json:"exitCode,omitempty"`
}

// Failure is an error that the script asks for.
type Failure struct {
	Class   string `json:"class"`
	Message string `json:"message,omitempty"`
	// Retryable has the value of the contract when the class is known.
	Retryable *bool            `json:"retryable,omitempty"`
	Object    *contract.Object `json:"object,omitempty"`
	// AfterWrites is the number of writes that an apply completes before the
	// failure. Without it, the apply fails before its checks, and its
	// document has no plan.
	AfterWrites *int `json:"afterWrites,omitempty"`
}

// ParseScript reads a script and refuses one that the stub cannot follow.
func ParseScript(data []byte) (Script, error) {
	var s Script
	if err := yaml.UnmarshalStrict(data, &s); err != nil {
		return Script{}, err
	}
	return s, errors.Join(
		s.Plan.check(contract.CommandPlan),
		s.Apply.check(contract.CommandApply),
		s.Cluster.check(),
	)
}

func (b Behavior) check(command string) error {
	var errs []error
	if command == contract.CommandPlan && b.WaitAfterWrite.Duration != 0 {
		errs = append(errs, errors.New("plan.waitAfterWrite: a plan has no writes"))
	}
	if command == contract.CommandApply && b.SkipPull {
		errs = append(errs, errors.New("apply.skipPull: an apply pulls nothing"))
	}
	if b.Cluster != nil {
		errs = append(errs, b.Cluster.check())
	}
	if b.Error != nil {
		errs = append(errs, b.Error.check(command))
	}
	return errors.Join(errs...)
}

func (f Failure) check(command string) error {
	class, known := contract.Classes[f.Class]
	switch {
	case f.Class == "":
		return fmt.Errorf("%s.error: class is empty", command)
	case !known && f.Retryable == nil:
		return fmt.Errorf("%s.error: the contract does not have the class %q. Correct it, or set retryable to use a new class", command, f.Class)
	case known && f.Retryable != nil && *f.Retryable != class.Retryable:
		return fmt.Errorf("%s.error: %s has retryable %t", command, f.Class, class.Retryable)
	case known && command == contract.CommandPlan && class.Commands[0] != contract.CommandPlan:
		return fmt.Errorf("plan.error: a plan does not have the class %s", f.Class)
	case known && command == contract.CommandApply && class.Commands[len(class.Commands)-1] != contract.CommandApply:
		return fmt.Errorf("apply.error: an apply does not have the class %s", f.Class)
	case f.AfterWrites != nil && command == contract.CommandPlan:
		return errors.New("plan.error.afterWrites: a plan has no writes")
	case f.AfterWrites != nil && *f.AfterWrites < 0:
		return errors.New("apply.error.afterWrites is negative")
	case f.Class == contract.NotReady:
		return errors.New("apply.error: set the health of a Kustomization to get NotReady")
	case f.Class == contract.WriteRefused && f.AfterWrites == nil:
		return errors.New("apply.error: WriteRefused needs afterWrites")
	case (f.Class == contract.PlanDiffers || f.Class == contract.InputInvalid) && f.AfterWrites != nil:
		return fmt.Errorf("apply.error: %s comes before the first write, so it has no afterWrites", f.Class)
	}
	return nil
}

func (c Cluster) check() error {
	var errs []error
	for _, k := range c.Kustomizations {
		if k.Name == "" {
			errs = append(errs, errors.New("cluster.kustomizations: a name is empty"))
		}
		if k.Inventory != nil && k.InventoryDigest != "" {
			errs = append(errs, fmt.Errorf("cluster.kustomizations: %s has both inventory and inventoryDigest", k.Name))
		}
	}
	for i, object := range c.Objects {
		u := unstructured.Unstructured{Object: object}
		if u.GetAPIVersion() == "" || u.GetKind() == "" || u.GetName() == "" {
			errs = append(errs, fmt.Errorf("cluster.objects: entry %d has no apiVersion, kind, or name", i))
		}
	}
	for i, ref := range c.Removed {
		if ref.APIVersion == "" || ref.Kind == "" || ref.Name == "" {
			errs = append(errs, fmt.Errorf("cluster.removed: entry %d has no apiVersion, kind, or name", i))
		}
	}
	return errors.Join(errs...)
}

// mergePatch applies a JSON merge patch (RFC 7396).
func mergePatch(target, patch map[string]any) map[string]any {
	if target == nil {
		target = map[string]any{}
	}
	for key, value := range patch {
		switch value := value.(type) {
		case nil:
			delete(target, key)
		case map[string]any:
			child, _ := target[key].(map[string]any)
			target[key] = mergePatch(child, value)
		default:
			target[key] = value
		}
	}
	return target
}

func patchDocument(doc []byte, patch map[string]any) ([]byte, error) {
	var target map[string]any
	if err := json.Unmarshal(doc, &target); err != nil {
		return nil, err
	}
	return json.MarshalIndent(mergePatch(target, patch), "", "  ")
}
