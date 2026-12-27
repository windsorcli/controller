package probe

import (
	"bytes"
	"compress/gzip"
	"slices"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	corev1 "k8s.io/api/core/v1"
)

func TestExpectations(t *testing.T) {
	got := parseSeries("# HELP a b\nup 1\nphase{context=\"smoke\",phase=\"Applied\"} 1\nphase{context=\"smoke\",phase=\"Held\"} 0\nlast{context=\"smoke\"} 1.7e+09\n")
	for text, want := range map[string]bool{
		`up = 1`: true,
		`up=0`:   false,
		`phase{phase="Applied",context="smoke"} = 1`: true,
		`phase{phase="Held"} = 1`:                    false,
		`phase{phase="Failed"} = 0`:                  false,
		`last > 5`:                                   true,
		`last < 5`:                                   false,
		`last < 2026-12-01T00:00:00Z`:                true,
		`last > 2026-12-01T00:00:00Z`:                false,
		`none = 0`:                                   false,
	} {
		parsed, err := parseExpectations([]string{text})
		if err != nil {
			t.Error(err)
		} else if parsed[0].holds(got) != want {
			t.Errorf("%s: got %t", text, !want)
		}
	}
	for _, text := range []string{"up", "up = ", "up = x", "{} = 1"} {
		if _, err := parseExpectations([]string{text}); err == nil {
			t.Errorf("%q is accepted", text)
		}
	}
}

func TestSearch(t *testing.T) {
	const value = "first line&\"<1>\nsecond /line+2\nshort"
	forms := encodings(value)
	for name, text := range map[string]string{
		"plain":                          "x" + value + "y",
		"base64":                         "Zmlyc3QgbGluZSYiPDE+CnNlY29uZCAvbGluZSsyCnNob3J0",
		"URL-safe base64":                "Zmlyc3QgbGluZSYiPDE-CnNlY29uZCAvbGluZSsyCnNob3J0",
		"JSON-escaped":                   `{"a":"first line&\"<1>\nsecond /line+2\nshort"}`,
		"JSON-escaped for HTML":          `first line\u0026\"\u003c1\u003e\nsecond /line+2\nshort`,
		"URL-encoded for a query":        "a=first+line%26%22%3C1%3E%0Asecond+%2Fline%2B2%0Ashort",
		"URL-encoded for a path":         "first%20line&%22%3C1%3E%0Asecond%20%2Fline+2%0Ashort",
		"line 2, plain":                  "error at second /line+2",
		"line 2, base64":                 "c2Vjb25kIC9saW5lKzI",
		"SHA-256 in hexadecimal":         "sha256:" + forms["SHA-256 in hexadecimal"],
		"line 1, SHA-256 in hexadecimal": forms["line 1, SHA-256 in hexadecimal"],
	} {
		problems := search([]place{{"events", map[string]string{"e": text}}}, forms, nil)
		if !slices.ContainsFunc(problems, func(p string) bool { return strings.HasSuffix(p, "("+name+")") }) {
			t.Errorf("%s: got %q", name, problems)
		}
	}
	if got := search([]place{{"events", map[string]string{"e": "a short line"}}}, forms, nil); len(got) != 0 {
		t.Errorf("got %q", got)
	}
	empty := []place{{"alerts", nil}, {"events", nil}, {"metrics", nil}}
	if diff := cmp.Diff([]string{"nothing to search in: events", "nothing to search in: metrics"},
		search(empty, forms, []string{"alert-slack", "events"})); diff != "" {
		t.Error(diff)
	}
	if got := search([]place{{"events", nil}}, forms, nil); len(got) != 1 {
		t.Errorf("an empty place gives %q", got)
	}
}

func TestConfigMapText(t *testing.T) {
	var data bytes.Buffer
	w := gzip.NewWriter(&data)
	_, _ = w.Write([]byte(`{"a":["x\ny"]}`))
	_ = w.Close()
	got, err := configMapText(corev1.ConfigMap{BinaryData: map[string][]byte{"plan": data.Bytes()}})
	if err != nil || !strings.Contains(got, "x\ny") {
		t.Errorf("got %q, %v", got, err)
	}
}

func TestCompareRights(t *testing.T) {
	got := rightSet{}
	required, permitted := tableRights([]expectedRule{
		{Resources: []string{"configmaps", "secrets"}, Verbs: []string{"get", "list"}},
		{Group: "batch", Resources: []string{"jobs"}, Verbs: []string{"create"}},
		{Resources: []string{"events", "pods"}, Verbs: []string{"get"}, Optional: true},
	})
	got.add([]string{""}, []string{"events"}, nil, []string{"get", "list"})
	got.add([]string{""}, []string{"configmaps"}, nil, []string{"get", "list"})
	got.add([]string{""}, []string{"secrets"}, []string{"registry"}, []string{"get", "delete"})
	got.add([]string{"*"}, []string{"*"}, nil, []string{"*"})
	if diff := cmp.Diff([]string{
		"namespace a: missing right: create jobs.batch",
		"namespace a: missing right: get secrets",
		"namespace a: missing right: list secrets",
		"namespace a: right that is not in the table: * *.*",
		"namespace a: right that is not in the table: delete secrets registry",
		"namespace a: right that is not in the table: list events",
	}, compareRights("a", got, required, permitted)); diff != "" {
		t.Error(diff)
	}
}
