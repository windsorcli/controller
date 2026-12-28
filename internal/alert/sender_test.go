package alert_test

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/windsorcli/controller/internal/alert"
)

var failed = alert.Alert{
	Kind: alert.RunFailed, Context: "smoke", Run: "smoke-1", Reason: "PlanFailed",
	Time: time.Date(2027, 3, 2, 9, 0, 0, 0, time.UTC),
}

var fast = alert.Sender{Timeout: 200 * time.Millisecond, Backoff: time.Millisecond}

func destinations(t *testing.T, s alert.Settings) []alert.Destination {
	t.Helper()
	d, err := s.Destinations()
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestSendBodies(t *testing.T) {
	var body []byte
	var signature string
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		body, _ = io.ReadAll(r.Body)
		signature = r.Header.Get(alert.SignatureHeader)
	}))
	defer server.Close()

	t.Run("Slack gets a text that has the run", func(t *testing.T) {
		if err := fast.Send(t.Context(), destinations(t, alert.Settings{SlackURL: server.URL})[0], failed); err != nil {
			t.Fatal(err)
		}
		var message struct{ Text string }
		if err := json.Unmarshal(body, &message); err != nil || !strings.Contains(message.Text, "smoke-1") {
			t.Errorf("body = %s, error %v", body, err)
		}
		if signature != "" {
			t.Errorf("Slack got the signature %q", signature)
		}
	})

	t.Run("a webhook gets the alert with a signature of the body", func(t *testing.T) {
		settings := alert.Settings{WebhookURL: server.URL, WebhookKey: []byte("key")}
		if err := fast.Send(t.Context(), destinations(t, settings)[0], failed); err != nil {
			t.Fatal(err)
		}
		mac := hmac.New(sha256.New, []byte("key"))
		mac.Write(body)
		if want := "sha256=" + hex.EncodeToString(mac.Sum(nil)); signature != want {
			t.Errorf("signature = %q, want %q", signature, want)
		}
		var got alert.Alert
		if err := json.Unmarshal(body, &got); err != nil || got != failed {
			t.Errorf("body = %s, error %v", body, err)
		}
	})
}

func TestDestinations(t *testing.T) {
	if got := destinations(t, alert.Settings{}); len(got) != 0 {
		t.Errorf("with no settings, destinations = %v", got)
	}
	got, err := alert.Settings{SlackURL: "http://slack", WebhookURL: "http://hook"}.Destinations()
	if err == nil || len(got) != 1 || got[0].Name != "slack" {
		t.Errorf("a webhook with no key gave %v and the error %v, want Slack alone and an error", got, err)
	}
}

func TestSendAttempts(t *testing.T) {
	tests := []struct {
		name     string
		statuses []int
		attempts int32
		fails    bool
	}{
		{"a success", []int{200}, 1, false},
		{"an error that goes away", []int{500, 429, 204}, 3, false},
		{"an error that stays", []int{503, 503, 503, 200}, 3, true},
		{"a refusal", []int{403, 200}, 1, true},
		{"a redirect", []int{307, 200}, 1, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var seen atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Location", "/elsewhere")
				w.WriteHeader(tt.statuses[seen.Add(1)-1])
			}))
			defer server.Close()

			err := fast.Send(t.Context(), destinations(t, alert.Settings{SlackURL: server.URL})[0], failed)

			if (err != nil) != tt.fails || seen.Load() != tt.attempts {
				t.Errorf("error = %v after %d attempts, want failure %t after %d", err, seen.Load(), tt.fails, tt.attempts)
			}
		})
	}
}

func TestSendStopsAfterItsTimeout(t *testing.T) {
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	defer server.Close()
	defer close(release)

	start := time.Now()
	err := fast.Send(t.Context(), destinations(t, alert.Settings{SlackURL: server.URL + "/marked-path"})[0], failed)

	if err == nil || err.Error() != "the receiver did not answer in time" {
		t.Errorf("error = %v", err)
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("Send took %s", took)
	}
}

func TestSendKeepsTheURLOutOfErrors(t *testing.T) {
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	tests := map[string]struct {
		ctx context.Context
		url string
	}{
		"no listener":   {t.Context(), "http://127.0.0.1:1/marked-path"},
		"not a URL":     {t.Context(), "http://[marked-path"},
		"not HTTP":      {t.Context(), "file:///marked-path"},
		"a stopped one": {cancelled, "http://127.0.0.1:1/marked-path"},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			err := fast.Send(tt.ctx, destinations(t, alert.Settings{SlackURL: tt.url})[0], failed)

			if err == nil || strings.Contains(err.Error(), "marked-path") {
				t.Errorf("error = %v", err)
			}
		})
	}
}
