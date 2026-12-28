package kube_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/windsorcli/controller/internal/engine"
	"github.com/windsorcli/controller/internal/engine/enginetest"
	"github.com/windsorcli/controller/internal/kube"
	"github.com/windsorcli/controller/internal/runner"
	"github.com/windsorcli/controller/internal/runner/runnertest"
)

// behaviorVariable makes the test program act as the runner program, or as the
// windsor that the runner starts.
const behaviorVariable = "KUBE_TEST_BEHAVIOR"

// actAsProgram runs one of the two programs and reports whether it did.
func actAsProgram() (int, bool) {
	data := os.Getenv(behaviorVariable)
	switch {
	case data == "":
		return 0, false
	case len(os.Args) > 2 && os.Args[2] == "kustomize":
		return windsor(data), true
	default:
		return runner.Main(os.Args[1:], os.Stdout, os.Stderr, kube.PlanSecrets), true
	}
}

func windsor(data string) int {
	stopped := make(chan os.Signal, 1)
	signal.Notify(stopped, syscall.SIGTERM)
	var b enginetest.Behavior
	if err := json.Unmarshal([]byte(data), &b); err != nil {
		return 100
	}
	if b.Hold {
		<-stopped
		return 143
	}
	if b.Outcome != nil {
		path := os.Args[slices.Index(os.Args, "--outcome")+1]
		if err := os.WriteFile(path, b.Outcome, 0o600); err != nil { //nolint:gosec // The runner gives the path.
			return 101
		}
	}
	return b.ExitCode
}

// node stands in for the Job controller and the kubelet of a cluster, which the
// API server of these tests does not have. It runs the container of a pod as a
// local process.
type node struct {
	t         *testing.T
	namespace string
	endpoint  *runnertest.Endpoint
	dir       string

	mu        sync.Mutex
	behaviors map[string]enginetest.Behavior
	processes map[string]*process
	pods      int
}

type process struct {
	cmd   *exec.Cmd
	ended chan struct{}
}

func startNode(t *testing.T, namespace string, exchange engine.Exchange) *node {
	t.Helper()
	n := &node{
		t: t, namespace: namespace, endpoint: runnertest.NewEndpoint(t, exchange), dir: t.TempDir(),
		behaviors: map[string]enginetest.Behavior{}, processes: map[string]*process{},
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		for ctx.Err() == nil {
			if err := n.sync(ctx); err != nil && ctx.Err() == nil && !apierrors.IsConflict(err) && !apierrors.IsNotFound(err) {
				t.Errorf("the node: %v", err)
				return
			}
			select {
			case <-ctx.Done():
			case <-time.After(20 * time.Millisecond):
			}
		}
	}()
	t.Cleanup(func() {
		cancel()
		<-done
		for _, p := range n.processes {
			_ = p.cmd.Process.Kill()
			<-p.ended
		}
	})
	return n
}

// behave sets what a command does. name is the name of the command or a pattern of
// [path.Match], and a name goes before a pattern.
func (n *node) behave(name string, b enginetest.Behavior) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.behaviors[name] = b
}

func (n *node) sync(ctx context.Context) error {
	var jobs batchv1.JobList
	if err := k8s.List(ctx, &jobs, client.InNamespace(n.namespace)); err != nil {
		return err
	}
	var pods corev1.PodList
	if err := k8s.List(ctx, &pods, client.InNamespace(n.namespace)); err != nil {
		return err
	}
	for i := range pods.Items {
		if err := n.syncPod(ctx, &pods.Items[i]); err != nil {
			return err
		}
	}
	for i := range jobs.Items {
		if err := n.syncJob(ctx, &jobs.Items[i], pods.Items); err != nil {
			return err
		}
	}
	return nil
}

// syncJob does what the Job controller does for a Job with one pod and no retry.
func (n *node) syncJob(ctx context.Context, job *batchv1.Job, all []corev1.Pod) error {
	for _, c := range job.Status.Conditions {
		if (c.Type == batchv1.JobComplete || c.Type == batchv1.JobFailed) && c.Status == corev1.ConditionTrue {
			return nil
		}
	}
	var pod *corev1.Pod
	for i := range all {
		if metav1.IsControlledBy(&all[i], job) {
			pod = &all[i]
		}
	}
	suspended := job.Spec.Suspend != nil && *job.Spec.Suspend
	before := job.DeepCopy()
	now := metav1.Now()
	condition := func(kind batchv1.JobConditionType, reason string) {
		job.Status.Conditions = append(job.Status.Conditions, batchv1.JobCondition{
			Type: kind, Status: corev1.ConditionTrue, Reason: reason, LastTransitionTime: now, LastProbeTime: now,
		})
	}
	switch {
	case pod != nil && pod.Status.Phase == corev1.PodSucceeded:
		job.Status.Succeeded, job.Status.CompletionTime = 1, &now
		condition(batchv1.JobSuccessCriteriaMet, batchv1.JobReasonCompletionsReached)
		condition(batchv1.JobComplete, batchv1.JobReasonCompletionsReached)
	case pod != nil && pod.Status.Phase == corev1.PodFailed:
		job.Status.Failed = 1
		condition(batchv1.JobFailureTarget, batchv1.JobReasonBackoffLimitExceeded)
		condition(batchv1.JobFailed, batchv1.JobReasonBackoffLimitExceeded)
	case suspended:
		if pod != nil && pod.DeletionTimestamp.IsZero() {
			return k8s.Delete(ctx, pod)
		}
		if len(job.Status.Conditions) != 0 {
			return nil
		}
		condition(batchv1.JobSuspended, "JobSuspended")
	case pod == nil:
		if job.Status.StartTime == nil {
			job.Status.StartTime = &now
			break
		}
		return n.createPod(ctx, job)
	default:
		return nil
	}
	return k8s.Status().Patch(ctx, job, client.MergeFrom(before))
}

