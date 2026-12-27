package kube

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/windsorcli/controller/api/v1alpha1"
	"github.com/windsorcli/controller/internal/engine"
)

const (
	reasonUnhealthy = "Unhealthy"
	// reasonDependencyNotReady is the reason Flux gives a Kustomization that
	// waits for the ones in its dependsOn.
	reasonDependencyNotReady = "DependencyNotReady"
	// maxNamed is how many objects the message of an unhealthy context names.
	maxNamed = 5
)

var (
	kustomizationKind = schema.GroupVersionKind{Group: "kustomize.toolkit.fluxcd.io", Version: "v1", Kind: "Kustomization"}
	ociRepositoryKind = schema.GroupVersionKind{Group: "source.toolkit.fluxcd.io", Version: "v1", Kind: "OCIRepository"}
	gitRepositoryKind = schema.GroupVersionKind{Group: "source.toolkit.fluxcd.io", Version: "v1", Kind: "GitRepository"}
)

type fluxObject struct {
	kind            schema.GroupVersionKind
	namespace, name string
}

// fluxObjects is the sources and the Kustomizations that an apply of the
// blueprint makes. namespace is the namespace of Flux.
func fluxObjects(b v1alpha1.Blueprint, namespace string) []fluxObject {
	var objects []fluxObject
	for _, s := range b.Sources {
		kind := gitRepositoryKind
		if strings.HasPrefix(s.URL, "oci://") {
			kind = ociRepositoryKind
		}
		objects = append(objects, fluxObject{kind, namespace, s.Name})
	}
	for _, k := range b.Kustomize {
		of := k.Namespace
		if of == "" {
			of = namespace
		}
		objects = append(objects, fluxObject{kustomizationKind, of, k.Name})
	}
	return objects
}

// health changes the condition Ready in status after what Flux says about the
// objects of the last applied run. It applies only while that condition is True
// or already Unhealthy, so it never hides what a run says. A missing object is
// not judged, and an object that Flux still reconciles or that waits for a
// dependency keeps the last verdict.
// The message has kinds, names, and reasons only, because a message of Flux can
// have a secret value in it.
func (r *Reconciler) health(ctx context.Context, c *v1alpha1.Context, status *v1alpha1.ContextStatus) error {
	ready := meta.FindStatusCondition(status.Conditions, v1alpha1.ConditionReady)
	if status.LastApplied == nil || ready == nil || ready.Status != metav1.ConditionTrue && ready.Reason != reasonUnhealthy {
		return nil
	}
	last := meta.FindStatusCondition(c.Status.Conditions, v1alpha1.ConditionReady)
	wasUnhealthy := last != nil && last.Reason == reasonUnhealthy

	unhealthy, pending, err := r.judge(ctx, c, status.LastApplied.Run)
	switch {
	case err != nil || len(unhealthy) == 0 && pending:
		if wasUnhealthy {
			*ready = *last
		}
	case len(unhealthy) > 0:
		ready.Status, ready.Reason = metav1.ConditionFalse, reasonUnhealthy
		ready.Message = fmt.Sprintf("run %s applied, and these objects are not ready: %s",
			status.LastApplied.Run, named(unhealthy))
	case ready.Reason == reasonUnhealthy:
		ready.Status, ready.Reason = metav1.ConditionTrue, engine.ReasonApplied
		ready.Message = fmt.Sprintf("run %s applied, and its objects are ready", status.LastApplied.Run)
	}
	// A status that did not change keeps its time, so that a pass with nothing
	// new writes nothing.
	if last != nil && last.Status == ready.Status {
		ready.LastTransitionTime = last.LastTransitionTime
	}
	return err
}

// judge returns a text for each object of the run that is not ready, and says if
// Flux has no verdict yet on another one.
func (r *Reconciler) judge(ctx context.Context, c *v1alpha1.Context, run string) (unhealthy []string, pending bool, err error) {
	blueprint := c.Spec.Blueprint
	var applied v1alpha1.Run
	switch err := storeError(r.client.Get(ctx, client.ObjectKey{Namespace: r.namespace, Name: run}, &applied), "read the run %s", run); {
	case err == nil:
		blueprint = applied.Spec.Input.Blueprint
	case !errors.Is(err, engine.ErrNotFound):
		return nil, false, err
	}
	for _, o := range fluxObjects(blueprint, r.namespace) {
		object := &unstructured.Unstructured{}
		object.SetGroupVersionKind(o.kind)
		err := r.client.Get(ctx, client.ObjectKey{Namespace: o.namespace, Name: o.name}, object)
		if meta.IsNoMatchError(err) {
			continue
		}
		err = storeError(err, "read the %s %s/%s", o.kind.Kind, o.namespace, o.name)
		if errors.Is(err, engine.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, false, err
		}
		switch status, reason := fluxReady(object); {
		case status == metav1.ConditionTrue:
		case status == metav1.ConditionFalse && reason != reasonDependencyNotReady:
			unhealthy = append(unhealthy, fmt.Sprintf("%s %s/%s (%s)", o.kind.Kind, o.namespace, o.name, reason))
		default:
			pending = true
		}
	}
	slices.Sort(unhealthy)
	return unhealthy, pending, nil
}

// fluxReady is the status and the reason of the condition Ready of an object.
func fluxReady(object *unstructured.Unstructured) (metav1.ConditionStatus, string) {
	conditions, _, _ := unstructured.NestedSlice(object.Object, "status", "conditions")
	for _, entry := range conditions {
		condition, ok := entry.(map[string]any)
		if !ok || condition["type"] != v1alpha1.ConditionReady {
			continue
		}
		status, _ := condition["status"].(string)
		reason, _ := condition["reason"].(string)
		return metav1.ConditionStatus(status), reason
	}
	return metav1.ConditionUnknown, ""
}

func named(objects []string) string {
	if more := len(objects) - maxNamed; more > 0 {
		return fmt.Sprintf("%s, and %d more", strings.Join(objects[:maxNamed], ", "), more)
	}
	return strings.Join(objects, ", ")
}
