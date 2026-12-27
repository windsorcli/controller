package handoff

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	"github.com/google/go-cmp/cmp"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/windsorcli/controller/api/v1alpha1"
	"github.com/windsorcli/controller/tests/e2e/internal/contract"
)

const (
	digest1 = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
	digest2 = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
)

var (
	k8s        client.Client
	kubeconfig []byte
)

func TestMain(m *testing.M) {
	log.SetLogger(logr.Discard())
	code, err := runSuite(m)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		code = 1
	}
	os.Exit(code)
}

func runSuite(m *testing.M) (code int, err error) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		return 1, fmt.Errorf("KUBEBUILDER_ASSETS is not set. Run 'task test', which downloads the API server and sets it")
	}
	env := &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "..", "..", "config", "crd")},
		ErrorIfCRDPathMissing: true,
	}
	if _, err := env.Start(); err != nil {
		return 1, fmt.Errorf("start the API server: %w", err)
	}
	defer func() {
		if stopErr := env.Stop(); stopErr != nil {
			fmt.Fprintln(os.Stderr, "stop the API server:", stopErr)
		}
	}()
	user, err := env.AddUser(envtest.User{Name: "windsor", Groups: []string{"system:masters"}}, nil)
	if err != nil {
		return 1, err
	}
	if kubeconfig, err = user.KubeConfig(); err != nil {
		return 1, err
	}
	path := filepath.Join(os.TempDir(), fmt.Sprintf("handoff-%d.kubeconfig", os.Getpid()))
	if err := os.WriteFile(path, kubeconfig, 0o600); err != nil {
		return 1, err
	}
	defer func() { _ = os.Remove(path) }()
	if err := os.Setenv("KUBECONFIG", path); err != nil {
		return 1, err
	}
	if k8s, err = connect(); err != nil {
		return 1, err
	}
	return m.Run(), nil
}

func newNamespace(t *testing.T) string {
	t.Helper()
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "handoff-"}}
	if err := k8s.Create(t.Context(), ns); err != nil {
		t.Fatal(err)
	}
	return ns.Name
}

func file(t *testing.T, text string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "file.yaml")
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func contextFile(t *testing.T, namespace, domain string) string {
	return file(t, `apiVersion: windsorcli.dev/v1alpha1
kind: Context
metadata:
  name: prod
  namespace: `+namespace+`
spec:
  id: prod8k2
  prune: true
  blueprint:
    sources:
      - name: core
        url: oci://registry.example/core:v1
    kustomize:
      - name: ingress
        source: core
        substitutions:
          external_domain: `+domain+`
`)
}

func secretsFile(t *testing.T, value string) string {
	return file(t, `secrets:
  - name: db
    kustomization: ingress
    namespaces: [web]
    data:
      password: `+value+`
`)
}

func handoff(args ...string) (code int, stdout, stderr string) {
	var out, errOut strings.Builder
	code = Run(context.Background(), args, &out, &errOut)
	return code, out.String(), errOut.String()
}

func good[T any](t *testing.T, args ...string) T {
	t.Helper()
	code, stdout, stderr := handoff(args...)
	if code != 0 {
		t.Fatalf("exit code %d: %s", code, stderr)
	}
	var v T
	if err := json.Unmarshal([]byte(stdout), &v); err != nil {
		t.Fatal(err)
	}
	return v
}

func secretOf(t *testing.T, namespace, name string) (corev1.Secret, contract.Secrets) {
	t.Helper()
	var secret corev1.Secret
	if err := k8s.Get(t.Context(), client.ObjectKey{Namespace: namespace, Name: name}, &secret); err != nil {
		t.Fatal(err)
	}
	var values contract.Secrets
	if err := json.Unmarshal(secret.Data[SecretsKey], &values); err != nil {
		t.Fatal(err)
	}
	return secret, values
}

func contextOf(t *testing.T, namespace string) *v1alpha1.Context {
	t.Helper()
	var live v1alpha1.Context
	if err := k8s.Get(t.Context(), client.ObjectKey{Namespace: namespace, Name: "prod"}, &live); err != nil {
		t.Fatal(err)
	}
	return &live
}

