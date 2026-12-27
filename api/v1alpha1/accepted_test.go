package v1alpha1_test

import (
	"encoding/json"
	"testing"

	"github.com/google/go-cmp/cmp"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/windsorcli/controller/api/v1alpha1"
)

// TestEachFieldIsStored proves that the CRDs and the Go types have the same
// fields: the API server and the Go type each return the object that went in.
func TestEachFieldIsStored(t *testing.T) {
	t.Parallel()
	for file, typed := range map[string]client.Object{
		"context.yaml":  &v1alpha1.Context{},
		"run.yaml":      &v1alpha1.Run{},
		"approval.yaml": &v1alpha1.Approval{},
	} {
		t.Run(file, func(t *testing.T) {
			t.Parallel()
			want := load(t, file, newNamespace(t))
			got := want.DeepCopy()
			create(t, got)
			for _, field := range []string{"spec", "status"} {
				if diff := cmp.Diff(toJSON(t, want.Object[field]), toJSON(t, got.Object[field])); diff != "" {
					t.Errorf("%s from the API server (-want +got):\n%s", field, diff)
				}
			}

			if err := k8s.Get(t.Context(), client.ObjectKeyFromObject(got), typed); err != nil {
				t.Fatal(err)
			}
			data, err := json.Marshal(typed)
			if err != nil {
				t.Fatal(err)
			}
			decoded := &unstructured.Unstructured{}
			if err := json.Unmarshal(data, &decoded.Object); err != nil {
				t.Fatal(err)
			}
			for _, field := range []string{"spec", "status"} {
				if diff := cmp.Diff(toJSON(t, want.Object[field]), toJSON(t, decoded.Object[field])); diff != "" {
					t.Errorf("%s from the Go type (-want +got):\n%s", field, diff)
				}
			}
		})
	}
}

func TestAccepted(t *testing.T) {
	t.Parallel()
	const digest = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	for name, tc := range map[string]struct {
		file string
		edit edit
	}{
		"empty blueprint":                  {"context.yaml", edit{"spec.blueprint", map[string]any{}}},
		"blueprint with no Kustomization":  {"context.yaml", edit{"spec.blueprint.kustomize", nil}},
		"no Secret":                        {"context.yaml", edit{"spec.secretRef", nil}},
		"no origin":                        {"context.yaml", edit{"spec.origin", nil}},
		"no commit":                        {"context.yaml", edit{"spec.origin.commit", nil}},
		"no removals":                      {"context.yaml", edit{"spec.removals", []any{}}},
		"removal with an empty group":      {"context.yaml", edit{"spec.removals.1.group", ""}},
		"removal with no namespace":        {"context.yaml", edit{"spec.removals.0.namespace", nil}},
		"removal of a role with a colon":   {"context.yaml", edit{"spec.removals.1.name", "system:old"}},
		"Git source with a user over SSH":  {"context.yaml", edit{"spec.blueprint.sources.1.url", "ssh://git@github.com/example/apps"}},
		"Git source in the short SSH form": {"context.yaml", edit{"spec.blueprint.sources.1.url", "git@github.com:example/apps.git"}},
		"Git source with a port":           {"context.yaml", edit{"spec.blueprint.sources.1.url", "https://git.example.com:8443/apps@main"}},
		"OCI source with a port":           {"context.yaml", edit{"spec.blueprint.sources.0.url", "oci://localhost:5000/core:v1"}},
		"OCI source with a digest in url":  {"context.yaml", edit{"spec.blueprint.sources.0.url", "oci://ghcr.io/example/core:v1@" + digest}},
		"drift interval of 10 seconds":     {"context.yaml", edit{"spec.drift.interval", "10s"}},
		"drift interval with two units":    {"context.yaml", edit{"spec.drift.interval", "1h30m"}},
		"drift check":                      {"run.yaml", edit{"spec.trigger", "DriftCheck"}},
		"repair":                           {"run.yaml", edit{"spec.trigger", "Repair"}},
		"unknown error class":              {"run.yaml", edit{"status.apply.outcome.error.class", "Another"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			obj := load(t, tc.file, newNamespace(t))
			tc.edit.apply(t, obj)
			create(t, obj)
		})
	}
}

// TestUpdateAccepted proves that the user can change a Context and that the
// controller can change the status of a Run, whose spec is fixed.
func TestUpdateAccepted(t *testing.T) {
	t.Parallel()
	obj := load(t, "context.yaml", newNamespace(t))
	create(t, obj)
	edit{"spec.suspend", false}.apply(t, obj)
	if err := k8s.Update(t.Context(), obj); err != nil {
		t.Errorf("update the spec of a Context: %v", err)
	}

	obj = load(t, "run.yaml", newNamespace(t))
	create(t, obj)
	edit{"status.phase", "Applying"}.apply(t, obj)
	if err := k8s.Status().Update(t.Context(), obj); err != nil {
		t.Errorf("update the status of a Run: %v", err)
	}
}

// create creates the object and then writes its status, which the API server
// drops from a create request.
func create(t *testing.T, obj *unstructured.Unstructured) {
	t.Helper()
	status, hasStatus := obj.Object["status"]
	if err := k8s.Create(t.Context(), obj); err != nil {
		t.Fatal(err)
	}
	if !hasStatus {
		return
	}
	obj.Object["status"] = status
	if err := k8s.Status().Update(t.Context(), obj); err != nil {
		t.Fatal(err)
	}
}

func toJSON(t *testing.T, value any) string {
	t.Helper()
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}
