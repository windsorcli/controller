package kube_test

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/windsorcli/controller/internal/engine"
	"github.com/windsorcli/controller/internal/engine/enginetest"
	"github.com/windsorcli/controller/internal/kube"
)

func jobOptions() kube.JobOptions {
	return kube.JobOptions{
		Image:               "runner:test",
		Endpoint:            "https://windsor-controller.test.svc",
		CAConfigMap:         "windsor-controller-ca",
		PlanServiceAccount:  "windsor-plan",
		ApplyServiceAccount: "windsor-apply",
		PlanTimeout:         10 * time.Minute,
		ApplyTimeout:        time.Hour,
		StopTimeout:         time.Minute,
		Memory:              resource.MustParse("1Gi"),
		PollInterval:        20 * time.Millisecond,
	}
}

func TestRunner(t *testing.T) {
	enginetest.TestRunner(t, func(t *testing.T, exchange engine.Exchange) enginetest.RunnerAdapter {
		namespace := newNamespace(t)
		n := startNode(t, namespace, exchange)
		store := kube.NewStore(openClient(t), namespace)
		return enginetest.RunnerAdapter{
			Open: func() engine.Runner { return kube.NewRunner(openClient(t), namespace, jobOptions()) },
			Prepare: func(_ context.Context, c engine.Command, b enginetest.Behavior) error {
				n.behave(c.Name, b)
				if _, err := store.Run(t.Context(), c.Run); errors.Is(err, engine.ErrNotFound) {
					createRun(t, store, c.Run)
				}
				return nil
			},
		}
	})
}

// jobFixture has the Job of the command prod-1-apply, which nothing runs.
type jobFixture struct {
	*testing.T
	namespace string
	runner    *kube.Runner
	job       batchv1.Job
}

func newJob(t *testing.T) *jobFixture {
	t.Helper()
	f := &jobFixture{T: t, namespace: newNamespace(t)}
	c := openClient(t)
	createRun(t, kube.NewStore(c, f.namespace), "prod-1")
	f.runner = kube.NewRunner(c, f.namespace, jobOptions())
	command := engine.Command{Name: "prod-1-apply", Run: "prod-1", Kind: engine.CommandApply}
	uid, err := f.runner.Start(t.Context(), command)
	if err != nil {
		t.Fatal(err)
	}
	f.must(k8s.Get(t.Context(), client.ObjectKey{Namespace: f.namespace, Name: command.Name}, &f.job))
	if uid != string(f.job.UID) {
		t.Errorf("Start returns the UID %s, want %s", uid, f.job.UID)
	}
	return f
}

func (f *jobFixture) must(err error) {
	f.Helper()
	if err != nil {
		f.Fatal(err)
	}
}

// pod creates the pod of the Job with a status.
func (f *jobFixture) pod(status corev1.PodStatus) *corev1.Pod {
	f.Helper()
	pod := &corev1.Pod{ObjectMeta: *f.job.Spec.Template.ObjectMeta.DeepCopy(), Spec: *f.job.Spec.Template.Spec.DeepCopy()}
	pod.Namespace, pod.Name, pod.Spec.NodeName = f.namespace, f.job.Name+"-abcde", "node"
	pod.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(&f.job, batchv1.SchemeGroupVersion.WithKind("Job"))}
	f.must(k8s.Create(f.Context(), pod))
	before := pod.DeepCopy()
	pod.Status = status
	f.must(k8s.Status().Patch(f.Context(), pod, client.MergeFrom(before)))
	return pod
}

func (f *jobFixture) fail(reason string) {
	f.Helper()
	before := f.job.DeepCopy()
	now := metav1.Now()
	f.job.Status.StartTime = &now
	for _, kind := range []batchv1.JobConditionType{batchv1.JobFailureTarget, batchv1.JobFailed} {
		f.job.Status.Conditions = append(f.job.Status.Conditions, batchv1.JobCondition{
			Type: kind, Status: corev1.ConditionTrue, Reason: reason, LastTransitionTime: now,
		})
	}
	f.must(k8s.Status().Patch(f.Context(), &f.job, client.MergeFrom(before)))
}

func (f *jobFixture) want(state engine.State, message string) {
	f.Helper()
	got, err := f.runner.Status(f.Context(), f.job.Name)
	f.must(err)
	if want := (engine.Status{UID: string(f.job.UID), State: state, Message: message}); got != want {
		f.Errorf("the status is %+v, want %+v", got, want)
	}
}

func exited(code int32, reason string) corev1.PodStatus {
	return corev1.PodStatus{Phase: corev1.PodFailed, ContainerStatuses: []corev1.ContainerStatus{{
		Name:  "windsor",
		State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: code, Reason: reason}},
	}}}
}

