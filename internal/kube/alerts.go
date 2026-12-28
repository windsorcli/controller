package kube

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/windsorcli/controller/api/v1alpha1"
	"github.com/windsorcli/controller/internal/alert"
	"github.com/windsorcli/controller/internal/engine"
)

const (
	// The keys of the Secret with the settings of the alerts.
	slackURLKey   = "slack-url"
	webhookURLKey = "webhook-url"
	webhookKeyKey = "webhook-key"

	// alertedPrefix starts the annotations of a Run that record what was sent.
	alertedPrefix = "windsorcli.dev/alerted-"
	// failedAlertWindow is how old a failed run can be and still send an alert.
	// A failed run stays in the cluster, so without a limit the first Secret of
	// a cluster would send one alert for each old failure.
	failedAlertWindow = time.Hour
)

// redeliveryWaits are the waits before the later passes that send an alert
// which failed. They end inside failedAlertWindow.
var redeliveryWaits = []time.Duration{time.Minute, 5 * time.Minute, 15 * time.Minute}

// Notifier sends the alerts of a namespace. It runs apart from the reconciler,
// so that a receiver that is slow or down holds up no run.
//
// It looks at what the objects say now and not at changes, so a controller that
// restarts sends what it missed. It records each alert in an annotation of the
// run after it sends it, so a controller that stops in between sends it once
// more. A run that fails and the runs that retry it send one alert between them.
type Notifier struct {
	client    client.Client
	namespace string
	secret    string
	sender    alert.Sender
	log       *slog.Logger
	now       func() time.Time

	mu sync.Mutex
	// sent has what this process sent, for a record that could not be written.
	sent map[string]bool
	// failed has the alerts that wait for another pass.
	failed map[string]delivery
}

// delivery is what is left of the passes for one alert.
type delivery struct {
	passes int
	next   time.Time
}

// NewNotifier returns the notifier of one namespace. secret names the Secret
// there with the settings; an empty name turns alerts off. The client MUST read
// from the API server and not from a cache.
func NewNotifier(c client.Client, namespace, secret string, log *slog.Logger) *Notifier {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Notifier{client: c, namespace: namespace, secret: secret, log: log, now: time.Now,
		sent: map[string]bool{}, failed: map[string]delivery{}}
}

// SetupWithManager starts a pass for each change of a Context or a Run.
func (n *Notifier) SetupWithManager(m manager.Manager) error {
	if n.secret == "" {
		return nil
	}
	pass := handler.EnqueueRequestsFromMapFunc(func(context.Context, client.Object) []reconcile.Request {
		return []reconcile.Request{{NamespacedName: client.ObjectKey{Namespace: n.namespace, Name: "alerts"}}}
	})
	return builder.ControllerManagedBy(m).
		Named("alerts").
		WatchesMetadata(&v1alpha1.Context{}, pass).
		WatchesMetadata(&v1alpha1.Run{}, pass).
		WithOptions(controller.Options{MaxConcurrentReconciles: 1}).
		Complete(n)
}

// due is an alert and the run that records it. The run is nil when it is gone.
type due struct {
	alert alert.Alert
	run   *v1alpha1.Run
	// retried are the runs that run retries, the latest first.
	retried []*v1alpha1.Run
}

// Reconcile implements [reconcile.Reconciler]. It sends each alert that is due,
// whatever the request says.
func (n *Notifier) Reconcile(ctx context.Context, _ reconcile.Request) (reconcile.Result, error) {
	alerts, err := n.due(ctx)
	if err != nil || len(alerts) == 0 {
		return reconcile.Result{}, err
	}
	destinations, err := n.destinations(ctx)
	if err != nil {
		return reconcile.Result{}, err
	}
	var result reconcile.Result
	var errs []error
	for _, d := range destinations {
		for _, a := range alerts {
			wait, err := n.send(ctx, d, a)
			errs = append(errs, err)
			if wait > 0 && (result.RequeueAfter == 0 || wait < result.RequeueAfter) {
				result.RequeueAfter = wait
			}
		}
	}
	return result, errors.Join(errs...)
}

