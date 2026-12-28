package kube

import (
	"bytes"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/windsorcli/controller/api/v1alpha1"
)

var alertNow = time.Date(2027, 3, 2, 9, 0, 0, 0, time.UTC)

type receiver struct {
	mu     sync.Mutex
	status int
	got    []string
	server *httptest.Server
}

func newReceiver(t *testing.T) *receiver {
	t.Helper()
	r := &receiver{status: http.StatusOK}
	r.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		body, _ := io.ReadAll(q.Body)
		r.mu.Lock()
		defer r.mu.Unlock()
		r.got = append(r.got, q.URL.Path+" "+string(body))
		w.WriteHeader(r.status)
	}))
	t.Cleanup(r.server.Close)
	return r
}

// count is how many requests to the path had the text in their body.
func (r *receiver) count(path, text string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, request := range r.got {
		if strings.HasPrefix(request, path+" ") && strings.Contains(request, text) {
			n++
		}
	}
	return n
}

func alertSettings(r *receiver) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: "system-gitops", Name: "alerts"},
		Data: map[string][]byte{
			slackURLKey:   []byte(r.server.URL + "/slack/marked-path\n"),
			webhookURLKey: []byte(r.server.URL + "/webhook"),
			webhookKeyKey: []byte("marked-key"),
		},
	}
}

func alertRun(name, phase string, finished time.Time) *v1alpha1.Run {
	run := &v1alpha1.Run{
		ObjectMeta: metav1.ObjectMeta{Namespace: "system-gitops", Name: name},
		Spec:       v1alpha1.RunSpec{ContextRef: v1alpha1.ContextReference{Name: "smoke"}},
	}
	run.Status.Phase = v1alpha1.RunPhase(phase)
	run.Status.FinishedAt = &metav1.Time{Time: finished}
	run.Status.Conditions = []metav1.Condition{{
		Type: v1alpha1.ConditionReady, Status: metav1.ConditionFalse, Reason: "PlanFailed",
		Message: "marked-message", LastTransitionTime: metav1.Time{Time: finished},
	}}
	return run
}

func alertContext(reason string, since time.Time) *v1alpha1.Context {
	c := &v1alpha1.Context{ObjectMeta: metav1.ObjectMeta{Namespace: "system-gitops", Name: "smoke"}}
	c.Status.LastApplied = &v1alpha1.LastApplied{Run: "smoke-1"}
	c.Status.Conditions = []metav1.Condition{{
		Type: v1alpha1.ConditionReady, Status: metav1.ConditionFalse, Reason: reason,
		LastTransitionTime: metav1.Time{Time: since},
	}}
	return c
}

func alertClient(t *testing.T, objects ...client.Object) client.Client {
	t.Helper()
	scheme, err := NewScheme()
	if err != nil {
		t.Fatal(err)
	}
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
}

func testNotifier(c client.Client, log io.Writer) *Notifier {
	n := NewNotifier(c, "system-gitops", "alerts", slog.New(slog.NewTextHandler(log, nil)))
	n.now = func() time.Time { return alertNow }
	n.sender.Backoff = time.Millisecond
	return n
}

func pass(t *testing.T, n *Notifier) {
	t.Helper()
	if _, err := n.Reconcile(t.Context(), reconcile.Request{}); err != nil {
		t.Fatal(err)
	}
}

func TestNotifierSendsEachEventOnce(t *testing.T) {
	recent := alertNow.Add(-time.Minute)
	tests := []struct {
		name    string
		objects []client.Object
		want    int
		text    string
	}{
		{"a failed run", []client.Object{alertRun("smoke-1", "Failed", recent)}, 1, "failed"},
		{"a held run", []client.Object{alertRun("smoke-1", "Held", recent)}, 1, "held"},
		{"an old held run", []client.Object{alertRun("smoke-1", "Held", recent.Add(-48*time.Hour))}, 1, "held"},
		{"an unhealthy context", []client.Object{
			alertRun("smoke-1", "Applied", recent), alertContext(reasonUnhealthy, recent),
		}, 1, "unhealthy"},
		{"an unhealthy context whose run is gone", []client.Object{alertContext(reasonUnhealthy, recent)}, 1, "unhealthy"},
		{"a context that is not ready for another reason", []client.Object{alertContext("Suspended", recent)}, 0, ""},
		{"an old failure", []client.Object{alertRun("smoke-1", "Failed", recent.Add(-2*time.Hour))}, 0, ""},
		{"a run that applied", []client.Object{alertRun("smoke-1", "Applied", recent)}, 0, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newReceiver(t)
			n := testNotifier(alertClient(t, append(tt.objects, alertSettings(r))...), io.Discard)

			for range 5 {
				pass(t, n)
			}

			if got := r.count("/slack/marked-path", tt.text); got != tt.want {
				t.Errorf("Slack messages = %d, want %d: %q", got, tt.want, r.got)
			}
			if got := r.count("/webhook", "smoke-1"); got != tt.want {
				t.Errorf("webhook messages = %d, want %d: %q", got, tt.want, r.got)
			}
			if got := r.count("/slack/marked-path", "marked-message"); got != 0 {
				t.Errorf("a message of the run reached an alert: %q", r.got)
			}
		})
	}
}

