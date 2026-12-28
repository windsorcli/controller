package engine_test

import (
	"slices"
	"testing"

	"github.com/windsorcli/controller/internal/engine"
)

// TestWrittenSecrets wants the Secrets of the last apply too when windsor did
// not end with a success, because it removes them last.
func TestWrittenSecrets(t *testing.T) {
	var (
		key   = engine.ObjectName{Namespace: "apps", Name: "key"}
		token = engine.ObjectName{Namespace: "data", Name: "token"}
		old   = engine.ObjectName{Namespace: "apps", Name: "old"}
	)
	input := engine.Input{
		Document: []byte(`{"previousSecrets": [{"namespace": "apps", "name": "old"}, {"namespace": "apps", "name": "key"}]}`),
		Secrets: engine.Values(`{"schemaVersion": 1, "secrets": [
			{"name": "token", "namespaces": ["data"]}, {"name": "key", "namespaces": ["apps"]}]}`),
	}
	for name, test := range map[string]struct {
		input   engine.Input
		applied bool
		want    []engine.ObjectName
		wantErr bool
	}{
		"applied":          {input: input, applied: true, want: []engine.ObjectName{key, token}},
		"failed":           {input: input, want: []engine.ObjectName{key, old, token}},
		"invalid Secrets":  {input: engine.Input{Document: input.Document, Secrets: engine.Values(`{`)}, wantErr: true},
		"invalid document": {input: engine.Input{Document: []byte(`{`), Secrets: input.Secrets}, wantErr: true},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := test.input.WrittenSecrets(test.applied)
			if (err != nil) != test.wantErr || !slices.Equal(got, test.want) {
				t.Errorf("WrittenSecrets() = %v, %v, want %v", got, err, test.want)
			}
		})
	}
}
