package stub

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/windsorcli/controller/api/v1alpha1"
	"github.com/windsorcli/controller/tests/e2e/internal/contract"
)

func digestOf(data string) string {
	sum := sha256.Sum256([]byte(data))
	return "sha256:" + hex.EncodeToString(sum[:])
}

func TestPull(t *testing.T) {
	const layer = "the layer"
	manifest := `{"schemaVersion":2,"layers":[{"digest":"` + digestOf(layer) + `"}]}`
	status, body := http.StatusOK, layer
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, password, _ := r.BasicAuth()
		switch {
		case status != http.StatusOK:
			w.WriteHeader(status)
		case user != "flux" || password != "right":
			w.WriteHeader(http.StatusUnauthorized)
		case r.URL.Path == "/v2/team/app/manifests/"+digestOf(manifest):
			_, _ = w.Write([]byte(manifest))
		case r.URL.Path == "/v2/team/app/blobs/"+digestOf(layer):
			_, _ = w.Write([]byte(body))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	host := strings.TrimPrefix(server.URL, "http://")

	f := newFixture(t, "")
	for name, password := range map[string]string{"right": "right", "wrong": "wrong"} {
		secret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Namespace: f.namespace, Name: name},
			Type:       corev1.SecretTypeDockerConfigJson,
			StringData: map[string]string{
				corev1.DockerConfigJsonKey: `{"auths":{"` + host + `":{"username":"flux","password":"` + password + `"}}}`,
			},
		}
		if err := k8s.Create(t.Context(), secret); err != nil {
			t.Fatal(err)
		}
	}
	use := func(host, secret, digest string) {
		f.input.Blueprint.Sources = []v1alpha1.Source{{
			Name: "app", URL: "oci://" + host + "/team/app:v1", SecretName: secret, Digest: v1alpha1.Digest(digest),
		}}
		f.writeInput()
	}

	use(host, "right", digestOf(manifest))
	f.good(plan)
	for _, secret := range []string{"", "wrong", "missing"} {
		use(host, secret, digestOf(manifest))
		f.bad(plan, contract.RegistryDenied)
	}
	use(host, "right", digestOf("other"))
	f.bad(plan, contract.SourceNotFound)

	use(host, "right", digestOf(manifest))
	body = "another layer"
	f.bad(plan, contract.Internal)
	body = layer
	for _, status = range []int{http.StatusTooManyRequests, http.StatusServiceUnavailable} {
		f.bad(plan, contract.RegistryUnavailable)
	}
	use("127.0.0.1:1", "", digestOf(manifest))
	f.bad(plan, contract.RegistryUnavailable)
}

func TestPlainHTTP(t *testing.T) {
	for host, want := range map[string]bool{
		"localhost:5000": true, "registry.registry.svc.cluster.local:5000": true, "127.0.0.1:80": true, "ghcr.io": false, "local.example.com": false,
	} {
		if got := plainHTTP(host); got != want {
			t.Errorf("%s: got %t", host, got)
		}
	}
}