func TestApplyTwice(t *testing.T) {
	ns := newNamespace(t)
	first := good[Result](t, "apply", "--context", contextFile(t, ns, "one.example"),
		"--secrets", secretsFile(t, "first"), "--digest", "core="+digest1)
	if diff := cmp.Diff(Result{Namespace: ns, Context: "prod", Generation: 1, Secret: "prod-secrets-1"}, first); diff != "" {
		t.Error(diff)
	}
	firstInput := good[json.RawMessage](t, "input", "--namespace", ns, "--name", "prod")

	secret, values := secretOf(t, ns, first.Secret)
	if secret.Immutable == nil || !*secret.Immutable {
		t.Error("the Secret is not immutable")
	}
	if secret.Labels[Label] != "true" {
		t.Errorf("labels: %v", secret.Labels)
	}
	want := []contract.Secret{{
		Name: "db", Kustomization: "ingress", Namespaces: []string{"web"}, Data: map[string]string{"password": "first"},
	}}
	if diff := cmp.Diff(want, values.Secrets); diff != "" {
		t.Error(diff)
	}
	if values.SchemaVersion != 1 || len(values.Salt) != 32 {
		t.Errorf("schemaVersion %d and a salt of %d bytes", values.SchemaVersion, len(values.Salt))
	}
	live := contextOf(t, ns)
	if live.Spec.SecretRef == nil || live.Spec.SecretRef.Name != first.Secret {
		t.Errorf("secretRef: %v", live.Spec.SecretRef)
	}
	if got := live.Spec.Blueprint.Sources[0].Digest; got != digest1 {
		t.Errorf("digest: %s", got)
	}

	second := good[Result](t, "apply", "--context", contextFile(t, ns, "two.example"),
		"--secrets", secretsFile(t, "second"), "--digest", "core="+digest2)
	if diff := cmp.Diff(Result{Namespace: ns, Context: "prod", Generation: 2, Secret: "prod-secrets-2"}, second); diff != "" { //nolint:gosec // The Secret is a name.
		t.Error(diff)
	}
	next := contextOf(t, ns)
	if next.UID != live.UID {
		t.Error("the second handoff replaced the Context")
	}
	if next.Spec.SecretRef.Name != second.Secret || next.Spec.Blueprint.Sources[0].Digest != digest2 {
		t.Errorf("the second handoff did not change the spec: %+v", next.Spec)
	}
	_, secondValues := secretOf(t, ns, second.Secret)
	if bytes.Equal(values.Salt, secondValues.Salt) {
		t.Error("both handoffs have the same salt")
	}
	if _, old := secretOf(t, ns, first.Secret); old.Secrets[0].Data["password"] != "first" {
		t.Error("the second handoff changed the first Secret")
	}
	if bytes.Equal(firstInput, good[json.RawMessage](t, "input", "--namespace", ns, "--name", "prod")) {
		t.Error("both handoffs have the same input")
	}
}

func TestPatch(t *testing.T) {
	path := contextFile(t, "patched", "x")
	var got v1alpha1.Context
	if err := readContext(path, `{"metadata": {"name": "other"}, "spec": {"origin": null, "drift": {"action": "Repair"}}}`, &got); err != nil {
		t.Fatal(err)
	}
	if got.Name != "other" || got.Namespace != "patched" || got.Spec.Drift.Action != "Repair" || got.Spec.ID == "" {
		t.Errorf("got %+v", got)
	}
}

func TestApplyWithoutSecrets(t *testing.T) {
	ns := newNamespace(t)
	path := contextFile(t, ns, "one.example")
	good[Result](t, "apply", "--context", path, "--secrets", secretsFile(t, "x"), "--digest", "core="+digest1)
	got := good[Result](t, "apply", "--context", path, "--digest", "core="+digest1)
	if got.Secret != "" {
		t.Errorf("Secret %s", got.Secret)
	}
	if ref := contextOf(t, ns).Spec.SecretRef; ref != nil {
		t.Errorf("secretRef: %v", ref)
	}
}

