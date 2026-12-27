package stub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/windsorcli/controller/tests/e2e/internal/contract"
)

// requestTimeout is longer than any request to a cluster that answers.
const requestTimeout = 15 * time.Second

const fieldOwner = client.FieldOwner("windsor")

func connect(kubeconfig string) (client.Client, error) {
	config, err := clientcmd.BuildConfigFromFlags("", kubeconfig)
	if err != nil {
		return nil, fail(contract.InputInvalid, "The kubeconfig is not valid: %v", err)
	}
	config.Timeout = requestTimeout
	config.WarningHandler = nil
	c, err := client.New(config, client.Options{})
	if err != nil {
		return nil, apiFailure(err, nil, false)
	}
	return c, nil
}

func loadScript(ctx context.Context, c client.Client, namespace, context string) (Script, error) {
	name := ScriptName(context)
	var cm corev1.ConfigMap
	err := c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, &cm)
	switch {
	case apierrors.IsNotFound(err):
		return Script{}, fail(contract.Internal, "stub script: ConfigMap %s/%s does not exist", namespace, name)
	case err != nil:
		return Script{}, apiFailure(err, &contract.Object{Kind: "ConfigMap", Namespace: namespace, Name: name}, false)
	}
	data, ok := cm.Data[scriptKey]
	if !ok {
		return Script{}, fail(contract.Internal, "stub script: ConfigMap %s/%s has no key %s", namespace, name, scriptKey)
	}
	script, err := ParseScript([]byte(data))
	if err != nil {
		return Script{}, fail(contract.Internal, "stub script: %v", err)
	}
	return script, nil
}

func objectOf(u *unstructured.Unstructured) contract.Object {
	return contract.Object{
		Group: u.GroupVersionKind().Group, Kind: u.GetKind(), Namespace: u.GetNamespace(), Name: u.GetName(),
	}
}

func emptyObject(apiVersion, kind, namespace, name string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetAPIVersion(apiVersion)
	u.SetKind(kind)
	u.SetNamespace(namespace)
	u.SetName(name)
	return u
}

// compare returns the action that makes an object in the cluster equal to a
// manifest, or "" when the object has every field of the manifest.
func compare(ctx context.Context, c client.Client, want *unstructured.Unstructured) (string, error) {
	live := emptyObject(want.GetAPIVersion(), want.GetKind(), want.GetNamespace(), want.GetName())
	err := c.Get(ctx, client.ObjectKeyFromObject(want), live)
	switch {
	case apierrors.IsNotFound(err):
		return contract.ActionCreate, nil
	case apierrors.IsForbidden(err):
		return contract.ActionUnknown, nil
	case err != nil:
		object := objectOf(want)
		return "", apiFailure(err, &object, false)
	case contains(live.Object, want.Object):
		return "", nil
	}
	return contract.ActionChange, nil
}

// exists reports if an object is in the cluster. The document has no way to
// show a delete that the command could not check, so a missing right is a
// failure.
func exists(ctx context.Context, c client.Client, u *unstructured.Unstructured) (bool, error) {
	live := emptyObject(u.GetAPIVersion(), u.GetKind(), u.GetNamespace(), u.GetName())
	err := c.Get(ctx, client.ObjectKeyFromObject(u), live)
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		object := objectOf(u)
		return false, apiFailure(err, &object, false)
	}
	return true, nil
}

func write(ctx context.Context, c client.Client, u *unstructured.Unstructured) error {
	err := c.Apply(ctx, client.ApplyConfigurationFromUnstructured(u.DeepCopy()), fieldOwner, client.ForceOwnership)
	if err != nil {
		object := objectOf(u)
		return apiFailure(err, &object, true)
	}
	return nil
}

func remove(ctx context.Context, c client.Client, u *unstructured.Unstructured) error {
	err := c.Delete(ctx, u.DeepCopy(), client.PropagationPolicy(metav1.DeletePropagationBackground))
	if err != nil && !apierrors.IsNotFound(err) {
		object := objectOf(u)
		return apiFailure(err, &object, true)
	}
	return nil
}

// contains reports if live has each field of want. The API server adds
// fields, so live can have more. Lists must have the same length.
func contains(live, want any) bool {
	switch want := want.(type) {
	case map[string]any:
		live, ok := live.(map[string]any)
		if !ok {
			return false
		}
		for key, value := range want {
			if got, ok := live[key]; !ok || !contains(got, value) {
				return false
			}
		}
		return true
	case []any:
		live, ok := live.([]any)
		if !ok || len(live) != len(want) {
			return false
		}
		for i := range want {
			if !contains(live[i], want[i]) {
				return false
			}
		}
		return true
	}
	a, _ := json.Marshal(live)
	b, _ := json.Marshal(want)
	return string(a) == string(b)
}

// apiFailure gives an error of the API server its class. A denial for missing
// rights says that the user "cannot" do the request, and every other denial
// comes from an admission policy.
func apiFailure(err error, object *contract.Object, isWrite bool) error {
	var status apierrors.APIStatus
	class := contract.Internal
	switch {
	case errors.Is(err, context.Canceled):
		return err
	case meta.IsNoMatchError(err):
		if isWrite {
			class = contract.WriteRefused
		}
	case apierrors.IsUnauthorized(err), apierrors.IsForbidden(err) && strings.Contains(err.Error(), " cannot "):
		class = contract.ClusterForbidden
	case !errors.As(err, &status), apierrors.IsServerTimeout(err), apierrors.IsTimeout(err),
		apierrors.IsServiceUnavailable(err), apierrors.IsTooManyRequests(err):
		class = contract.ClusterUnavailable
	case isWrite:
		class = contract.WriteRefused
	}
	f := fail(class, "%v", err)
	f.info.Object = object
	return f
}

// failure is a failed command with its error object.
type failure struct{ info contract.Error }

func (f *failure) Error() string { return f.info.Message }

func fail(class, format string, args ...any) *failure {
	return &failure{contract.Error{
		Class:     class,
		Message:   fmt.Sprintf(format, args...),
		Retryable: contract.Classes[class].Retryable,
	}}
}
