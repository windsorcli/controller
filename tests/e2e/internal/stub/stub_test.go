package stub

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/windsorcli/controller/api/v1alpha1"
	"github.com/windsorcli/controller/tests/e2e/internal/contract"
)

const (
	plan  = contract.CommandPlan
	apply = contract.CommandApply
)

// The stub gives the example documents of the contract for the example input.
func TestExamples(t *testing.T) {
	examples := filepath.Join("contract", "testdata")
	read := func(path ...string) []byte {
		data, err := fs.ReadFile(os.DirFS(".."), filepath.ToSlash(filepath.Join(path...)))
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: contract.DefaultNamespace}}
	if err := k8s.Create(t.Context(), ns); err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatal(err)
	}

	for _, tt := range []struct{ script, plan, apply string }{
		{"no-deletes.yaml", "plan-no-deletes.json", "apply-good.json"},
		{"one-delete.yaml", "plan-one-delete.json", ""},
		{"unknown-deletes.yaml", "plan-unknown-deletes.json", ""},
		{"not-ready.yaml", "plan-no-deletes.json", "apply-not-ready.json"},
	} {
		t.Run(tt.script, func(t *testing.T) {
			f := &fixture{t: t, dir: t.TempDir(), namespace: contract.DefaultNamespace}
			f.input.Context.Name = "prod"
			f.write("input.json", read(examples, "input.json"))
			f.write("secrets.json", read(examples, "secrets.json"))
			f.write("kubeconfig", admin)
			f.script(string(read("stub", "testdata", tt.script)))

			for command, example := range map[string]string{plan: tt.plan, apply: tt.apply} {
				if example == "" {
					continue
				}
				f.good(plan)
				got := f.run(command)
				var want contract.Document
				if err := json.Unmarshal(read(examples, example), &want); err != nil {
					t.Fatal(err)
				}
				ignored := cmpopts.IgnoreFields(contract.Document{}, "WindsorVersion", "StartedAt", "FinishedAt")
				if diff := cmp.Diff(&want, got.doc, ignored); diff != "" {
					t.Errorf("%s differs from %s (-want +got):\n%s", command, example, diff)
				}
				if err := contract.Validate(got.raw); err != nil {
					t.Error(err)
				}
				if want := map[string]int{contract.ResultSucceeded: 0, contract.ResultFailed: 1}[want.Result]; got.code != want {
					t.Errorf("exit code %d, want %d", got.code, want)
				}
			}
		})
	}
}

func TestCommandLine(t *testing.T) {
	f := newFixture(t, "")
	good := f.args(plan)
	for name, args := range map[string][]string{
		"no command":       {},
		"other command":    {"up"},
		"other layer":      {"plan", "terraform"},
		"no outcome":       {"plan", "kustomize", "--from", f.dir},
		"no input":         {"plan", "kustomize", "--outcome", f.path(plan)},
		"apply, no plan":   {"apply", "kustomize", "--from", f.dir, "--outcome", f.path(apply)},
		"plan with a plan": append(slices.Clone(good), "--plan", f.path(plan)),
		"component name":   append(slices.Clone(good), "ingress"),
		"--json":           append(slices.Clone(good), "--json"),
		"--summary":        append(slices.Clone(good), "--summary"),
		"--prune":          append(slices.Clone(good), "--prune"),
	} {
		t.Run(name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			if code := Run(t.Context(), args, &stdout, &stderr); code != 1 {
				t.Errorf("exit code %d", code)
			}
			if stderr.Len() == 0 {
				t.Error("stderr is empty")
			}
			for _, command := range []string{plan, apply} {
				if _, err := os.Stat(f.path(command)); !os.IsNotExist(err) {
					t.Errorf("%s left a document: %v", command, err)
				}
			}
		})
	}
}