// A new handoff must not take the name of a Secret that was deleted, because a
// Run can still name it.
func TestSecretNameIsNotUsedAgain(t *testing.T) {
	ns := newNamespace(t)
	args := []string{"apply", "--context", contextFile(t, ns, "x"), "--secrets", secretsFile(t, "x"), "--digest", "core=" + digest1}
	first := good[Result](t, args...)
	secret, _ := secretOf(t, ns, first.Secret)
	if err := k8s.Delete(t.Context(), &secret); err != nil {
		t.Fatal(err)
	}
	if got := good[Result](t, args...).Secret; got != "prod-secrets-2" {
		t.Errorf("Secret %s", got)
	}
	other := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "prod-secrets-3", Namespace: ns}}
	if err := k8s.Create(t.Context(), other); err != nil {
		t.Fatal(err)
	}
	if got := good[Result](t, args...).Secret; got != "prod-secrets-4" {
		t.Errorf("Secret %s", got)
	}
}

// The command makes the input of the contract's example from a Context.
func TestInput(t *testing.T) {
	data, err := fs.ReadFile(os.DirFS("../contract/testdata"), "input.json")
	if err != nil {
		t.Fatal(err)
	}
	var want contract.Input
	if err := json.Unmarshal(data, &want); err != nil {
		t.Fatal(err)
	}
	ns := newNamespace(t)
	owner := &v1alpha1.Context{
		ObjectMeta: metav1.ObjectMeta{Name: want.Context.Name, Namespace: ns},
		Spec:       v1alpha1.ContextSpec{ID: want.Context.ID, Prune: want.Prune, Blueprint: want.Blueprint},
	}
	if _, err := Apply(t.Context(), k8s, owner, nil); err != nil {
		t.Fatal(err)
	}
	want.Context.GitopsNamespace = ns
	if diff := cmp.Diff(want, good[contract.Input](t, "input", "--namespace", ns, "--name", "prod")); diff != "" {
		t.Error(diff)
	}
}

func TestErrors(t *testing.T) {
	ns := newNamespace(t)
	path := contextFile(t, ns, "x")
	withRef := file(t, "apiVersion: windsorcli.dev/v1alpha1\nkind: Context\nmetadata: {name: prod, namespace: "+ns+"}\nspec: {id: a, blueprint: {}, secretRef: {name: x}}\n")
	for _, tt := range []struct {
		name   string
		args   []string
		code   int
		stderr string
	}{
		{"no command", nil, 2, "Usage"},
		{"unknown command", []string{"delete"}, 2, "Usage"},
		{"unknown flag", []string{"apply", "--nope"}, 2, "nope"},
		{"bad digest flag", []string{"apply", "--digest", "core"}, 2, "<source>=<digest>"},
		{"argument", []string{"input", "prod"}, 2, `unexpected argument "prod"`},
		{"help", []string{"apply", "-h"}, 0, "Usage"},
		{"no context file", []string{"apply"}, 1, "apply needs --context"},
		{"no name", []string{"input"}, 1, "input needs --name"},
		{"missing file", []string{"apply", "--context", "missing.yaml"}, 1, "missing.yaml"},
		{"unknown field", []string{"apply", "--context", file(t, "nope: 1")}, 1, "nope"},
		{"other kind", []string{"apply", "--context", file(t, "kind: Run")}, 1, "is not a Context"},
		{"secretRef in the file", []string{"apply", "--context", withRef}, 1, "spec.secretRef"},
		{"bad patch", []string{"apply", "--context", path, "--patch", "x"}, 1, "--patch"},
		{"unknown field in the patch", []string{"apply", "--context", path, "--patch", `{"spec": {"nope": 1}}`}, 1, "nope"},
		{"unknown source", []string{"apply", "--context", path, "--digest", "nope=x"}, 1, "a source that the blueprint does not have"},
		{"refused by the CRD", []string{"apply", "--context", path, "--digest", "core=x"}, 1, "spec.blueprint.sources[0].digest"},
		{"no such Context", []string{"input", "--namespace", ns, "--name", "nope"}, 1, "not found"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			code, stdout, stderr := handoff(tt.args...)
			if code != tt.code || stdout != "" || !strings.Contains(stderr, tt.stderr) {
				t.Errorf("exit code %d, stdout %q, stderr %q", code, stdout, stderr)
			}
		})
	}
	t.Run("no KUBECONFIG", func(t *testing.T) {
		t.Setenv("KUBECONFIG", "")
		if code, _, stderr := handoff("input", "--name", "prod"); code != 1 || !strings.Contains(stderr, "KUBECONFIG is not set") {
			t.Errorf("exit code %d, stderr %q", code, stderr)
		}
	})
}
