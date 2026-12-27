package v1alpha1_test

import (
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func TestContextDefaults(t *testing.T) {
	t.Parallel()
	defaults := []struct {
		path []string
		want any
	}{
		{[]string{"spec", "prune"}, false},
		{[]string{"spec", "suspend"}, false},
		{[]string{"spec", "drift", "action"}, "Report"},
		{[]string{"spec", "drift", "interval"}, "1h"},
		{[]string{"spec", "drift", "maxChanges"}, int64(10)},
		{[]string{"spec", "drift", "maxRepairs"}, int64(3)},
	}
	for name, drift := range map[string]map[string]any{
		"no drift field":    nil,
		"empty drift field": {},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			obj := load(t, "context.yaml", newNamespace(t))
			spec := map[string]any{"id": "prod", "blueprint": map[string]any{}}
			if drift != nil {
				spec["drift"] = drift
			}
			obj.Object["spec"] = spec
			if err := k8s.Create(t.Context(), obj); err != nil {
				t.Fatal(err)
			}
			for _, d := range defaults {
				got, found, err := unstructured.NestedFieldNoCopy(obj.Object, d.path...)
				if err != nil || !found || got != d.want {
					t.Errorf("%v = %v (found %t, error %v), want %v", d.path, got, found, err, d.want)
				}
			}
		})
	}
}
