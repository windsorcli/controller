package v1alpha1_test

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/yaml"

	"github.com/windsorcli/controller/api/v1alpha1"
)

var (
	restConfig *rest.Config
	// k8s refuses an object with a field that is not in the CRD.
	k8s client.Client
)

func TestMain(m *testing.M) {
	os.Exit(runSuite(m))
}

func runSuite(m *testing.M) int {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		fmt.Fprintln(os.Stderr, "KUBEBUILDER_ASSETS is not set. Run 'task test', which downloads the API server and sets it.")
		return 1
	}
	env := &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "config", "crd")},
		ErrorIfCRDPathMissing: true,
	}
	defer func() {
		if err := env.Stop(); err != nil {
			fmt.Fprintln(os.Stderr, "stop the API server:", err)
		}
	}()

	var err error
	if restConfig, err = env.Start(); err != nil {
		fmt.Fprintln(os.Stderr, "start the API server:", err)
		return 1
	}
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{clientgoscheme.AddToScheme, v1alpha1.AddToScheme} {
		if err := add(scheme); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
	}
	c, err := client.New(restConfig, client.Options{Scheme: scheme})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	k8s = client.WithFieldValidation(c, metav1.FieldValidationStrict)
	return m.Run()
}

// newNamespace creates a namespace for one test. Its name is not the default
// namespace of Flux, because the CRDs must work in any namespace.
func newNamespace(t *testing.T) string {
	t.Helper()
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "test-"}}
	if err := k8s.Create(t.Context(), ns); err != nil {
		t.Fatal(err)
	}
	return ns.Name
}

// load reads a file in testdata. The object uses each field of its kind, so
// that a test can change any of them.
func load(t *testing.T, file, namespace string) *unstructured.Unstructured {
	t.Helper()
	data, err := fs.ReadFile(os.DirFS("testdata"), file)
	if err != nil {
		t.Fatal(err)
	}
	obj := &unstructured.Unstructured{}
	if err := yaml.Unmarshal(data, &obj.Object); err != nil {
		t.Fatal(err)
	}
	obj.SetNamespace(namespace)
	return obj
}

// edit is a change to one field. The path has the names of fields and the
// indexes of list items, such as "spec.removals.0.name". A nil value removes
// the field.
type edit struct {
	path  string
	value any
}

func (e edit) apply(t *testing.T, obj *unstructured.Unstructured) {
	t.Helper()
	var node any = obj.Object
	keys := strings.Split(e.path, ".")
	for i, key := range keys {
		last := i == len(keys)-1
		switch n := node.(type) {
		case map[string]any:
			_, found := n[key]
			switch {
			case last && e.value == nil && !found:
				t.Fatalf("%s: the object has no such field", e.path)
			case last && e.value == nil:
				delete(n, key)
			case last:
				n[key] = e.value
			default:
				node = n[key]
			}
		case []any:
			var index int
			if _, err := fmt.Sscanf(key, "%d", &index); err != nil || index >= len(n) {
				t.Fatalf("%s: the list has no item %q", e.path, key)
			}
			if last {
				n[index] = e.value
			} else {
				node = n[index]
			}
		default:
			t.Fatalf("%s: nothing at %q", e.path, key)
		}
	}
}
