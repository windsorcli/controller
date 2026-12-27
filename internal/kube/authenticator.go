package kube

import (
	"context"
	"fmt"
	"slices"

	authenticationv1 "k8s.io/api/authentication/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/windsorcli/controller/api/v1alpha1"
	"github.com/windsorcli/controller/internal/engine"
)

// The API server adds these to the user of a token that is bound to a pod.
const (
	podNameExtra = "authentication.kubernetes.io/pod-name"
	podUIDExtra  = "authentication.kubernetes.io/pod-uid"
)

// Authenticator implements [exchange.Authenticator] with a TokenReview.
type Authenticator struct {
	client    client.Client
	namespace string
}

// NewAuthenticator returns an authenticator for the Jobs in the namespace. The
// client MUST read from the API server, because a cache can miss a pod that
// started a moment ago or still have one that is gone.
func NewAuthenticator(c client.Client, namespace string) *Authenticator {
	return &Authenticator{client: c, namespace: namespace}
}

// Authenticate implements [exchange.Authenticator]. The token has to be for the
// controller and bound to a pod that exists. The run and the step come from the
// Job that controls the pod, so the labels of a pod give it nothing. A pod that
// is stopping can still send its outcome.
func (a *Authenticator) Authenticate(ctx context.Context, token string) (engine.CommandRef, error) {
	review := &authenticationv1.TokenReview{
		Spec: authenticationv1.TokenReviewSpec{Token: token, Audiences: []string{TokenAudience}},
	}
	if err := a.client.Create(ctx, review); err != nil {
		// The API server can put the refused object in its error.
		return engine.CommandRef{}, fmt.Errorf("the TokenReview failed with the reason %q", apierrors.ReasonForError(err))
	}
	user := review.Status.User
	if !review.Status.Authenticated || !slices.Contains(review.Status.Audiences, TokenAudience) {
		return refuse("the API server does not accept the token for the audience %s", TokenAudience)
	}

	name, uid := extra(user, podNameExtra), extra(user, podUIDExtra)
	if name == "" || uid == "" {
		return refuse("the token of %s is not bound to a pod", user.Username)
	}
	var pod corev1.Pod
	if err := a.client.Get(ctx, client.ObjectKey{Namespace: a.namespace, Name: name}, &pod); err != nil {
		if apierrors.IsNotFound(err) {
			return refuse("the namespace %s has no pod %s", a.namespace, name)
		}
		return engine.CommandRef{}, storeError(err, "read the pod %s", name)
	}
	if string(pod.UID) != uid {
		return refuse("the token belongs to an earlier pod %s", name)
	}

	owner := metav1.GetControllerOf(&pod)
	if !isKind(owner, batchv1.SchemeGroupVersion.WithKind("Job")) {
		return refuse("the pod %s does not belong to a Job", name)
	}
	var job batchv1.Job
	if err := a.client.Get(ctx, client.ObjectKey{Namespace: a.namespace, Name: owner.Name}, &job); err != nil {
		if apierrors.IsNotFound(err) {
			return refuse("the Job %s of the pod %s is gone", owner.Name, name)
		}
		return engine.CommandRef{}, storeError(err, "read the Job %s", owner.Name)
	}
	if job.UID != owner.UID {
		return refuse("the pod %s belongs to an earlier Job %s", name, owner.Name)
	}
	account := fmt.Sprintf("system:serviceaccount:%s:%s", a.namespace, job.Spec.Template.Spec.ServiceAccountName)
	if user.Username != account {
		return refuse("the token is from %s, and the Job %s has the account %s", user.Username, job.Name, account)
	}

	run := metav1.GetControllerOf(&job)
	kind := engine.CommandKind(job.Labels[stepLabel])
	if !isKind(run, v1alpha1.GroupVersion.WithKind("Run")) || (kind != engine.CommandPlan && kind != engine.CommandApply) {
		return refuse("the Job %s does not belong to a run", job.Name)
	}
	return engine.CommandRef{Run: run.Name, Kind: kind, UID: string(job.UID)}, nil
}

func refuse(format string, args ...any) (engine.CommandRef, error) {
	return engine.CommandRef{}, fmt.Errorf("%s: %w", fmt.Sprintf(format, args...), engine.ErrRefused)
}

// extra returns the value of a field that has exactly one.
func extra(user authenticationv1.UserInfo, key string) string {
	if values := user.Extra[key]; len(values) == 1 {
		return values[0]
	}
	return ""
}

func isKind(owner *metav1.OwnerReference, kind schema.GroupVersionKind) bool {
	return owner != nil && schema.FromAPIVersionAndKind(owner.APIVersion, owner.Kind) == kind
}
