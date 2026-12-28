package kube

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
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

const (
	firstRetry = 200 * time.Millisecond
	// maxRetry limits the wait after an error. A handoff Secret that arrives after
	// its Context makes no event, so this is also how long it can go unseen.
	maxRetry = 30 * time.Second
	// watchInterval is how often a pass looks at a command that sends no event.
	watchInterval = time.Minute
	// conflictRetry is the wait after a write that lost against a newer one.
	conflictRetry = time.Second
)

// Reconciler moves the contexts of a namespace on. A cluster has one context
// that runs, so each event asks for one pass over everything, and the passes
// never overlap.
type Reconciler struct {
	client    client.Client
	namespace string
	engine    *engine.Engine
}

// NewReconciler returns the reconciler of one namespace. The client MUST read
// from the API server and not from a cache. An event only starts a pass, so an
// event that is old or missing cannot start a second Job.
func NewReconciler(c client.Client, namespace string, e *engine.Engine) *Reconciler {
	return &Reconciler{client: c, namespace: namespace, engine: e}
}

// SetupWithManager starts a pass for each change of a Context, a Run, an
// Approval, a Job, a pod, or an object of Flux. The manager's cache MUST have
// only the namespace of the reconciler. It keeps the metadata alone, because the
// reconciler reads the rest again.
func (r *Reconciler) SetupWithManager(m manager.Manager) error {
	pass := handler.EnqueueRequestsFromMapFunc(func(context.Context, client.Object) []reconcile.Request {
		return []reconcile.Request{{NamespacedName: client.ObjectKey{Namespace: r.namespace, Name: "contexts"}}}
	})
	b := builder.ControllerManagedBy(m).
		Named("contexts").
		WatchesMetadata(&v1alpha1.Context{}, pass).
		WatchesMetadata(&v1alpha1.Run{}, pass).
		WatchesMetadata(&v1alpha1.Approval{}, pass).
		WatchesMetadata(&batchv1.Job{}, pass).
		WatchesMetadata(&corev1.Pod{}, pass).
		WithOptions(controller.Options{
			MaxConcurrentReconciles: 1,
			RateLimiter:             workqueue.NewTypedItemExponentialFailureRateLimiter[reconcile.Request](firstRetry, maxRetry),
		})
	// The controller also runs in a cluster that has no Flux yet.
	for _, kind := range []schema.GroupVersionKind{kustomizationKind, ociRepositoryKind, gitRepositoryKind} {
		if _, err := m.GetRESTMapper().RESTMapping(kind.GroupKind(), kind.Version); meta.IsNoMatchError(err) {
			continue
		} else if err != nil {
			return fmt.Errorf("find the kind %s: %w", kind.Kind, err)
		}
		object := &metav1.PartialObjectMetadata{}
		object.SetGroupVersionKind(kind)
		b = b.WatchesMetadata(object, pass)
	}
	return b.Complete(r)
}

// Reconcile implements [reconcile.Reconciler]. It does one pass, whatever the
// request says.
func (r *Reconciler) Reconcile(ctx context.Context, _ reconcile.Request) (reconcile.Result, error) {
	result, err := r.pass(ctx)
	err = errors.Join(err, r.measure(ctx))
	if errors.Is(err, engine.ErrConflict) {
		return reconcile.Result{RequeueAfter: conflictRetry}, nil
	}
	return result, err
}

func (r *Reconciler) pass(ctx context.Context) (reconcile.Result, error) {
	var contexts v1alpha1.ContextList
	if err := r.client.List(ctx, &contexts, client.InNamespace(r.namespace)); err != nil {
		return reconcile.Result{}, storeError(err, "list the contexts")
	}
	var runs v1alpha1.RunList
	if err := r.client.List(ctx, &runs, client.InNamespace(r.namespace)); err != nil {
		return reconcile.Result{}, storeError(err, "list the runs")
	}

	winner := choose(contexts.Items, runs.Items)
	for i := range contexts.Items {
		if c := &contexts.Items[i]; c != winner {
			if err := r.setStatus(ctx, c, conflict(c, winner.Name)); err != nil {
				return reconcile.Result{}, err
			}
		}
	}

	busy, err := r.otherApply(ctx, winner, runs.Items)
	if err != nil {
		return reconcile.Result{}, err
	}
	if winner == nil || busy {
		return wait(engine.Result{}, busy), nil
	}

	result, err := r.engine.Reconcile(ctx, winner.Name)
	next := wait(result, false)
	// A change of Flux in another namespace sends no event.
	if winner.Status.LastApplied != nil && (next.RequeueAfter == 0 || next.RequeueAfter > watchInterval) {
		next.RequeueAfter = watchInterval
	}
	return next, errors.Join(err, r.report(ctx, winner.Name, result, err))
}

