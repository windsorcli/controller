package v1alpha1_test

import (
	"strconv"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// refusal is an edit that makes a valid object invalid. The want string has
// the field and the error, so that another rule cannot pass the test.
type refusal struct {
	path  string
	value any
	want  string
}

func (r refusal) name() string {
	if s, ok := r.value.(string); ok && len(s) <= 40 {
		return r.path + "=" + strconv.Quote(s)
	}
	return r.path + " " + r.want
}

const (
	required = "Required value"
	pattern  = "should match"
	tooShort = "should be at least 1 chars long"
	tooLong  = "Too long"
)

func long(length int) string {
	return strings.Repeat("a", length)
}

func TestContextRefused(t *testing.T) {
	t.Parallel()
	source := "spec.blueprint.sources.0."
	kustomization := "spec.blueprint.kustomize.0."
	sourceError := "spec.blueprint.sources[0]"
	kustomizationError := "spec.blueprint.kustomize[0]"

	refusals := []refusal{
		{"spec", nil, "spec: " + required},
		{"spec.id", nil, "spec.id: " + required},
		{"spec.id", "", pattern},
		{"spec.id", "Prod", pattern},
		{"spec.id", "1prod", pattern},
		{"spec.id", "prod-", pattern},
		{"spec.id", "prod--1", pattern},
		{"spec.id", long(64), "spec.id: " + tooLong},
		{"spec.blueprint", nil, "spec.blueprint: " + required},
		{"spec.secretRef.name", nil, "spec.secretRef.name: " + required},
		{"spec.secretRef.name", "", tooShort},
		{"spec.secretRef.name", long(254), "spec.secretRef.name: " + tooLong},
		{"spec.origin.windsor", nil, "spec.origin.windsor: " + required},
		{"spec.origin.windsor", "", tooShort},

		{"spec.drift.action", "Delete", `supported values: "Report", "Repair"`},
		{"spec.drift.interval", "hourly", pattern},
		{"spec.drift.interval", "-1h", pattern},
		{"spec.drift.interval", "9s", "must be a duration of at least 10s"},
		{"spec.drift.interval", strings.Repeat("1", 32) + "s", "spec.drift.interval: " + tooLong},
		{"spec.drift.maxChanges", int64(0), "spec.drift.maxChanges in body should be greater than or equal to 1"},
		{"spec.drift.maxRepairs", int64(0), "spec.drift.maxRepairs in body should be greater than or equal to 1"},

		{"spec.removals.0.group", "apps/v1", pattern},
		{"spec.removals.0.group", long(254), "spec.removals[0].group: " + tooLong},
		{"spec.removals.0.kind", nil, "spec.removals[0].kind: " + required},
		{"spec.removals.0.kind", "*", pattern},
		{"spec.removals.0.kind", long(64), "spec.removals[0].kind: " + tooLong},
		{"spec.removals.0.namespace", "*", pattern},
		{"spec.removals.0.namespace", long(64), "spec.removals[0].namespace: " + tooLong},
		{"spec.removals.0.name", nil, "spec.removals[0].name: " + required},
		{"spec.removals.0.name", "", pattern},
		{"spec.removals.0.name", "web-*", pattern},
		{"spec.removals.0.name", long(254), "spec.removals[0].name: " + tooLong},

		{"spec.blueprint.sources.1.name", "core", `sources[1]: Duplicate value: {"name":"core"}`},
		{"spec.blueprint.sources", items(101, map[string]any{"url": "https://example.com"}), "spec.blueprint.sources: Too many"},
		{source + "name", nil, sourceError + ".name: " + required},
		{source + "name", "Core", pattern},
		{source + "name", long(64), sourceError + ".name: " + tooLong},
		{source + "url", nil, sourceError + ".url: " + required},
		{source + "url", "", pattern},
		{source + "url", "oci://" + long(2048), sourceError + ".url: " + tooLong},
		{source + "digest", nil, "an OCI source must have a digest"},
		{source + "digest", "sha256:abc", pattern},
		{source + "digest", "sha512:" + long(64), pattern},
		{source + "digest", "sha256:" + long(65), sourceError + ".digest: " + tooLong},
		{source + "url", "oci://ghcr.io/example/core@sha256:" + strings.Repeat("b", 64), "the digest in url must be equal to digest"},
		{source + "url", "https://token@github.com/example/core", "url must not have credentials"},
		{source + "url", "ssh://user:password@git.example.com/core", "url must not have credentials"},
		{source + "url", "user:password@git.example.com/core", "url must not have credentials"},
		{source + "secretName", long(254), sourceError + ".secretName: " + tooLong},

		{kustomization + "source", "other", "each kustomize entry must name a source in sources"},
		{"spec.blueprint.sources", nil, "each kustomize entry must name a source in sources"},
		{kustomization + "source", nil, kustomizationError + ".source: " + required},
		{kustomization + "source", long(64), kustomizationError + ".source: " + tooLong},
		{"spec.blueprint.kustomize.1.name", "ingress", `kustomize[1]: Duplicate value: {"name":"ingress"}`},
		{"spec.blueprint.kustomize", items(501, map[string]any{"source": "core"}), "spec.blueprint.kustomize: Too many"},
		{kustomization + "name", nil, kustomizationError + ".name: " + required},
		{kustomization + "name", "Ingress", pattern},
		{kustomization + "name", long(64), kustomizationError + ".name: " + tooLong},
		{kustomization + "namespace", long(64), kustomizationError + ".namespace: " + tooLong},
		{kustomization + "targetNamespace", long(64), kustomizationError + ".targetNamespace: " + tooLong},
		{kustomization + "patches.0.patch", nil, "patches[0].patch: " + required},
		{kustomization + "patches.0.patch", "", tooShort},
		{kustomization + "decryption.provider", nil, "decryption.provider: " + required},
		{kustomization + "decryption.provider", "", tooShort},
		{kustomization + "decryption.secretRef.name", nil, "decryption.secretRef.name: " + required},

		{"status.drift.count", nil, "status.drift.count: " + required},
		{"status.lastApplied.run", nil, "status.lastApplied.run: " + required},
		{"status.lastApplied.sources.0.name", nil, "status.lastApplied.sources[0].name: " + required},
		{"status.lastApplied.sources.0.url", nil, "status.lastApplied.sources[0].url: " + required},
		{"status.lastApplied.sources.1.name", "core", "status.lastApplied.sources[1]: Duplicate value"},
		{"status.orphans.0.name", nil, "status.orphans[0].name: " + required},
		{"status.orphans.0.name", "", tooShort},
		{"status.orphans.0.name", long(254), "status.orphans[0].name: " + tooLong},
		{"status.orphans.0.namespace", nil, "status.orphans[0].namespace: " + required},
		{"status.orphans.0.namespace", "", tooShort},
		{"status.orphans.0.namespace", long(64), "status.orphans[0].namespace: " + tooLong},
	}
	for _, field := range []string{"interval", "retryInterval", "timeout", "deleteTimeout"} {
		refusals = append(refusals,
			refusal{kustomization + field, "soon", pattern},
			refusal{kustomization + field, strings.Repeat("1", 32) + "s", kustomizationError + "." + field + ": " + tooLong},
			refusal{kustomization + field, "9999999999999h", kustomizationError + "." + field + ": Invalid value"},
		)
	}
	for _, field := range []string{"healthChecks.0.kind", "healthChecks.0.name", "healthCheckExprs.0.apiVersion", "healthCheckExprs.0.kind", "healthCheckExprs.0.current"} {
		refusals = append(refusals,
			refusal{kustomization + field, nil, strings.Replace(field, ".0.", "[0].", 1) + ": " + required},
			refusal{kustomization + field, "", tooShort},
		)
	}
	testRefusals(t, "context.yaml", refusals)
}

func TestRunRefused(t *testing.T) {
	t.Parallel()
	refusals := []refusal{
		{"spec", nil, "spec: " + required},
		{"spec.trigger", nil, "spec.trigger: " + required},
		{"spec.trigger", "Manual", `supported values: "Handoff", "DriftCheck", "Repair"`},
		{"spec.retryOf", long(254), "spec.retryOf: " + tooLong},
		{"spec.contextRef", nil, "spec.contextRef: " + required},
		{"spec.contextRef.name", nil, "spec.contextRef.name: " + required},
		{"spec.contextRef.name", "", tooShort},
		{"spec.contextRef.name", long(254), "spec.contextRef.name: " + tooLong},
		{"spec.contextRef.uid", nil, "spec.contextRef.uid: " + required},
		{"spec.contextRef.uid", "", tooShort},
		{"spec.contextRef.uid", long(64), "spec.contextRef.uid: " + tooLong},
		{"spec.contextRef.generation", nil, "spec.contextRef.generation: " + required},
		{"spec.contextRef.generation", int64(0), "should be greater than or equal to 1"},

		{"spec.input", nil, "spec.input: " + required},
		{"spec.input.id", nil, "spec.input.id: " + required},
		{"spec.input.id", "", tooShort},
		{"spec.input.id", long(64), "spec.input.id: " + tooLong},
		{"spec.input.blueprint", nil, "spec.input.blueprint: " + required},
		{"spec.input.prune", nil, "spec.input.prune: " + required},
		{"spec.input.secretRef.name", nil, "spec.input.secretRef.name: " + required},
		{"spec.input.secretRef.name", "", tooShort},
		{"spec.input.secretRef.name", long(254), "spec.input.secretRef.name: " + tooLong},
		{"spec.input.secretRef.uid", nil, "spec.input.secretRef.uid: " + required},
		{"spec.input.secretRef.uid", "", tooShort},
		{"spec.input.secretRef.uid", long(64), "spec.input.secretRef.uid: " + tooLong},
		{"spec.input.origin.windsor", nil, "spec.input.origin.windsor: " + required},
		{"spec.input.removals.0.kind", nil, "spec.input.removals[0].kind: " + required},
		{"spec.input.removals.0.name", "web-*", pattern},
		{"spec.input.previousSecrets.0.name", nil, "spec.input.previousSecrets[0].name: " + required},
		{"spec.input.previousSecrets.0.namespace", nil, "spec.input.previousSecrets[0].namespace: " + required},

		{"status.planDigest", "sha256:abc", pattern},
		{"status.planRef.name", nil, "status.planRef.name: " + required},
		{"status.holds.0.reason", nil, "status.holds[0].reason: " + required},
		{"status.approval.name", nil, "status.approval.name: " + required},
		{"status.approval.approvedBy", nil, "status.approval.approvedBy: " + required},
		{"status.apply.name", nil, "status.apply.name: " + required},
		{"status.apply.outcome.digest", nil, "status.apply.outcome.digest: " + required},
		{"status.apply.outcome.result", nil, "status.apply.outcome.result: " + required},
		{"status.apply.outcome.error.class", nil, "status.apply.outcome.error.class: " + required},
	}
	for _, count := range []string{"create", "change", "delete", "unknown"} {
		refusals = append(refusals, refusal{"status.changes." + count, nil, "status.changes." + count + ": " + required})
	}
	testRefusals(t, "run.yaml", refusals)
}

func TestApprovalRefused(t *testing.T) {
	t.Parallel()
	testRefusals(t, "approval.yaml", []refusal{
		{"spec", nil, "spec: " + required},
		{"spec.runRef", nil, "spec.runRef: " + required},
		{"spec.runRef.name", nil, "spec.runRef.name: " + required},
		{"spec.runRef.name", "", tooShort},
		{"spec.runRef.name", long(254), "spec.runRef.name: " + tooLong},
		{"spec.planDigest", nil, "spec.planDigest: " + required},
		{"spec.planDigest", "sha256:cccccccccccc", pattern},
		{"spec.planDigest", "sha256:" + long(65), "spec.planDigest: " + tooLong},
		{"spec.approvedBy", nil, "spec.approvedBy: " + required},
		{"spec.approvedBy", "", tooShort},
		{"spec.approvedBy", long(1025), "spec.approvedBy: " + tooLong},
	})
}

func TestSpecCannotChange(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		file string
		edit edit
		want string
	}{
		"Approval of another Run":  {"approval.yaml", edit{"spec.runRef.name", "prod-other"}, "an Approval cannot change"},
		"Approval of another plan": {"approval.yaml", edit{"spec.planDigest", "sha256:" + long(64)}, "an Approval cannot change"},
		"Approval by another user": {"approval.yaml", edit{"spec.approvedBy", "john"}, "an Approval cannot change"},
		"trigger of a Run":         {"run.yaml", edit{"spec.trigger", "Repair"}, "the spec of a Run cannot change"},
		"input of a Run":           {"run.yaml", edit{"spec.input.prune", true}, "the spec of a Run cannot change"},
		"field removed from a Run": {"run.yaml", edit{"spec.retryOf", nil}, "the spec of a Run cannot change"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			obj := load(t, tc.file, newNamespace(t))
			if err := k8s.Create(t.Context(), obj); err != nil {
				t.Fatal(err)
			}
			tc.edit.apply(t, obj)
			checkRefused(t, k8s.Update(t.Context(), obj), tc.want)
		})
	}
}

