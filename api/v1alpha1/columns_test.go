package v1alpha1_test

import (
	"fmt"
	"testing"

	"github.com/google/go-cmp/cmp"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"

	"github.com/windsorcli/controller/api/v1alpha1"
)

func TestPrintedColumns(t *testing.T) {
	t.Parallel()
	config := rest.CopyConfig(restConfig)
	config.APIPath = "/apis"
	config.GroupVersion = &v1alpha1.GroupVersion
	config.NegotiatedSerializer = scheme.Codecs.WithoutConversion()
	c, err := rest.RESTClientFor(config)
	if err != nil {
		t.Fatal(err)
	}

	for file, tc := range map[string]struct {
		resource string
		columns  []string
		cells    []string
	}{
		"context.yaml": {
			"contexts",
			[]string{"Name", "Ready", "Reason", "Blueprint", "Drift"},
			[]string{"prod", "False", "Held", "core:v0.10.0", "0"},
		},
		"run.yaml": {
			"runs",
			[]string{"Name", "Trigger", "Phase", "Create", "Change", "Delete"},
			[]string{"prod-7k2fd", "Handoff", "Held", "1", "2", "3"},
		},
		"approval.yaml": {
			"approvals",
			[]string{"Name", "Run", "Approved By"},
			[]string{"prod-7k2fd-abcde", "prod-7k2fd", "jane"},
		},
	} {
		t.Run(tc.resource, func(t *testing.T) {
			t.Parallel()
			namespace := newNamespace(t)
			create(t, load(t, file, namespace))

			table := &metav1.Table{}
			err := c.Get().Namespace(namespace).Resource(tc.resource).
				SetHeader("Accept", "application/json;as=Table;v=v1;g=meta.k8s.io").
				Do(t.Context()).Into(table)
			if err != nil {
				t.Fatal(err)
			}
			var columns, cells []string
			for i, column := range table.ColumnDefinitions {
				columns = append(columns, column.Name)
				cells = append(cells, fmt.Sprint(table.Rows[0].Cells[i]))
			}
			if diff := cmp.Diff(append(tc.columns, "Age"), columns); diff != "" {
				t.Errorf("columns (-want +got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.cells, cells[:len(cells)-1]); diff != "" {
				t.Errorf("cells before Age (-want +got):\n%s", diff)
			}
		})
	}
}