func wait(result engine.Result, busy bool) reconcile.Result {
	if busy || result.Command != "" {
		return reconcile.Result{RequeueAfter: watchInterval}
	}
	return reconcile.Result{RequeueAfter: result.After}
}

// choose returns the one context that runs, or nil when there is none. An apply
// that began goes first, because it has to end before another context may start.
// The context that already has a run keeps the cluster, also when a second one
// has the same creation time. After that the oldest one wins.
func choose(contexts []v1alpha1.Context, runs []v1alpha1.Run) *v1alpha1.Context {
	if len(contexts) == 0 {
		return nil
	}
	rank := func(c *v1alpha1.Context) int {
		switch {
		case slices.ContainsFunc(runs, func(run v1alpha1.Run) bool {
			return run.Spec.ContextRef.Name == c.Name && applying(&run)
		}):
			return 0
		case c.Status.CurrentRun != "":
			return 1
		}
		return 2
	}
	winner := &contexts[0]
	for i := range contexts[1:] {
		c := &contexts[i+1]
		if cmp.Or(
			cmp.Compare(rank(c), rank(winner)),
			c.CreationTimestamp.Compare(winner.CreationTimestamp.Time),
			cmp.Compare(c.Name, winner.Name),
		) < 0 {
			winner = c
		}
	}
	return winner
}

func applying(run *v1alpha1.Run) bool {
	return engine.Phase(run.Status.Phase) == engine.PhaseApplying
}

// otherApply is true while something that does not belong to the winner can still
// change the cluster: the apply of a context that somebody deleted, or an apply
// pod whose run is gone.
func (r *Reconciler) otherApply(ctx context.Context, winner *v1alpha1.Context, runs []v1alpha1.Run) (bool, error) {
	own := map[string]bool{}
	left := map[string]bool{}
	for i := range runs {
		name := runs[i].Spec.ContextRef.Name
		switch {
		case winner != nil && name == winner.Name:
			own[runs[i].Name] = true
		case applying(&runs[i]):
			left[name] = true
		}
	}
	busy := false
	for name := range left {
		result, err := r.engine.Reconcile(ctx, name)
		if err != nil {
			return false, err
		}
		busy = busy || result.Command != ""
	}

	var pods corev1.PodList
	if err := r.client.List(ctx, &pods, client.InNamespace(r.namespace),
		client.MatchingLabels{stepLabel: string(engine.CommandApply)}); err != nil {
		return false, storeError(err, "list the pods")
	}
	for i := range pods.Items {
		if pod := pods.Items[i]; unfinished(pod) && !own[pod.Labels[runLabel]] {
			busy = true
		}
	}
	return busy, nil
}

// report writes in the status of the context what its current run says.
func (r *Reconciler) report(ctx context.Context, name string, result engine.Result, failure error) error {
	var c v1alpha1.Context
	err := storeError(r.client.Get(ctx, client.ObjectKey{Namespace: r.namespace, Name: name}, &c), "read the context %s", name)
	if errors.Is(err, engine.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	var run *v1alpha1.Run
	if c.Status.CurrentRun != "" {
		run = &v1alpha1.Run{}
		err := storeError(r.client.Get(ctx, client.ObjectKey{Namespace: r.namespace, Name: c.Status.CurrentRun}, run),
			"read the run %s", c.Status.CurrentRun)
		if errors.Is(err, engine.ErrNotFound) {
			run = nil
		} else if err != nil {
			return err
		}
	}
	status := summary(&c, run, result, failure)
	healthErr := r.health(ctx, &c, &status)
	return errors.Join(healthErr, r.setStatus(ctx, &c, status))
}

// setStatus stores the status when it differs from the one in c.
func (r *Reconciler) setStatus(ctx context.Context, c *v1alpha1.Context, status v1alpha1.ContextStatus) error {
	if equalStatus(c.Status, status) {
		return nil
	}
	after := c.DeepCopy()
	after.Status = status
	err := storeError(r.client.Status().Patch(ctx, after, lockedPatch(c)), "update the status of the context %s", c.Name)
	if errors.Is(err, engine.ErrNotFound) {
		return nil
	}
	return err
}