// due is what the runs and contexts say that an alert is for. A new kind of alert
// adds its case here and in the package alert.
func (n *Notifier) due(ctx context.Context) ([]due, error) {
	var runs v1alpha1.RunList
	if err := n.client.List(ctx, &runs, client.InNamespace(n.namespace)); err != nil {
		return nil, storeError(err, "list the runs")
	}
	var contexts v1alpha1.ContextList
	if err := n.client.List(ctx, &contexts, client.InNamespace(n.namespace)); err != nil {
		return nil, storeError(err, "list the contexts")
	}

	var found []due
	byName := map[string]*v1alpha1.Run{}
	for i := range runs.Items {
		byName[runs.Items[i].Name] = &runs.Items[i]
	}
	for i := range runs.Items {
		run := &runs.Items[i]
		ready := meta.FindStatusCondition(run.Status.Conditions, v1alpha1.ConditionReady)
		if ready == nil {
			continue
		}
		a := alert.Alert{Context: run.Spec.ContextRef.Name, Run: run.Name, Reason: ready.Reason}
		switch engine.Phase(run.Status.Phase) {
		case engine.PhaseFailed:
			finished := run.Status.FinishedAt
			if finished == nil || n.now().Sub(finished.Time) > failedAlertWindow {
				continue
			}
			a.Kind, a.Time = alert.RunFailed, finished.UTC()
		case engine.PhaseHeld:
			a.Kind, a.Time = alert.RunHeld, ready.LastTransitionTime.UTC()
		default:
			continue
		}
		found = append(found, due{alert: a, run: run})
	}
	for i := range found {
		if found[i].alert.Kind == alert.RunFailed {
			found[i].retried = retried(found[i].run, byName)
		}
	}
	for i := range contexts.Items {
		c := &contexts.Items[i]
		ready := meta.FindStatusCondition(c.Status.Conditions, v1alpha1.ConditionReady)
		if ready == nil || ready.Status != metav1.ConditionFalse || ready.Reason != reasonUnhealthy || c.Status.LastApplied == nil {
			continue
		}
		run := c.Status.LastApplied.Run
		found = append(found, due{
			alert: alert.Alert{
				Kind: alert.ContextUnhealthy, Context: c.Name, Run: run,
				Reason: reasonUnhealthy, Time: ready.LastTransitionTime.UTC(),
			},
			run: byName[run],
		})
	}
	return found, nil
}

// retried returns the runs that the run plans again, directly or through another
// run, the latest first.
func retried(run *v1alpha1.Run, byName map[string]*v1alpha1.Run) []*v1alpha1.Run {
	var earlier []*v1alpha1.Run
	for len(earlier) < len(byName) {
		previous, ok := byName[run.Spec.RetryOf]
		if !ok {
			break
		}
		earlier = append(earlier, previous)
		run = previous
	}
	return earlier
}

// destinations reads the settings for each pass, so that a new or a changed
// Secret needs no restart. A Secret that does not exist turns alerts off.
func (n *Notifier) destinations(ctx context.Context) ([]alert.Destination, error) {
	var secret corev1.Secret
	err := n.client.Get(ctx, client.ObjectKey{Namespace: n.namespace, Name: n.secret}, &secret)
	if err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	value := func(key string) string { return strings.TrimSpace(string(secret.Data[key])) }
	destinations, err := alert.Settings{
		SlackURL:   value(slackURLKey),
		WebhookURL: value(webhookURLKey),
		WebhookKey: secret.Data[webhookKeyKey],
	}.Destinations()
	if err != nil {
		n.log.Warn("alerts are not sent", "secret", n.secret, "error", err)
	}
	return destinations, nil
}

// send sends one alert to one destination, unless the record says that it, or an
// alert of a run that this one retries, was sent. An alert that fails gets more
// passes, and the wait before the next one is returned. After the last pass it
// is recorded too, so that a receiver that is down gets no endless requests.
func (n *Notifier) send(ctx context.Context, d alert.Destination, a due) (time.Duration, error) {
	annotation := alertedPrefix + d.Name + "-" + strings.ToLower(string(a.alert.Kind))
	// The time tells apart two times that a context became unhealthy.
	value := a.alert.Time.Format(time.RFC3339)
	if a.run != nil && a.run.Annotations[annotation] == value {
		return 0, nil
	}
	key := strings.Join([]string{a.alert.Run, annotation, value}, "/")
	recorded := false
	if len(a.retried) > 0 {
		key = a.retried[len(a.retried)-1].Name + "/" + annotation
	} else if a.alert.Kind == alert.RunFailed {
		key = a.alert.Run + "/" + annotation
	}
	for _, earlier := range a.retried {
		recorded = recorded || earlier.Annotations[annotation] != ""
	}

	if !recorded {
		if wait, err := n.deliver(ctx, d, a.alert, key); wait > 0 || err != nil {
			return wait, err
		}
	}
	if a.run == nil {
		return 0, nil
	}
	after := a.run.DeepCopy()
	if after.Annotations == nil {
		after.Annotations = map[string]string{}
	}
	after.Annotations[annotation] = value
	if err := n.client.Patch(ctx, after, client.MergeFrom(a.run)); err != nil {
		return 0, client.IgnoreNotFound(fmt.Errorf("record the alert of the run %s: %w", a.run.Name, err))
	}
	// The next patch of this run MUST start from this one.
	*a.run = *after
	return 0, nil
}

// deliver makes the pass that is due for the alert with the key. It returns no
// wait and no error when the alert needs no more passes.
func (n *Notifier) deliver(ctx context.Context, d alert.Destination, a alert.Alert, key string) (time.Duration, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.sent[key] {
		return 0, nil
	}
	last := n.failed[key]
	if wait := last.next.Sub(n.now()); wait > 0 {
		return wait, nil
	}
	if err := n.sender.Send(ctx, d, a); err != nil {
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		log := n.log.With("destination", d.Name, "kind", string(a.Kind), "context", a.Context, "run", a.Run, "error", err)
		if last.passes < len(redeliveryWaits) {
			wait := redeliveryWaits[last.passes]
			n.failed[key] = delivery{passes: last.passes + 1, next: n.now().Add(wait)}
			log.Info("an alert was not delivered and is sent again later", "wait", wait)
			return wait, nil
		}
		log.Warn("an alert was not delivered and is dropped")
	}
	delete(n.failed, key)
	n.sent[key] = true
	return 0, nil
}