func TestStatusOfFailedJob(t *testing.T) {
	disrupted := exited(143, "Error")
	disrupted.Conditions = []corev1.PodCondition{{Type: corev1.DisruptionTarget, Status: corev1.ConditionTrue}}
	for _, test := range []struct {
		name    string
		pod     *corev1.PodStatus
		job     string
		state   engine.State
		message string
	}{
		{"memory limit", ptr(exited(137, "OOMKilled")), "BackoffLimitExceeded", engine.StateExited, "it reached its memory limit (exit code 137)"},
		{"killed", ptr(exited(137, "Error")), "BackoffLimitExceeded", engine.StateExited, "it was killed, which can be for its memory limit (exit code 137)"},
		{"time limit of the Job", ptr(exited(143, "Error")), batchv1.JobReasonDeadlineExceeded, engine.StateExited, "it reached its time limit"},
		{"time limit of the pod", &corev1.PodStatus{Phase: corev1.PodFailed, Reason: "DeadlineExceeded"}, "BackoffLimitExceeded", engine.StateExited, "it reached its time limit"},
		{"no outcome", ptr(exited(4, "Error")), "BackoffLimitExceeded", engine.StateExited, "the runner ended with the exit code 4"},
		{"failed command", ptr(exited(1, "Error")), "BackoffLimitExceeded", engine.StateExited, "the runner ended with the exit code 1"},
		{"no input", ptr(exited(3, "Error")), "BackoffLimitExceeded", engine.StateLost, "the runner ended with the exit code 3"},
		{"outcome not accepted", ptr(exited(5, "Error")), "BackoffLimitExceeded", engine.StateLost, "the runner ended with the exit code 5"},
		{"disruption", &disrupted, "BackoffLimitExceeded", engine.StateLost, "the cluster removed its pod"},
		{"no container", &corev1.PodStatus{Phase: corev1.PodFailed}, "BackoffLimitExceeded", engine.StateLost, "its container did not start"},
		{"no pod", nil, "BackoffLimitExceeded", engine.StateLost, "its pod is gone"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			f := newJob(t)
			if test.pod != nil {
				f.pod(*test.pod)
			}
			f.want(engine.StateRunning, "")
			f.fail(test.job)
			f.want(test.state, test.message)
		})
	}
}

// TestPodRunsWithoutItsJob wants a command to run as long as its pod does,
// because the pod can change the cluster after somebody deleted the Job.
func TestPodRunsWithoutItsJob(t *testing.T) {
	f := newJob(t)
	pod := f.pod(corev1.PodStatus{Phase: corev1.PodRunning})
	f.must(k8s.Delete(t.Context(), &f.job, client.PropagationPolicy(metav1.DeletePropagationBackground)))
	f.want(engine.StateRunning, "")
	f.must(k8s.Delete(t.Context(), pod, client.GracePeriodSeconds(0)))
	if _, err := f.runner.Status(t.Context(), f.job.Name); !errors.Is(err, engine.ErrNotFound) {
		t.Errorf("Status returns %v, want %v", err, engine.ErrNotFound)
	}
}

// TestJob checks the fields that keep a Job from making a second pod, and the
// ones that keep the credentials of the controller away from windsor.
func TestJob(t *testing.T) {
	f := newJob(t)
	spec, pod := f.job.Spec, f.job.Spec.Template.Spec
	if *spec.BackoffLimit != 0 || *spec.Parallelism != 1 || *spec.Completions != 1 ||
		pod.RestartPolicy != corev1.RestartPolicyNever || *spec.PodReplacementPolicy != batchv1.Failed {
		t.Errorf("the Job can make a second pod: %+v", spec)
	}
	if spec.TTLSecondsAfterFinished != nil {
		t.Error("the Job deletes itself, and its name can start again")
	}
	if *spec.ActiveDeadlineSeconds != 3600 || *pod.ActiveDeadlineSeconds <= 3600 {
		t.Errorf("the limits are %d and %d seconds", *spec.ActiveDeadlineSeconds, *pod.ActiveDeadlineSeconds)
	}
	if pod.ServiceAccountName != "windsor-apply" {
		t.Errorf("the service account is %s", pod.ServiceAccountName)
	}
	if want := "--plan-service-account=" + f.namespace + "/windsor-plan"; !slices.Contains(pod.Containers[0].Args, want) {
		t.Errorf("the arguments of the apply Job are %s, want %s", pod.Containers[0].Args, want)
	}
	if !metav1.IsControlledBy(&f.job, &metav1.ObjectMeta{UID: runUID(t, f.namespace, "prod-1")}) {
		t.Errorf("the owner of the Job is %v, want its run", f.job.OwnerReferences)
	}
	token := pod.Volumes[1].Projected.Sources[0].ServiceAccountToken
	if token.Audience != kube.TokenAudience || token.Path != "token" {
		t.Errorf("the token is %+v", token)
	}
	if len(pod.Containers) != 1 || len(pod.InitContainers) != 0 {
		t.Errorf("the pod has %d containers and %d init containers, want 1 and 0", len(pod.Containers), len(pod.InitContainers))
	}
}

func TestStartRefusesJobOfAnotherRun(t *testing.T) {
	f := newJob(t)
	createRun(t, kube.NewStore(openClient(t), f.namespace), "prod-2")
	if _, err := f.runner.Start(t.Context(), engine.Command{Name: f.job.Name, Run: "prod-2", Kind: engine.CommandApply}); err == nil {
		t.Error("Start returns a Job that belongs to another run")
	}
	if _, err := f.runner.Start(t.Context(), engine.Command{Name: "prod-3-plan", Run: "prod-3", Kind: engine.CommandPlan}); !errors.Is(err, engine.ErrNotFound) {
		t.Errorf("Start for a run that does not exist returns %v, want %v", err, engine.ErrNotFound)
	}
	var job batchv1.Job
	if err := k8s.Get(t.Context(), client.ObjectKey{Namespace: f.namespace, Name: "prod-3-plan"}, &job); !apierrors.IsNotFound(err) {
		t.Errorf("the Job of a run that does not exist: %v", err)
	}
}

func ptr[T any](v T) *T { return &v }