func TestInputInvalid(t *testing.T) {
	salt := strings.Repeat("A", 43) + "="
	tests := []struct {
		name string
		edit func(f *fixture)
	}{
		{"no input.json", func(f *fixture) { _ = os.Remove(filepath.Join(f.dir, "input.json")) }},
		{"input.json is not JSON", func(f *fixture) { f.write("input.json", []byte("{")) }},
		{"unknown version of input.json", func(f *fixture) { f.input.SchemaVersion = 2; f.writeInput() }},
		{"no context ID", func(f *fixture) { f.input.Context.ID = ""; f.writeInput() }},
		{"OCI source with no digest", func(f *fixture) {
			f.input.Blueprint.Sources = []v1alpha1.Source{{Name: "core", URL: "oci://localhost/core:v1"}}
			f.writeInput()
		}},
		{"no source for a Kustomization", func(f *fixture) {
			f.input.Blueprint.Kustomize = []v1alpha1.Kustomization{{Name: "app", Source: "core"}}
			f.writeInput()
		}},
		{"no kubeconfig", func(f *fixture) { _ = os.Remove(filepath.Join(f.dir, "kubeconfig")) }},
		{"secrets.json is not JSON", func(f *fixture) { f.write("secrets.json", []byte("{")) }},
		{"unknown version of secrets.json", func(f *fixture) {
			f.write("secrets.json", []byte(`{"schemaVersion":2,"salt":"`+salt+`","secrets":[]}`))
		}},
		{"short salt", func(f *fixture) { f.write("secrets.json", []byte(`{"schemaVersion":1,"salt":"AAAA","secrets":[]}`)) }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(t, "")
			tt.edit(f)
			f.bad(plan, contract.InputInvalid)
		})
	}
}

func TestApplyNeedsAGoodPlan(t *testing.T) {
	f := newFixture(t, "plan: {error: {class: RegistryDenied}}")
	f.bad(apply, contract.InputInvalid)
	f.bad(plan, contract.RegistryDenied)
	f.bad(apply, contract.InputInvalid)
}

// Each class that a script can ask for gives a valid document with the
// properties that the contract gives the class.
func TestScriptedErrors(t *testing.T) {
	for class, properties := range contract.Classes {
		if class == contract.NotReady {
			continue
		}
		for _, command := range properties.Commands {
			t.Run(command+"/"+class, func(t *testing.T) {
				after := ""
				if class == contract.WriteRefused {
					after = ", afterWrites: 0"
				}
				f := newFixture(t, command+": {error: {class: "+class+", message: It failed., object: {group: apps, kind: Deployment, name: web}"+after+"}}")
				if command == apply {
					f.good(plan)
				}
				doc := f.bad(command, class)
				want := &contract.Error{
					Class: class, Message: "It failed.", Retryable: properties.Retryable,
					Object: &contract.Object{Group: "apps", Kind: "Deployment", Name: "web"},
				}
				if diff := cmp.Diff(want, doc.Error); diff != "" {
					t.Error(diff)
				}
				if hasPlan := doc.PlanDigest != ""; hasPlan != (after != "") {
					t.Errorf("the document has a plan: %t", hasPlan)
				}
			})
		}
	}
}

func TestErrorOfANewClass(t *testing.T) {
	f := newFixture(t, "plan: {error: {class: QuotaExceeded, retryable: true}}")
	if doc := f.bad(plan, "QuotaExceeded"); !doc.Error.Retryable {
		t.Error("the error is not retryable")
	}
}

func TestErrorAfterWrites(t *testing.T) {
	f := newFixture(t, `
cluster:
  changes:
    - {action: create, by: windsor, kind: ConfigMap, namespace: app, name: a}
    - {action: create, by: windsor, kind: ConfigMap, namespace: app, name: b}
apply:
  error: {class: ClusterUnavailable, afterWrites: 1}
`)
	f.good(plan)
	doc := f.bad(apply, contract.ClusterUnavailable)
	if !*doc.ClusterChanged || !*doc.Changes[0].Applied || *doc.Changes[1].Applied {
		t.Errorf("clusterChanged %t, changes %+v", *doc.ClusterChanged, doc.Changes)
	}
}

