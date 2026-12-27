package main

import (
	"encoding/json"
	"io/fs"
	"os"
	"strings"
	"testing"

	"golang.org/x/crypto/bcrypt"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/yaml"
)

func TestRun(t *testing.T) {
	dir := t.TempDir()
	var out strings.Builder
	if err := run("localhost:5001", dir, &out); err != nil {
		t.Fatal(err)
	}
	data, err := fs.ReadFile(os.DirFS(dir), "config.json")
	if err != nil {
		t.Fatal(err)
	}
	var config dockerConfig
	if err := json.Unmarshal(data, &config); err != nil {
		t.Fatal(err)
	}

	var htpasswd, registry corev1.Secret
	documents := strings.Split(strings.TrimPrefix(out.String(), "---\n"), "---\n")
	if len(documents) != 2 {
		t.Fatalf("%d documents", len(documents))
	}
	for i, secret := range []*corev1.Secret{&htpasswd, &registry} {
		if err := yaml.UnmarshalStrict([]byte(documents[i]), secret); err != nil {
			t.Fatal(err)
		}
	}
	if registry.StringData[corev1.DockerConfigJsonKey] != string(data) {
		t.Error("the Secret for Flux and config.json differ")
	}
	name, hash, _ := strings.Cut(strings.TrimSpace(htpasswd.StringData["htpasswd"]), ":")
	for _, host := range []string{"localhost:5001", clusterHost} {
		got := config.Auths[host]
		if got.Username != name || bcrypt.CompareHashAndPassword([]byte(hash), []byte(got.Password)) != nil {
			t.Errorf("the credentials of %s do not match the htpasswd file", host)
		}
	}
}
