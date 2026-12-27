package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReport(t *testing.T) {
	for _, tt := range []struct {
		name, data, want string
		fails            bool
	}{
		{name: "document", data: "{\n  \"result\": \"Failed\"\n}\n", want: "{\"result\":\"Failed\"}\n"},
		{name: "no document", want: "null\n"},
		{name: "part of a document", data: `{"result":`, fails: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "outcome.json")
			if tt.data != "" {
				if err := os.WriteFile(path, []byte(tt.data), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			var out strings.Builder
			if err := report(path, &out); (err != nil) != tt.fails {
				t.Fatal(err)
			}
			if out.String() != tt.want {
				t.Errorf("got %q", out.String())
			}
		})
	}
}