func TestBadScripts(t *testing.T) {
	for name, script := range map[string]string{
		"unknown field":                "plan: {eror: {class: Internal}}",
		"unknown class":                "plan: {error: {class: RegistryDenyed}}",
		"class of the apply":           "plan: {error: {class: WriteRefused}}",
		"class of the plan":            "apply: {error: {class: RegistryDenied}}",
		"wrong retryable":              "plan: {error: {class: Stopped, retryable: false}}",
		"NotReady with no health":      "apply: {error: {class: NotReady}}",
		"PlanDiffers after a write":    "apply: {error: {class: PlanDiffers, afterWrites: 1}}",
		"two contents of an inventory": "cluster: {kustomizations: [{name: a, inventory: [], inventoryDigest: 'sha256:0'}]}",
		"bad inventory identifier":     "cluster: {kustomizations: [{name: a, inventory: [Deployment/web]}]}",
		"object with no name":          "cluster: {objects: [{apiVersion: v1, kind: ConfigMap}]}",
		"unknown action":               "cluster: {changes: [{action: add, by: windsor, kind: ConfigMap, name: a}]}",
		"delete by an unknown Flux":    "cluster: {changes: [{action: delete, by: flux, kind: ConfigMap, name: a, kustomization: x}]}",
		"the same change two times":    "cluster: {changes: [{action: create, by: windsor, kind: A, name: a}, {action: delete, by: windsor, kind: A, name: a}]}",
	} {
		t.Run(name, func(t *testing.T) {
			doc := newFixture(t, script).bad(plan, contract.Internal)
			if !strings.Contains(doc.Error.Message, "stub script") {
				t.Errorf("message %q", doc.Error.Message)
			}
		})
	}
	t.Run("no script", func(t *testing.T) {
		f := newFixture(t, "")
		f.input.Context.Name = "other"
		f.writeInput()
		if doc := f.bad(plan, contract.Internal); !strings.Contains(doc.Error.Message, ScriptName("other")) {
			t.Errorf("message %q", doc.Error.Message)
		}
	})
	t.Run("wait after no write", func(t *testing.T) {
		f := newFixture(t, "apply: {waitAfterWrite: 1s}")
		f.good(plan)
		f.bad(apply, contract.Internal)
	})
}

// An old document must not look like the outcome of a command that wrote none.
func TestExitWithoutDocument(t *testing.T) {
	f := newFixture(t, "")
	f.good(plan)
	f.script("plan: {exitWithoutDocument: true}")
	if out := f.run(plan); out.code != 1 || out.raw != nil {
		t.Errorf("exit code %d, document %s", out.code, out.raw)
	}
	f.script("plan: {exitWithoutDocument: true, exitCode: 0}")
	if out := f.run(plan); out.code != 0 || out.raw != nil {
		t.Errorf("exit code %d, document %s", out.code, out.raw)
	}
}

func TestDocumentsThatBreakTheContract(t *testing.T) {
	f := newFixture(t, "plan: {patch: {schemaVersion: 2, error: null, counts: {create: 7}, extra: {a: 1}}}")
	out := f.run(plan)
	var doc map[string]any
	if err := json.Unmarshal(out.raw, &doc); err != nil {
		t.Fatal(err)
	}
	counts := doc["counts"].(map[string]any)
	if out.code != 0 || doc["schemaVersion"] != 2.0 || counts["create"] != 7.0 || counts["delete"] != 0.0 || doc["extra"] == nil {
		t.Errorf("exit code %d, document %s", out.code, out.raw)
	}

	f.script("plan: {raw: 'not JSON', exitCode: 3}")
	if out := f.run(plan); out.code != 3 || string(out.raw) != "not JSON\n" {
		t.Errorf("exit code %d, document %s", out.code, out.raw)
	}
}

