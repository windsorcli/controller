package contract

import (
	"encoding/json"
	"io/fs"
	"os"
	"strings"
	"testing"
)

func read(t *testing.T, name string) []byte {
	t.Helper()
	data, err := fs.ReadFile(os.DirFS("testdata"), name)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

var examples = []string{
	"plan-no-deletes.json", "plan-one-delete.json", "plan-unknown-deletes.json", "apply-good.json", "apply-not-ready.json",
}

func TestCanonical(t *testing.T) {
	tests := []struct{ name, in, want string }{
		{
			"keys sort by UTF-16 code units",
			`{"\u20ac":1,"\r":2,"\ufb33":3,"1":4,"\ud83d\ude00":5,"\u0080":6,"\u00f6":7}`,
			"{\"\\r\":2,\"1\":4,\"\u0080\":6,\"\u00f6\":7,\"\u20ac\":1,\"\U0001f600\":5,\"\ufb33\":3}",
		},
		{
			"strings escape only what JSON needs",
			`"\u20ac$\u000F\u000aA'\u0042\u0022\u005c\\\"\/<&>\u2028"`,
			"\"\u20ac$\\u000f\\nA'B\\\"\\\\\\\\\\\"/<&>\u2028\"",
		},
		{
			"numbers",
			`[333333333.33333329,1E30,4.50,2e-3,0.000000000000000000000000001,-0,1e21,1e20,0.000001,1e-7]`,
			`[333333333.3333333,1e+30,4.5,0.002,1e-27,0,1e+21,100000000000000000000,0.000001,1e-7]`,
		},
		{"literals and empty values", ` { "a" : [ null , true , false , { } , [ ] ] } `, `{"a":[null,true,false,{},[]]}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := Canonical(json.RawMessage(tt.in))
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != tt.want {
				t.Errorf("got  %s\nwant %s", got, tt.want)
			}
		})
	}
}

func TestInputDigest(t *testing.T) {
	const want = "sha256:a00333a4cc3c3eee9d1f191c2cbfb6193d473a2aab53ab2d8051dc3860be9428"
	input, secrets := read(t, "input.json"), read(t, "secrets.json")

	got, err := InputDigest(input, secrets)
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Errorf("got %s, want %s", got, want)
	}

	for name, changed := range map[string][2][]byte{
		"value":         {input, []byte(strings.Replace(string(secrets), "example-only", "example-other", 1))},
		"salt":          {input, []byte(strings.Replace(string(secrets), "ZXhh", "ZXhi", 1))},
		"input":         {[]byte(strings.Replace(string(input), `"prune": true`, `"prune": false`, 1)), secrets},
		"unknown field": {[]byte(strings.Replace(string(input), `"prune": true`, `"prune": true, "new": 1`, 1)), secrets},
		"no secrets":    {input, nil},
	} {
		other, err := InputDigest(changed[0], changed[1])
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if other == want {
			t.Errorf("a change of the %s does not change the digest", name)
		}
	}
}

func TestInputDigestErrorHasNoValue(t *testing.T) {
	for _, secrets := range []string{
		`{"salt":"AAAA","secrets":[{"data":{"password":"s3cret"}`,
		`{"salt":"s3cret!","secrets":[]}`,
		`{"salt":"AAAA","secrets":["s3cret"]}`,
	} {
		_, err := InputDigest([]byte(`{}`), []byte(secrets))
		if err == nil || strings.Contains(err.Error(), "s3cret") {
			t.Errorf("%s: got the error %v", secrets, err)
		}
	}
}

func TestExamples(t *testing.T) {
	for _, name := range examples {
		t.Run(name, func(t *testing.T) {
			if err := Validate(read(t, name)); err != nil {
				t.Error(err)
			}
		})
	}
}

func TestInventoryDigest(t *testing.T) {
	a, _ := InventoryDigest([]string{"b", "a"})
	b, _ := InventoryDigest([]string{"a", "b"})
	c, _ := InventoryDigest(nil)
	d, _ := InventoryDigest([]string{})
	if a != b || c != d || a == c {
		t.Errorf("got %s, %s, %s, %s", a, b, c, d)
	}
}

func TestValidateRefuses(t *testing.T) {
	tests := []struct {
		name, file string
		edit       func(doc map[string]any)
		want       string
	}{
		{"unknown schema version", "plan-no-deletes.json", func(d map[string]any) { d["schemaVersion"] = 2 }, "schemaVersion is 2"},
		{"unknown field", "plan-no-deletes.json", func(d map[string]any) { d["extra"] = 1 }, "extra"},
		{"no version of windsor", "plan-no-deletes.json", func(d map[string]any) { delete(d, "windsorVersion") }, "windsorVersion"},
		{"bad time", "plan-no-deletes.json", func(d map[string]any) { d["finishedAt"] = "yesterday" }, "finishedAt"},
		{"good plan with an error", "plan-no-deletes.json", func(d map[string]any) { d["error"] = failure(Internal, false) }, "error is present: true"},
		{"good plan without orphans", "plan-no-deletes.json", func(d map[string]any) { delete(d, "orphans") }, "must have"},
		{"plan with clusterChanged", "plan-no-deletes.json", func(d map[string]any) { d["clusterChanged"] = false }, "clusterChanged"},
		{"apply without clusterChanged", "apply-good.json", func(d map[string]any) { delete(d, "clusterChanged") }, "clusterChanged"},
		{"failed plan with changes", "plan-no-deletes.json", func(d map[string]any) {
			d["result"], d["error"] = ResultFailed, failure(Internal, false)
		}, "must not have changes"},
		{"failed apply with a part of the plan", "apply-not-ready.json", func(d map[string]any) { delete(d, "counts") }, "all or none"},
		{"class of the other command", "apply-not-ready.json", func(d map[string]any) { d["error"] = failure(RegistryDenied, false) }, "RegistryDenied"},
		{"wrong retryable", "apply-not-ready.json", func(d map[string]any) { d["error"] = failure(NotReady, true) }, "retryable"},
		{"wrong plan digest", "plan-no-deletes.json", func(d map[string]any) { d["orphans"], d["inputDigest"] = []any{}, "sha256:"+strings.Repeat("0", 64) }, "planDigest"},
		{"wrong counts", "plan-no-deletes.json", func(d map[string]any) { d["counts"].(map[string]any)["delete"] = 1 }, "counts"},
		{"wrong order", "plan-no-deletes.json", func(d map[string]any) {
			c := d["changes"].([]any)
			c[0], c[1] = c[1], c[0]
		}, "not in order"},
		{"change without applied", "apply-good.json", func(d map[string]any) { delete(d["changes"].([]any)[0].(map[string]any), "applied") }, "applied"},
		{"delete by an unlisted Kustomization", "plan-one-delete.json", func(d map[string]any) {
			d["changes"].([]any)[3].(map[string]any)["kustomization"] = "other"
		}, "must be listed"},
		{"Namespace without cascades", "plan-one-delete.json", func(d map[string]any) {
			c := d["changes"].([]any)[3].(map[string]any)
			c["kind"] = "Namespace"
		}, "cascades"},
		{"good apply that is not ready", "apply-good.json", func(d map[string]any) {
			d["kustomizations"].([]any)[0].(map[string]any)["health"].(map[string]any)["ready"] = "False"
		}, "not ready"},
		{"unknown deletes without a reason", "plan-unknown-deletes.json", func(d map[string]any) {
			delete(d["kustomizations"].([]any)[1].(map[string]any)["deletes"].(map[string]any), "reason")
		}, "with the reason"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var doc map[string]any
			if err := json.Unmarshal(read(t, tt.file), &doc); err != nil {
				t.Fatal(err)
			}
			tt.edit(doc)
			data, err := json.Marshal(doc)
			if err != nil {
				t.Fatal(err)
			}
			if err := Validate(data); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("got the error %v, want one with %q", err, tt.want)
			}
		})
	}
}

func failure(class string, retryable bool) map[string]any {
	return map[string]any{"class": class, "message": "It failed.", "retryable": retryable}
}