func (n *node) createPod(ctx context.Context, job *batchv1.Job) error {
	n.pods++
	pod := &corev1.Pod{ObjectMeta: *job.Spec.Template.ObjectMeta.DeepCopy(), Spec: *job.Spec.Template.Spec.DeepCopy()}
	pod.Namespace, pod.Name = job.Namespace, fmt.Sprintf("%s-%d", job.Name, n.pods)
	pod.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(job, batchv1.SchemeGroupVersion.WithKind("Job"))}
	// A pod with a node keeps existing after its deletion until the kubelet
	// says that its containers ended.
	pod.Spec.NodeName = "node"
	return k8s.Create(ctx, pod)
}

// syncPod does what the kubelet does.
func (n *node) syncPod(ctx context.Context, pod *corev1.Pod) error {
	owner := metav1.GetControllerOf(pod)
	key := string(pod.UID)
	p, started := n.processes[key]
	switch {
	case !started && pod.DeletionTimestamp.IsZero() && pod.Status.Phase == corev1.PodPending:
		return n.startContainer(pod, owner.Name, string(owner.UID))
	case !started:
		return n.finish(ctx, pod, nil)
	}
	select {
	case <-p.ended:
		return n.finish(ctx, pod, p)
	default:
	}
	if !pod.DeletionTimestamp.IsZero() {
		_ = p.cmd.Process.Signal(syscall.SIGTERM)
	}
	return nil
}

func (n *node) finish(ctx context.Context, pod *corev1.Pod, p *process) error {
	if pod.Status.Phase == corev1.PodPending {
		before := pod.DeepCopy()
		pod.Status.Phase = corev1.PodFailed
		if p != nil {
			code := p.cmd.ProcessState.ExitCode()
			if code == 0 {
				pod.Status.Phase = corev1.PodSucceeded
			}
			pod.Status.ContainerStatuses = []corev1.ContainerStatus{{
				Name:  pod.Spec.Containers[0].Name,
				State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: int32(code)}}, //nolint:gosec // An exit code is small.
			}}
		}
		if err := k8s.Status().Patch(ctx, pod, client.MergeFrom(before)); err != nil {
			return err
		}
	}
	if !pod.DeletionTimestamp.IsZero() {
		return k8s.Delete(ctx, pod, client.GracePeriodSeconds(0))
	}
	return nil
}

// startContainer starts the runner with the arguments of the container, except
// for the paths and the address, which exist only in a cluster.
func (n *node) startContainer(pod *corev1.Pod, name, uid string) error {
	n.mu.Lock()
	b, ok := n.behaviors[name]
	if !ok {
		for pattern, behavior := range n.behaviors {
			if ok, _ := path.Match(pattern, name); ok {
				b = behavior
			}
		}
	}
	n.mu.Unlock()
	behavior, err := json.Marshal(b)
	if err != nil {
		return err
	}
	ref := engine.CommandRef{Run: pod.Labels["windsorcli.dev/run"], Kind: engine.CommandKind(pod.Labels["windsorcli.dev/step"]), UID: uid}
	token := "token-" + string(pod.UID)
	n.endpoint.Token(token, ref)
	dir := filepath.Join(n.dir, string(pod.UID))
	if err := os.Mkdir(dir, 0o700); err != nil {
		return err
	}
	tokenFile := filepath.Join(n.dir, token)
	if err := os.WriteFile(tokenFile, []byte(token), 0o600); err != nil {
		return err
	}
	replaced := map[string]string{
		"--controller": n.endpoint.URL, "--ca-file": n.endpoint.CAFile, "--token-file": tokenFile, "--work-dir": dir,
	}
	config, err := kubeconfig()
	if err != nil {
		return err
	}
	configFile := filepath.Join(n.dir, "kubeconfig-"+string(pod.UID))
	if err := os.WriteFile(configFile, config, 0o600); err != nil {
		return err
	}
	args := []string{"--windsor=" + os.Args[0], "--kubeconfig=" + configFile}
	for _, arg := range pod.Spec.Containers[0].Args {
		flag, _, _ := strings.Cut(arg, "=")
		if value, ok := replaced[flag]; ok {
			arg = flag + "=" + value
		}
		args = append(args, arg)
	}
	p := &process{cmd: exec.Command(os.Args[0], args...), ended: make(chan struct{})} //nolint:gosec // The program is this test.
	p.cmd.Env = append(os.Environ(), behaviorVariable+"="+string(behavior))
	if err := p.cmd.Start(); err != nil {
		return err
	}
	n.processes[string(pod.UID)] = p
	go func() {
		_ = p.cmd.Wait()
		close(p.ended)
	}()
	return nil
}