// The document must be over the size of a Kubernetes object after gzip.
func TestDocumentTooLarge(t *testing.T) {
	f := newFixture(t, "cluster: {moreCreates: 10000}")
	doc := f.good(plan)
	if doc.Counts.Create != 10000 {
		t.Errorf("counts %+v", doc.Counts)
	}
	data, err := os.ReadFile(f.path(plan))
	if err != nil {
		t.Fatal(err)
	}
	var compressed bytes.Buffer
	w, _ := gzip.NewWriterLevel(&compressed, gzip.BestCompression)
	_, _ = w.Write(data)
	_ = w.Close()
	if compressed.Len() < 1<<20 {
		t.Errorf("the document has %d bytes after gzip", compressed.Len())
	}
	if again := f.good(plan); again.PlanDigest != doc.PlanDigest {
		t.Error("the names are not the same for each run")
	}
}

func TestKustomizations(t *testing.T) {
	script := `
cluster:
  changes:
    - {action: change, by: windsor, group: source.toolkit.fluxcd.io, kind: GitRepository, name: git}
  kustomizations:
    - {name: left, inventory: [app_web_apps_Deployment, _app__Namespace, "_app__admin_rbac.authorization.k8s.io_ClusterRole", flux_inner_kustomize.toolkit.fluxcd.io_Kustomization]}
    - {name: kept-objects, prune: false, inventory: [app_db_apps_Deployment]}
    - {name: no-inventory}
`
	f := newFixture(t, script)
	f.input.Blueprint = v1alpha1.Blueprint{
		Sources:   []v1alpha1.Source{{Name: "git", URL: "https://example.com/repo.git", Ref: &v1alpha1.SourceRef{Branch: "main"}}},
		Kustomize: []v1alpha1.Kustomization{{Name: "app", Source: "git", Force: new(true)}, {Name: "b", Source: "git"}},
	}
	f.writeInput()

	doc := f.good(plan)
	var got []string
	for _, c := range doc.Changes {
		line := strings.Join([]string{c.Action, c.By, c.Kind, c.Namespace, c.Name, c.Kustomization}, " ")
		if c.Cascades {
			line += " cascades"
		}
		got = append(got, strings.ReplaceAll(line, f.namespace, "NS"))
	}
	want := []string{
		"delete flux ClusterRole  app:admin left",
		"delete flux Deployment app web left",
		"change windsor GitRepository  git ",
		"delete windsor Kustomization NS kept-objects ",
		"delete windsor Kustomization NS left ",
		"delete windsor Kustomization NS no-inventory ",
		"delete flux Kustomization flux inner left cascades",
		"delete flux Namespace  app left cascades",
	}
	slices.Sort(want)
	slices.Sort(got)
	if diff := cmp.Diff(want, got); diff != "" {
		t.Error(diff)
	}
	var names []string
	for _, k := range doc.Kustomizations {
		names = append(names, strings.TrimSpace(k.Name+" "+k.Deletes.Status+" "+k.Deletes.Reason))
		if k.Force != (k.Name == "app") {
			t.Errorf("%s has force %t", k.Name, k.Force)
		}
	}
	wantNames := []string{"app notChecked GitSource", "b notChecked GitSource", "kept-objects known", "left known", "no-inventory unknown InventoryMissing"}
	if diff := cmp.Diff(wantNames, names); diff != "" {
		t.Error(diff)
	}
	if doc.Sources[0].Type != contract.SourceGit || doc.Sources[0].Ref != "main" {
		t.Errorf("source %+v", doc.Sources[0])
	}
	f.good(apply)

	f.input.Prune = false
	f.writeInput()
	doc = f.good(plan)
	if len(doc.Orphans) != 3 || doc.Counts.Delete != 0 || len(doc.Kustomizations) != 2 {
		t.Errorf("orphans %+v, counts %+v", doc.Orphans, doc.Counts)
	}
}

