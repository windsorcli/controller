package sender

import (
	"io"
	"net/http"
	"net/http/httptest"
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
	env := map[string]string{"URL": server.URL + "/{run}/{step}", "METHOD": http.MethodPut}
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
