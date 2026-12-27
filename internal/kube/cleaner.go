package kube

import (
	"context"
	"errors"
	"log/slog"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/workqueue"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/windsorcli/controller/api/v1alpha1"
	"github.com/windsorcli/controller/internal/engine"
)

// handoffSecrets selects the only Secrets that the cleaner sees.
var handoffSecrets = client.MatchingLabels{handoffLabel: "true"}

// Cleaner deletes the handoff Secrets that nothing uses. A Secret is in use when
// a Context names it, when a Run that is not finished names it, and when the
// current Run or the last applied Run of a Context names it. windsor makes a
// Secret before the Context that names it, so a Secret also stays until it has
// an age.
type Cleaner struct {
	client    client.Client
	namespace string
	age       time.Duration
	log       *slog.Logger
}

// NewCleaner returns the cleaner of one namespace. It deletes no Secret that is
// younger than age. The client MUST read from the API server and not from a
// cache, because a Context that is not in the cache yet can name the Secret.
func NewCleaner(c client.Client, namespace string, age time.Duration, log *slog.Logger) *Cleaner {
	return &Cleaner{client: c, namespace: namespace, age: age, log: log}
}

// SetupWithManager starts a pass for each change of a Context, a Run, or a
// Secret. The manager's cache MUST have only the namespace of the cleaner, and
// only the Secrets with the handoff label.
func (c *Cleaner) SetupWithManager(m manager.Manager) error {
	pass := handler.EnqueueRequestsFromMapFunc(func(context.Context, client.Object) []reconcile.Request {
		return []reconcile.Request{{NamespacedName: client.ObjectKey{Namespace: c.namespace, Name: "handoff-secrets"}}}
	})
	return builder.ControllerManagedBy(m).
		Named("handoff-secrets").
		WatchesMetadata(&v1alpha1.Context{}, pass).
		WatchesMetadata(&v1alpha1.Run{}, pass).
		WatchesMetadata(&corev1.Secret{}, pass).
		WithOptions(controller.Options{
			MaxConcurrentReconciles: 1,
			RateLimiter:             workqueue.NewTypedItemExponentialFailureRateLimiter[reconcile.Request](firstRetry, maxRetry),
		}).
		Complete(c)
}

// Reconcile implements [reconcile.Reconciler]. It looks at every handoff Secret,
// whatever the request says, and asks for another pass when the next unused one
// has the age.
func (c *Cleaner) Reconcile(ctx context.Context, _ reconcile.Request) (reconcile.Result, error) {
	// The Secrets come first, so the lists below have each Context and each Run
	// that named one of them before this read.
	secrets := &metav1.PartialObjectMetadataList{}
	secrets.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("SecretList"))
	if err := c.client.List(ctx, secrets, client.InNamespace(c.namespace), handoffSecrets); err != nil {
		return reconcile.Result{}, storeError(err, "list the handoff Secrets")
	}
	if len(secrets.Items) == 0 {
		return reconcile.Result{}, nil
	}
	used, err := c.used(ctx)
	if err != nil {
		return reconcile.Result{}, err
	}

	var (
		next time.Duration
		errs []error
	)
	for i := range secrets.Items {
		secret := &secrets.Items[i]
		if used[secret.Name] || !secret.DeletionTimestamp.IsZero() {
			continue
		}
		left := c.age - time.Since(secret.CreationTimestamp.Time)
		if left <= 0 {
			err := c.remove(ctx, secret)
			if !errors.Is(err, engine.ErrConflict) {
				errs = append(errs, err)
				continue
			}
			left = conflictRetry
		}
		if next == 0 || left < next {
			next = left
		}
	}
	return reconcile.Result{RequeueAfter: next}, errors.Join(errs...)
}

// used returns the names of the Secrets that are in use. It reads the
// contexts before the runs, because a Context can name another Secret as soon as
// it has a run for this one.
func (c *Cleaner) used(ctx context.Context) (map[string]bool, error) {
	var contexts v1alpha1.ContextList
	if err := c.client.List(ctx, &contexts, client.InNamespace(c.namespace)); err != nil {
		return nil, storeError(err, "list the contexts")
	}
	var runs v1alpha1.RunList
	if err := c.client.List(ctx, &runs, client.InNamespace(c.namespace)); err != nil {
		return nil, storeError(err, "list the runs")
	}

	used, kept := map[string]bool{}, map[string]bool{}
	for _, item := range contexts.Items {
		if ref := item.Spec.SecretRef; ref != nil {
			used[ref.Name] = true
		}
		kept[item.Status.CurrentRun] = true
		if last := item.Status.LastApplied; last != nil {
			kept[last.Run] = true
		}
	}
	for _, run := range runs.Items {
		ref := run.Spec.Input.SecretRef
		if ref != nil && (kept[run.Name] || !engine.Phase(run.Status.Phase).Finished()) {
			used[ref.Name] = true
		}
	}
	return used, nil
}

// remove deletes the Secret that was read. Another Secret with the same name, and
// one that changed since then, stays.
func (c *Cleaner) remove(ctx context.Context, secret *metav1.PartialObjectMetadata) error {
	secret.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("Secret"))
	uid, version := secret.UID, secret.ResourceVersion
	err := c.client.Delete(ctx, secret, client.Preconditions{UID: &uid, ResourceVersion: &version})
	if client.IgnoreNotFound(err) != nil {
		return storeError(err, "delete the handoff Secret %s", secret.Name)
	}
	if err == nil {
		c.log.Info("deleted a handoff Secret that nothing uses", "secret", secret.Name)
	}
	return nil
}