func TestPlanDiffers(t *testing.T) {
	const base = "cluster: {changes: [{action: create, by: windsor, kind: ConfigMap, name: a}], kustomizations: [{name: app, inventory: [a_b__ConfigMap]}]}\n"
	tests := []struct {
		name   string
		change func(f *fixture)
	}{
		{"input", func(f *fixture) { f.input.Context.ID = "test2"; f.writeInput() }},
		{"secrets", func(f *fixture) {
			f.write("secrets.json", []byte(`{"schemaVersion":1,"salt":"`+strings.Repeat("A", 43)+`=","secrets":[{"name":"a","namespaces":["a"],"data":{"a":"b"}}]}`))
		}},
		{"changes", func(f *fixture) {
			f.script(base + "apply: {cluster: {kustomizations: [{name: app, inventory: [a_b__ConfigMap]}]}}")
		}},
		{"inventory", func(f *fixture) {
			f.script(base + "apply: {cluster: {changes: [{action: create, by: windsor, kind: ConfigMap, name: a}], kustomizations: [{name: app, inventory: []}]}}")
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(t, base)
			f.good(plan)
			f.good(apply)
			tt.change(f)
			if doc := f.bad(apply, contract.PlanDiffers); *doc.ClusterChanged || doc.PlanDigest != "" {
				t.Errorf("document %+v", doc)
			}
		})
	}
}

// getData returns the data of a ConfigMap, or nil when it does not exist.
func getData(t *testing.T, namespace, name string) map[string]string {
	t.Helper()
	var cm corev1.ConfigMap
	err := k8s.Get(t.Context(), client.ObjectKey{Namespace: namespace, Name: name}, &cm)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return cm.Data
}

func TestRealObjects(t *testing.T) {
	f := newFixture(t, "")
	script := func(value string) string {
		return `
cluster:
  objects:
    - {apiVersion: v1, kind: ConfigMap, metadata: {name: app, namespace: NS}, data: {key: VALUE}}
  removed:
    - {apiVersion: v1, kind: ConfigMap, name: old, namespace: NS}
`[1:] + "# " + value
	}
	set := func(value string) {
		f.script(strings.NewReplacer("NS", f.namespace, "VALUE", value).Replace(script(value)))
	}
	old := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: f.namespace, Name: "old"}}
	if err := k8s.Create(t.Context(), old); err != nil {
		t.Fatal(err)
	}

	set("one")
	if doc := f.good(plan); *doc.Counts != (contract.Counts{Create: 1, Delete: 1}) {
		t.Errorf("counts %+v", doc.Counts)
	}
	if getData(t, f.namespace, "app") != nil {
		t.Error("the plan wrote an object")
	}
	if doc := f.good(apply); !*doc.ClusterChanged {
		t.Error("clusterChanged is false")
	}
	if got := getData(t, f.namespace, "app")["key"]; got != "one" {
		t.Errorf("the object has %q", got)
	}
	if doc := f.good(plan); len(doc.Changes) != 0 {
		t.Errorf("a second plan has the changes %+v", doc.Changes)
	}
	if doc := f.good(apply); *doc.ClusterChanged {
		t.Error("an apply with no changes has clusterChanged true")
	}

	set("two")
	if doc := f.good(plan); *doc.Counts != (contract.Counts{Change: 1}) {
		t.Errorf("counts %+v", doc.Counts)
	}
	set("two")
	if err := k8s.Delete(t.Context(), &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: f.namespace, Name: "app"}}); err != nil {
		t.Fatal(err)
	}
	f.bad(apply, contract.PlanDiffers)
}

func TestWriteRefused(t *testing.T) {
	f := newFixture(t, "")
	f.script(`
cluster:
  objects:
    - {apiVersion: v1, kind: ConfigMap, metadata: {name: a, namespace: ` + f.namespace + `}, data: {key: value}}
    - {apiVersion: v1, kind: Service, metadata: {name: b, namespace: ` + f.namespace + `}, spec: {ports: [{port: 99999}]}}
`)
	f.good(plan)
	doc := f.bad(apply, contract.WriteRefused)
	if doc.Error.Object == nil || doc.Error.Object.Kind != "Service" || !*doc.Changes[0].Applied || *doc.Changes[1].Applied {
		t.Errorf("document %+v", doc)
	}
}

