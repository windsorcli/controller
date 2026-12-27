package kube_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	authenticationv1 "k8s.io/api/authentication/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/windsorcli/controller/internal/engine"
	"github.com/windsorcli/controller/internal/kube"
)

var running = corev1.PodStatus{Phase: corev1.PodRunning}

// account creates a ServiceAccount.
func (f *jobFixture) account(name string) {
	f.Helper()
	f.must(k8s.Create(f.Context(), &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Namespace: f.namespace, Name: name}}))
}

// token returns a token of a ServiceAccount from the API server. It is bound to
// the pod when there is one.
func (f *jobFixture) token(account, audience string, pod *corev1.Pod) string {
	f.Helper()
	request := &authenticationv1.TokenRequest{Spec: authenticationv1.TokenRequestSpec{Audiences: []string{audience}}}
	if pod != nil {
		request.Spec.BoundObjectRef = &authenticationv1.BoundObjectReference{
			APIVersion: "v1", Kind: "Pod", Name: pod.Name, UID: pod.UID,
		}
	}
	owner := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Namespace: f.namespace, Name: account}}
	f.must(k8s.SubResource("token").Create(f.Context(), owner, request))
	return request.Status.Token
}

// bare creates a pod that no Job controls. It has the labels and the
// ServiceAccount of the pod of the Job.
func (f *jobFixture) bare(name, account string, owners ...metav1.OwnerReference) *corev1.Pod {
	f.Helper()
	pod := &corev1.Pod{ObjectMeta: *f.job.Spec.Template.ObjectMeta.DeepCopy(), Spec: *f.job.Spec.Template.Spec.DeepCopy()}
	pod.Namespace, pod.Name, pod.OwnerReferences = f.namespace, name, owners
	pod.Spec.ServiceAccountName, pod.Spec.NodeName = account, "node"
	f.must(k8s.Create(f.Context(), pod))
	return pod
}

// deleteNow removes the object at once. No garbage collector runs in these tests,
// so the objects that it owns stay.
func (f *jobFixture) deleteNow(o client.Object) {
	f.Helper()
	f.must(k8s.Delete(f.Context(), o, client.GracePeriodSeconds(0), client.PropagationPolicy(metav1.DeletePropagationBackground)))
}

func TestAuthenticate(t *testing.T) {
	t.Parallel()
	f := newJob(t)
	f.account("windsor-apply")
	pod := f.pod(running)
	authenticator := kube.NewAuthenticator(openClient(t), f.namespace)
	want := engine.CommandRef{Run: "prod-1", Kind: engine.CommandApply, UID: string(f.job.UID)}

	token := f.token("windsor-apply", kube.TokenAudience, pod)
	ref, err := authenticator.Authenticate(t.Context(), token)
	if err != nil || ref != want {
		t.Fatalf("Authenticate() = %+v, %v, want %+v", ref, err, want)
	}

	// A container sends its outcome after the pod got its signal to stop.
	f.must(k8s.Delete(t.Context(), pod))
	if ref, err = authenticator.Authenticate(t.Context(), token); err != nil || ref != want {
		t.Errorf("for a pod that stops, Authenticate() = %+v, %v, want %+v", ref, err, want)
	}
}

func TestAuthenticateRefuses(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		message string
		token   func(f *jobFixture) string
	}{
		{"a text that is no token", "does not accept the token", func(*jobFixture) string { return "nonsense" }},
		{"the audience of the API server", "does not accept the token", func(f *jobFixture) string {
			return f.token("windsor-apply", "https://kubernetes.default.svc", f.pod(running))
		}},
		{"a token without a pod", "is not bound to a pod", func(f *jobFixture) string {
			return f.token("windsor-apply", kube.TokenAudience, nil)
		}},
		{"a pod with the labels of the Job", "does not belong to a Job", func(f *jobFixture) string {
			return f.token("windsor-apply", kube.TokenAudience, f.bare("copy", "windsor-apply"))
		}},
		{"a pod that names the Job as an owner that does not control it", "does not belong to a Job", func(f *jobFixture) string {
			owner := *metav1.NewControllerRef(&f.job, batchv1.SchemeGroupVersion.WithKind("Job"))
			owner.Controller = nil
			return f.token("windsor-apply", kube.TokenAudience, f.bare("copy", "windsor-apply", owner))
		}},
		{"another ServiceAccount", "has the account", func(f *jobFixture) string {
			f.account("other")
			owner := *metav1.NewControllerRef(&f.job, batchv1.SchemeGroupVersion.WithKind("Job"))
			return f.token("other", kube.TokenAudience, f.bare("copy", "other", owner))
		}},
		{"a Job of nobody", "does not belong to a run", func(f *jobFixture) string {
			job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Namespace: f.namespace, Name: "own", Labels: f.job.Labels}}
			job.Spec.Template.Spec = *f.job.Spec.Template.Spec.DeepCopy()
			f.must(k8s.Create(f.Context(), job))
			owner := *metav1.NewControllerRef(job, batchv1.SchemeGroupVersion.WithKind("Job"))
			return f.token("windsor-apply", kube.TokenAudience, f.bare("own", "windsor-apply", owner))
		}},
		{"a pod that is gone", "", func(f *jobFixture) string {
			pod := f.pod(running)
			token := f.token("windsor-apply", kube.TokenAudience, pod)
			f.deleteNow(pod)
			return token
		}},
		{"a Job that is gone", "of the pod prod-1-apply-abcde is gone", func(f *jobFixture) string {
			token := f.token("windsor-apply", kube.TokenAudience, f.pod(running))
			f.deleteNow(&f.job)
			return token
		}},
		{"a new Job with the same name", "belongs to an earlier Job", func(f *jobFixture) string {
			token := f.token("windsor-apply", kube.TokenAudience, f.pod(running))
			f.deleteNow(&f.job)
			_, err := f.runner.Start(f.Context(), engine.Command{Name: f.job.Name, Run: "prod-1", Kind: engine.CommandApply})
			f.must(err)
			return token
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newJob(t)
			f.account("windsor-apply")
			token := tt.token(f)

			ref, err := kube.NewAuthenticator(openClient(t), f.namespace).Authenticate(t.Context(), token)

			if !errors.Is(err, engine.ErrRefused) || !strings.Contains(err.Error(), tt.message) {
				t.Errorf("Authenticate() = %v, want a refusal with %q", err, tt.message)
			}
			if ref != (engine.CommandRef{}) {
				t.Errorf("a refused token gives the command %+v", ref)
			}
		})
	}
}

// A runner stops when the controller refuses its token, so a failure of the API
// server must not look like a refusal.
func TestAuthenticateWithoutAPIServer(t *testing.T) {
	t.Parallel()
	config := rest.CopyConfig(restConfig)
	config.Host = "https://127.0.0.1:1"
	scheme, err := kube.NewScheme()
	if err != nil {
		t.Fatal(err)
	}
	mapper := k8s.RESTMapper()
	c, err := client.New(config, client.Options{Scheme: scheme, Mapper: mapper})
	if err != nil {
		t.Fatal(err)
	}

	_, err = kube.NewAuthenticator(c, "test").Authenticate(context.WithoutCancel(t.Context()), "the-token")

	if err == nil || errors.Is(err, engine.ErrRefused) {
		t.Errorf("Authenticate() = %v, want an error that is no refusal", err)
	}
	if err != nil && strings.Contains(err.Error(), "the-token") {
		t.Errorf("the error has the token: %v", err)
	}
}
