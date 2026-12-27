// Package receiver records HTTP requests in a ConfigMap.
package receiver

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// ConfigMap is the name of the object with the requests, in the key
// requests.json.
const ConfigMap = "alerts"

// Request is one request that the receiver accepted.
type Request struct {
	Method string `json:"method"`
	Path   string `json:"path"`
	Body   string `json:"body"`
	// Signed is true when a header has the HMAC-SHA256 of the body in
	// hexadecimal, with or without a prefix such as "sha256=".
	Signed bool `json:"signed"`
}

// Receiver is the HTTP handler.
type Receiver struct {
	Client    client.Client
	Namespace string
	Key       []byte

	mu       sync.Mutex
	requests []Request
}

func (r *Receiver) ServeHTTP(w http.ResponseWriter, request *http.Request) {
	body, err := io.ReadAll(http.MaxBytesReader(w, request.Body, 1<<20))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.requests = append(r.requests, Request{request.Method, request.URL.Path, string(body), r.signed(request.Header, body)})
	data, err := json.Marshal(r.requests)
	if err == nil {
		err = r.Client.Patch(request.Context(), &corev1.ConfigMap{
			TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"},
			ObjectMeta: metav1.ObjectMeta{Name: ConfigMap, Namespace: r.Namespace},
			Data:       map[string]string{"requests.json": string(data)},
		}, client.Apply, client.FieldOwner("alert-receiver"), client.ForceOwnership) //nolint:staticcheck // The typed apply needs a generated configuration type.
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	_, _ = io.WriteString(w, "ok")
}

func (r *Receiver) signed(header http.Header, body []byte) bool {
	mac := hmac.New(sha256.New, r.Key)
	_, _ = mac.Write(body)
	want := hex.EncodeToString(mac.Sum(nil))
	for _, values := range header {
		for _, value := range values {
			if value == want || strings.HasSuffix(value, "="+want) {
				return true
			}
		}
	}
	return false
}