func TestSecrets(t *testing.T) {
	f := newFixture(t, "cluster: {writeSecrets: true}")
	write := func(name string) {
		f.write("secrets.json", []byte(`{"schemaVersion":1,"salt":"`+strings.Repeat("A", 43)+`=","secrets":[{"name":"`+name+
			`","kustomization":"app","namespaces":["`+f.namespace+`"],"data":{"password":"example-only"}}]}`))
	}
	write("first")
	f.good(plan)
	f.good(apply)
	var secret corev1.Secret
	if err := k8s.Get(t.Context(), client.ObjectKey{Namespace: f.namespace, Name: "first"}, &secret); err != nil {
		t.Fatal(err)
	}
	if string(secret.Data["password"]) != "example-only" {
		t.Errorf("the Secret has the data %v", secret.Data)
	}

	write("second")
	f.input.PreviousSecrets = []contract.ObjectName{{Namespace: f.namespace, Name: "first"}}
	f.writeInput()
	if doc := f.good(plan); *doc.Counts != (contract.Counts{Create: 1, Delete: 1}) {
		t.Errorf("counts %+v", doc.Counts)
	}
	f.good(apply)
	if err := k8s.Get(t.Context(), client.ObjectKey{Namespace: f.namespace, Name: "first"}, &secret); !apierrors.IsNotFound(err) {
		t.Errorf("the first Secret is still there: %v", err)
	}
}

// A plan that may not read an object lists it as unknown, and the apply writes
// it, also when the contents are already correct.
func TestMissingRights(t *testing.T) {
	f := newFixture(t, "")
	f.script(`
cluster:
  objects:
    - {apiVersion: v1, kind: Secret, metadata: {name: app, namespace: ` + f.namespace + `}, stringData: {key: value}}
`)
	f.write("kubeconfig", reader)
	f.bad(plan, contract.ClusterForbidden)

	role := &rbacv1.Role{
		ObjectMeta: metav1.ObjectMeta{Namespace: f.namespace, Name: "reader"},
		Rules:      []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"configmaps"}, Verbs: []string{"get"}}},
	}
	binding := &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Namespace: f.namespace, Name: "reader"},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: "reader"},
		Subjects:   []rbacv1.Subject{{APIGroup: rbacv1.GroupName, Kind: "Group", Name: "readers"}},
	}
	for _, o := range []client.Object{role, binding} {
		if err := k8s.Create(t.Context(), o); err != nil {
			t.Fatal(err)
		}
	}
	// The authorizer of the API server reads the new Role from a cache.
	deadline := time.Now().Add(10 * time.Second)
	for f.run(plan).code != 0 && time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
	}
	if doc := f.good(plan); *doc.Counts != (contract.Counts{Unknown: 1}) {
		t.Errorf("counts %+v", doc.Counts)
	}
	if doc := f.bad(apply, contract.ClusterForbidden); doc.Error.Object == nil || doc.Error.Object.Name != "app" {
		t.Errorf("error %+v", doc.Error)
	}

	f.write("kubeconfig", admin)
	if doc := f.good(apply); *doc.Counts != (contract.Counts{Unknown: 1}) || !*doc.Changes[0].Applied {
		t.Errorf("document %+v", doc)
	}
}

func TestClusterUnavailable(t *testing.T) {
	f := newFixture(t, "")
	f.write("kubeconfig", []byte(`{"apiVersion":"v1","kind":"Config","current-context":"a","contexts":[{"name":"a","context":{"cluster":"a"}}],"clusters":[{"name":"a","cluster":{"server":"http://127.0.0.1:1"}}]}`))
	f.bad(plan, contract.ClusterUnavailable)
}

func TestSecretValuesAreRemoved(t *testing.T) {
	f := newFixture(t, `
plan:
  log: ["the value is example-only", "in base64 ZXhhbXBsZS1vbmx5", "nothing here", "line of-the-key-1"]
  error: {class: Internal, message: "it failed with example-only"}
`)
	f.write("secrets.json", []byte(`{"schemaVersion":1,"salt":"`+strings.Repeat("A", 43)+
		`=","secrets":[{"name":"a","namespaces":["a"],"data":{"a":"example-only","b":"of-the-key-1\nof-the-key-2"}}]}`))
	out := f.run(plan)
	if doc := f.failed(out, contract.Internal); doc.Error.Message != masked {
		t.Errorf("message %q", doc.Error.Message)
	}
	want := masked + "\n" + masked + "\nnothing here\n" + masked + "\n"
	if out.stdout != want || out.stderr != "windsor: Internal: "+masked+"\n" {
		t.Errorf("stdout %q, stderr %q", out.stdout, out.stderr)
	}
}