func TestNotifierRecordOutlivesTheProcess(t *testing.T) {
	r := newReceiver(t)
	c := alertClient(t, alertSettings(r), alertRun("smoke-1", "Failed", alertNow),
		alertRun("smoke-2", "Held", alertNow))

	pass(t, testNotifier(c, io.Discard))
	pass(t, testNotifier(c, io.Discard))

	if got := r.count("/slack/marked-path", "smoke"); got != 2 {
		t.Errorf("messages = %d, want one for each run: %q", got, r.got)
	}
}

func TestNotifierSendsAgainWhenAContextBecomesUnhealthyAgain(t *testing.T) {
	r := newReceiver(t)
	c := alertClient(t, alertSettings(r), alertRun("smoke-1", "Applied", alertNow),
		alertContext(reasonUnhealthy, alertNow))
	n := testNotifier(c, io.Discard)
	pass(t, n)

	var smoke v1alpha1.Context
	if err := c.Get(t.Context(), client.ObjectKey{Namespace: "system-gitops", Name: "smoke"}, &smoke); err != nil {
		t.Fatal(err)
	}
	smoke.Status.Conditions[0].LastTransitionTime = metav1.Time{Time: alertNow.Add(time.Minute)}
	if err := c.Update(t.Context(), &smoke); err != nil {
		t.Fatal(err)
	}
	pass(t, n)
	pass(t, n)

	if got := r.count("/slack/marked-path", "unhealthy"); got != 2 {
		t.Errorf("messages = %d, want 2: %q", got, r.got)
	}
}

func TestNotifierGivesUpOnAReceiverThatFails(t *testing.T) {
	r := newReceiver(t)
	r.status = http.StatusServiceUnavailable
	var log bytes.Buffer
	n := testNotifier(alertClient(t, alertSettings(r), alertRun("smoke-1", "Failed", alertNow)), &log)
	now := alertNow
	n.now = func() time.Time { return now }

	pass(t, n)
	pass(t, n)
	if got := r.count("/slack/marked-path", "smoke-1"); got != 3 {
		t.Errorf("attempts before the wait ends = %d, want 3", got)
	}
	for _, wait := range append(redeliveryWaits, time.Minute) {
		now = now.Add(wait)
		pass(t, n)
	}

	if got := r.count("/slack/marked-path", "smoke-1"); got != 12 {
		t.Errorf("attempts = %d, want 12", got)
	}
	if got := log.String(); !strings.Contains(got, "is dropped") ||
		slices.ContainsFunc([]string{"marked-path", "marked-key", r.server.URL}, func(secret string) bool {
			return strings.Contains(got, secret)
		}) {
		t.Errorf("log = %q", got)
	}
}

func TestNotifierSendsAgainAfterAShortOutage(t *testing.T) {
	r := newReceiver(t)
	r.status = http.StatusTooManyRequests
	n := testNotifier(alertClient(t, alertSettings(r), alertRun("smoke-1", "Held", alertNow)), io.Discard)
	now := alertNow
	n.now = func() time.Time { return now }

	result, err := n.Reconcile(t.Context(), reconcile.Request{})
	if err != nil || result.RequeueAfter != redeliveryWaits[0] {
		t.Fatalf("result = %v, error %v", result, err)
	}
	r.status = http.StatusOK
	now = now.Add(result.RequeueAfter)
	pass(t, n)
	pass(t, n)

	if got := r.count("/slack/marked-path", "smoke-1"); got != 4 {
		t.Errorf("requests = %d, want 3 that failed and 1 that arrived", got)
	}
}

func TestNotifierSendsOneAlertForRetries(t *testing.T) {
	r := newReceiver(t)
	retry := func(name, of string) *v1alpha1.Run {
		run := alertRun(name, "Failed", alertNow)
		run.Spec.RetryOf = of
		return run
	}
	c := alertClient(t, alertSettings(r), alertRun("smoke-1", "Failed", alertNow), retry("smoke-2", "smoke-1"))
	pass(t, testNotifier(c, io.Discard))

	if err := c.Create(t.Context(), retry("smoke-3", "smoke-2")); err != nil {
		t.Fatal(err)
	}
	pass(t, testNotifier(c, io.Discard))

	if got := r.count("/slack/marked-path", "smoke"); got != 1 {
		t.Errorf("messages = %d, want 1: %q", got, r.got)
	}
}

func TestNotifierWithNoSettings(t *testing.T) {
	c := alertClient(t, alertRun("smoke-1", "Failed", alertNow))

	pass(t, testNotifier(c, io.Discard))

	var run v1alpha1.Run
	if err := c.Get(t.Context(), client.ObjectKey{Namespace: "system-gitops", Name: "smoke-1"}, &run); err != nil {
		t.Fatal(err)
	}
	if len(run.Annotations) != 0 {
		t.Errorf("annotations = %v, want none, so that a Secret made later gets the alert", run.Annotations)
	}
}
