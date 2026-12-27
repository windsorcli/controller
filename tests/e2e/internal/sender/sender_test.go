package sender

import (
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestRun(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.Method != http.MethodPut || r.URL.Path != "/a/plan" || string(body) != "{}" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if _, ok := r.Header["Authorization"]; !ok {
			w.WriteHeader(http.StatusUnauthorized)
		} else if r.Header.Get("Authorization") != "Bearer x=y" {
			w.WriteHeader(http.StatusForbidden)
		}
	}))
	defer server.Close()
	authority := filepath.Join(t.TempDir(), "ca.crt")
	data := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	if err := os.WriteFile(authority, data, 0o600); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"URL": server.URL + "/{run}/{step}", "METHOD": http.MethodPut, "CA_FILE": authority}
	got, err := Run([]string{
		"--run", "a", "--step", "plan", "--document", "{}",
		"--token", "none=", "--token", "good=x=y", "--token", "bad=z",
	}, func(name string) string { return env[name] }, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"bad":403,"good":200,"none":401}`; string(got) != want {
		t.Errorf("got %s, want %s", got, want)
	}
}

func TestRunNeedsTheAuthority(t *testing.T) {
	server := httptest.NewTLSServer(http.NotFoundHandler())
	defer server.Close()
	authority := filepath.Join(t.TempDir(), "ca.crt")
	if err := os.WriteFile(authority, []byte("no certificate"), 0o600); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"URL": server.URL, "METHOD": http.MethodPost, "CA_FILE": authority}
	if _, err := Run([]string{"--token", "none="}, func(name string) string { return env[name] }, io.Discard); err == nil {
		t.Error("the sender used an endpoint with a certificate that it cannot check")
	}
}