// testRefusals applies each edit to the object in the file and expects the API
// server to refuse the result.
func testRefusals(t *testing.T, file string, refusals []refusal) {
	t.Helper()
	namespace := newNamespace(t)
	for _, r := range refusals {
		t.Run(r.name(), func(t *testing.T) {
			t.Parallel()
			obj := load(t, file, namespace)
			obj.SetName("")
			obj.SetGenerateName("test-")
			if !strings.HasPrefix(r.path, "status.") {
				edit{r.path, r.value}.apply(t, obj)
				checkRefused(t, k8s.Create(t.Context(), obj), r.want)
				return
			}
			status := obj.Object["status"]
			if err := k8s.Create(t.Context(), obj); err != nil {
				t.Fatal(err)
			}
			obj.Object["status"] = status
			edit{r.path, r.value}.apply(t, obj)
			checkRefused(t, k8s.Status().Update(t.Context(), obj), r.want)
		})
	}
}

func checkRefused(t *testing.T, err error, want string) {
	t.Helper()
	switch {
	case err == nil:
		t.Error("the API server accepted the object")
	case !apierrors.IsInvalid(err):
		t.Errorf("error is not Invalid: %v", err)
	case !strings.Contains(err.Error(), want):
		t.Errorf("error %q does not contain %q", err, want)
	}
}

// items returns a list of objects with different names.
func items(count int, fields map[string]any) []any {
	list := make([]any, count)
	for i := range list {
		item := (&unstructured.Unstructured{Object: fields}).DeepCopy().Object
		item["name"] = "item-" + strconv.Itoa(i)
		list[i] = item
	}
	return list
}
