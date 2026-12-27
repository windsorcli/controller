package receiver

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestReceiver(t *testing.T) {
	// The HMAC-SHA256 of the body "hello" with the key "key".
	const signature = "9307b3b915efb5171ff14d8cb55fbcc798c6c0ef1456d66ded1a6aa723a58b7b"
	c := fake.NewClientBuilder().Build()
	r := &Receiver{Client: c, Namespace: "ns", Key: []byte("key")}
	for _, value := range []string{"", signature, "sha256=" + signature, "sha256=" + strings.Repeat("0", 64)} {
		request := httptest.NewRequest(http.MethodPost, "/webhook", strings.NewReader("hello"))
		request.Header.Set("X-Signature", value)
		response := httptest.NewRecorder()
		r.ServeHTTP(response, request)
		if response.Code != http.StatusOK {
			t.Fatalf("status %d: %s", response.Code, response.Body)
		}
	}

	var stored corev1.ConfigMap
	if err := c.Get(t.Context(), client.ObjectKey{Namespace: "ns", Name: ConfigMap}, &stored); err != nil {
		t.Fatal(err)
	}
	var got []Request
	if err := json.Unmarshal([]byte(stored.Data["requests.json"]), &got); err != nil {
		t.Fatal(err)
	}
	var want []Request
	for _, signed := range []bool{false, true, true, false} {
		want = append(want, Request{Method: "POST", Path: "/webhook", Body: "hello", Signed: signed})
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Error(diff)
	}
}