func TestWait(t *testing.T) {
	f := newFixture(t, "plan: {wait: 1s}")
	start := time.Now()
	f.good(plan)
	if d := time.Since(start); d < time.Second {
		t.Errorf("the plan took %s", d)
	}
}

// start runs the compiled stub and waits for a line on its stdout.
func (f *fixture) start(command, text string) *exec.Cmd {
	f.t.Helper()
	ctx, cancel := context.WithTimeout(f.t.Context(), 30*time.Second)
	f.t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, binary, f.args(command)...) //nolint:gosec // The test compiled this program.
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		f.t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		f.t.Fatal(err)
	}
	for lines := bufio.NewScanner(stdout); lines.Scan(); {
		if strings.Contains(lines.Text(), text) {
			return cmd
		}
	}
	f.t.Fatalf("the stub did not print %q", text)
	return nil
}

func TestStopped(t *testing.T) {
	t.Run("plan", func(t *testing.T) {
		f := newFixture(t, "plan: {wait: 5m}")
		cmd := f.start(plan, "Waiting")
		if _, err := os.Stat(f.path(plan)); !os.IsNotExist(err) {
			t.Errorf("there is a document before the end: %v", err)
		}
		if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
			t.Fatal(err)
		}
		_ = cmd.Wait()
		f.failed(f.read(plan, cmd.ProcessState.ExitCode(), "", ""), contract.Stopped)
		info, err := os.Stat(f.path(plan))
		if err != nil || info.Mode().Perm() != 0o600 {
			t.Errorf("mode %v, error %v", info.Mode(), err)
		}
		if left, _ := filepath.Glob(filepath.Join(f.dir, ".outcome-*")); len(left) != 0 {
			t.Errorf("temporary files %v", left)
		}
	})

	t.Run("apply between two writes", func(t *testing.T) {
		f := newFixture(t, "")
		f.script(`
cluster:
  objects:
    - {apiVersion: v1, kind: ConfigMap, metadata: {name: a, namespace: ` + f.namespace + `}, data: {key: value}}
    - {apiVersion: v1, kind: ConfigMap, metadata: {name: b, namespace: ` + f.namespace + `}, data: {key: value}}
apply: {waitAfterWrite: 5m}
`)
		f.good(plan)
		cmd := f.start(apply, "Waiting")
		if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
			t.Fatal(err)
		}
		_ = cmd.Wait()
		doc := f.failed(f.read(apply, cmd.ProcessState.ExitCode(), "", ""), contract.Stopped)
		if !*doc.ClusterChanged || !*doc.Changes[0].Applied || *doc.Changes[1].Applied {
			t.Errorf("document %+v", doc)
		}
		if getData(t, f.namespace, "a") == nil || getData(t, f.namespace, "b") != nil {
			t.Error("the apply must write only the first object")
		}
	})

	t.Run("before the start", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		f := newFixture(t, "")
		f.failed(f.runContext(ctx, plan), contract.Stopped)
	})
}

// The container test reads the real OOMKilled. This one makes sure that the
// stub never takes the memory of a host with no limit.
func TestUseMemoryNeedsALimit(t *testing.T) {
	original := memoryLimitFile
	t.Cleanup(func() { memoryLimitFile = original })
	f := newFixture(t, "plan: {useMemory: true}")
	memoryLimitFile = filepath.Join(f.dir, "memory.max")
	f.bad(plan, contract.Internal)
	f.write("memory.max", []byte("max\n"))
	f.bad(plan, contract.Internal)
	f.write("memory.max", []byte("4194304\n"))
	if doc := f.bad(plan, contract.Internal); !strings.Contains(doc.Error.Message, "has 8 MiB") {
		t.Errorf("message %q", doc.Error.Message)
	}
}
