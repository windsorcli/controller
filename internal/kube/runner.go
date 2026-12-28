package kube

import (
	"context"
	"errors"
	"fmt"
	"path"
	"slices"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/windsorcli/controller/api/v1alpha1"
	"github.com/windsorcli/controller/internal/engine"
	"github.com/windsorcli/controller/internal/runner"
)

const (
	// The Job and its pod have these labels, and the Job is the source of what
	// they say.
	runLabel  = "windsorcli.dev/run"
	stepLabel = "windsorcli.dev/step"

	// TokenAudience is the audience of the token that a Job shows to the
	// controller. The API server accepts no token with only this audience.
	TokenAudience = "windsor-controller"

	containerName = "windsor"
	controllerDir = "/var/run/secrets/windsor-controller"
	workDir       = "/var/run/windsor"
	tokenFile     = "token"
	caFile        = "ca.crt"

	// containerUser is the user of the runner image.
	containerUser = 65532
	// exitCodeKilled is the exit code of a process that got SIGKILL.
	exitCodeKilled = 137
	// orphanDelay is how much longer than its Job a pod can run, so that a pod
	// ends at a limit also when its Job is gone.
	orphanDelay = time.Minute
)

// JobOptions are the settings of the Jobs.
type JobOptions struct {
	// Image is the image of the runner.
	Image string
	// Endpoint is the URL of the controller, as a Job reaches it.
	Endpoint string
	// CAConfigMap has the certificates that a Job trusts for the endpoint.
	CAConfigMap string
	// PlanServiceAccount and ApplyServiceAccount give the two Jobs their rights.
	PlanServiceAccount  string
	ApplyServiceAccount string
	// PlanTimeout and ApplyTimeout are how long a Job runs before it is stopped.
	PlanTimeout  time.Duration
	ApplyTimeout time.Duration
	// StopTimeout is how long a stopped command has to end and send its outcome.
	StopTimeout time.Duration
	// Memory is the limit of the container. The files of the input count against
	// it.
	Memory resource.Quantity
	// PollInterval is how often Wait looks at a Job. It is one second when it is
	// zero.
	PollInterval time.Duration
}

// serviceAccount returns the account of the Job of a command.
func (o JobOptions) serviceAccount(kind engine.CommandKind) string {
	if kind == engine.CommandApply {
		return o.ApplyServiceAccount
	}
	return o.PlanServiceAccount
}

func (o JobOptions) timeout(kind engine.CommandKind) time.Duration {
	if kind == engine.CommandApply {
		return o.ApplyTimeout
	}
	return o.PlanTimeout
}

// Runner runs each command in a Job with one pod. The Job stays until its run is
// deleted, so its name cannot start again.
type Runner struct {
	client    client.Client
	namespace string
	options   JobOptions
}

var _ engine.Runner = (*Runner)(nil)

// NewRunner returns the runner of one namespace. The client MUST read from the
// API server and not from a cache, because a Job that is not in the cache yet
// looks like a Job that somebody deleted.
func NewRunner(c client.Client, namespace string, o JobOptions) *Runner {
	if o.PollInterval == 0 {
		o.PollInterval = time.Second
	}
	return &Runner{client: c, namespace: namespace, options: o}
}

// Start implements [engine.Runner]. The run of the command MUST exist. Before a
// plan it lets the Job read the Secrets of the sources in the blueprint, because
// windsor signs in to a registry with them. The Job gets no right to a Secret of
// the controller or a Secret that windsor hands off.
func (r *Runner) Start(ctx context.Context, c engine.Command) (string, error) {
	var run v1alpha1.Run
	if err := r.client.Get(ctx, r.key(c.Run), &run); err != nil {
		return "", storeError(err, "read the run %s", c.Run)
	}
	if c.Kind == engine.CommandPlan {
		account := engine.ObjectName{Namespace: r.namespace, Name: r.options.PlanServiceAccount}
		names, err := r.withoutReserved(ctx, registrySecrets(&run.Spec.Input.Blueprint))
		if err != nil {
			return "", err
		}
		if err := permit(ctx, r.client, r.key(registryRole), names, account); err != nil {
			return "", err
		}
	}
	job := r.job(c, &run)
	err := storeError(r.client.Create(ctx, job), "create the Job %s", c.Name)
	if errors.Is(err, engine.ErrExists) {
		if err := r.client.Get(ctx, r.key(c.Name), job); err != nil {
			return "", storeError(err, "read the Job %s", c.Name)
		}
		if !metav1.IsControlledBy(job, &run) {
			return "", fmt.Errorf("the Job %s exists and does not belong to the run %s", c.Name, c.Run)
		}
		return string(job.UID), nil
	}
	if err != nil {
		return "", err
	}
	return string(job.UID), nil
}

// withoutReserved returns the names without the Secrets that only the controller
// can read. A name that has no Secret stays.
func (r *Runner) withoutReserved(ctx context.Context, names []string) ([]string, error) {
	var allowed []string
	for _, name := range names {
		if name == tlsSecretName {
			continue
		}
		var secret metav1.PartialObjectMetadata
		secret.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("Secret"))
		if err := client.IgnoreNotFound(r.client.Get(ctx, r.key(name), &secret)); err != nil {
			return nil, storeError(err, "read the Secret %s", name)
		}
		if secret.Labels[handoffLabel] != "true" {
			allowed = append(allowed, name)
		}
	}
	return allowed, nil
}

// Status implements [engine.Runner]. It finds a pod whose Job is gone, because
// that pod can still change the cluster.
func (r *Runner) Status(ctx context.Context, name string) (engine.Status, error) {
	var job batchv1.Job
	err := storeError(r.client.Get(ctx, r.key(name), &job), "read the Job %s", name)
	if errors.Is(err, engine.ErrNotFound) {
		pod, listErr := r.unfinishedPod(ctx, client.MatchingLabels{batchv1.JobNameLabel: name})
		if listErr != nil {
			return engine.Status{}, listErr
		}
		if pod == nil {
			return engine.Status{}, err
		}
		return engine.Status{UID: pod.Labels[batchv1.ControllerUidLabel], State: engine.StateRunning}, nil
	}
	if err != nil {
		return engine.Status{}, err
	}

	pods, err := r.pods(ctx, client.MatchingLabels{batchv1.ControllerUidLabel: string(job.UID)})
	if err != nil {
		return engine.Status{}, err
	}
	pods = slices.DeleteFunc(pods, func(p corev1.Pod) bool { return !metav1.IsControlledBy(&p, &job) })
	status := engine.Status{UID: string(job.UID), State: engine.StateRunning}
	if !ended(&job) || slices.ContainsFunc(pods, unfinished) {
		return status, nil
	}
	status.State, status.Message = result(&job, pods)
	return status, nil
}

// Wait implements [engine.Runner].
func (r *Runner) Wait(ctx context.Context, name string) (engine.Status, error) {
	ticker := time.NewTicker(r.options.PollInterval)
	defer ticker.Stop()
	for {
		status, err := r.Status(ctx, name)
		if err != nil || status.State != engine.StateRunning {
			if ctx.Err() != nil {
				return engine.Status{}, ctx.Err()
			}
			return status, err
		}
		select {
		case <-ctx.Done():
			return engine.Status{}, ctx.Err()
		case <-ticker.C:
		}
	}
}

// Stop implements [engine.Runner]. It suspends the Job, which deletes the pod
// and keeps the Job, so that the name stays used.
func (r *Runner) Stop(ctx context.Context, name string) error {
	var job batchv1.Job
	if err := r.client.Get(ctx, r.key(name), &job); err != nil {
		return storeError(client.IgnoreNotFound(err), "read the Job %s", name)
	}
	if ended(&job) || (job.Spec.Suspend != nil && *job.Spec.Suspend) {
		return nil
	}
	before := job.DeepCopy()
	suspend := true
	job.Spec.Suspend = &suspend
	err := r.client.Patch(ctx, &job, client.MergeFrom(before))
	return storeError(client.IgnoreNotFound(err), "stop the Job %s", name)
}

func (r *Runner) key(name string) client.ObjectKey {
	return client.ObjectKey{Namespace: r.namespace, Name: name}
}

func (r *Runner) pods(ctx context.Context, labels client.MatchingLabels) ([]corev1.Pod, error) {
	var list corev1.PodList
	if err := r.client.List(ctx, &list, client.InNamespace(r.namespace), labels); err != nil {
		return nil, storeError(err, "list the pods of a Job")
	}
	return list.Items, nil
}

func (r *Runner) unfinishedPod(ctx context.Context, labels client.MatchingLabels) (*corev1.Pod, error) {
	pods, err := r.pods(ctx, labels)
	if err != nil {
		return nil, err
	}
	if i := slices.IndexFunc(pods, unfinished); i >= 0 {
		return &pods[i], nil
	}
	return nil, nil
}

func unfinished(p corev1.Pod) bool {
	return p.Status.Phase != corev1.PodSucceeded && p.Status.Phase != corev1.PodFailed
}

// ended reports whether the Job controller creates no pod for the Job any more.
func ended(job *batchv1.Job) bool {
	return !job.DeletionTimestamp.IsZero() || jobCondition(job, batchv1.JobComplete) != nil ||
		jobCondition(job, batchv1.JobFailed) != nil || jobCondition(job, batchv1.JobSuspended) != nil
}

// jobCondition returns the condition when it is true.
func jobCondition(job *batchv1.Job, kind batchv1.JobConditionType) *batchv1.JobCondition {
	for i, c := range job.Status.Conditions {
		if c.Type == kind && c.Status == corev1.ConditionTrue {
			return &job.Status.Conditions[i]
		}
	}
	return nil
}

// result returns how a command ended. Its container wrote the exit code, and
// everything else is a reason for having none: a limit, or something that
// removed the pod.
func result(job *batchv1.Job, pods []corev1.Pod) (engine.State, string) {
	const timeLimit = "it reached its time limit"
	if c := jobCondition(job, batchv1.JobFailed); c != nil && c.Reason == batchv1.JobReasonDeadlineExceeded {
		return engine.StateExited, timeLimit
	}
	if len(pods) == 0 {
		if jobCondition(job, batchv1.JobComplete) != nil {
			return engine.StateExited, "it ended, and its pod is gone"
		}
		return engine.StateLost, "its pod is gone"
	}
	pod := slices.MaxFunc(pods, func(a, b corev1.Pod) int { return a.CreationTimestamp.Compare(b.CreationTimestamp.Time) })
	if pod.Status.Reason == string(batchv1.JobReasonDeadlineExceeded) {
		return engine.StateExited, timeLimit
	}
	exit := terminated(&pod)
	if exit != nil && (exit.ExitCode == runner.ExitOK || exit.ExitCode == runner.ExitFailed) {
		return engine.StateExited, fmt.Sprintf("the runner ended with the exit code %d", exit.ExitCode)
	}
	switch {
	case !pod.DeletionTimestamp.IsZero():
		return engine.StateLost, "its pod was deleted"
	case disrupted(&pod):
		return engine.StateLost, "the cluster removed its pod"
	case exit == nil:
		return engine.StateLost, "its container did not start"
	case exit.Reason == "OOMKilled":
		return engine.StateExited, fmt.Sprintf("it reached its memory limit (exit code %d)", exit.ExitCode)
	case exit.ExitCode == exitCodeKilled:
		return engine.StateExited, "it was killed, which can be for its memory limit (exit code 137)"
	case exit.ExitCode == runner.ExitNotStarted || exit.ExitCode == runner.ExitNotAccepted:
		return engine.StateLost, fmt.Sprintf("the runner ended with the exit code %d", exit.ExitCode)
	default:
		return engine.StateExited, fmt.Sprintf("the runner ended with the exit code %d", exit.ExitCode)
	}
}

func terminated(pod *corev1.Pod) *corev1.ContainerStateTerminated {
	for _, c := range pod.Status.ContainerStatuses {
		if c.Name == containerName {
			return c.State.Terminated
		}
	}
	return nil
}

// disrupted reports whether the cluster ended the pod, for example because its
// node shut down.
func disrupted(pod *corev1.Pod) bool {
	return pod.Status.Reason == "Evicted" || slices.ContainsFunc(pod.Status.Conditions, func(c corev1.PodCondition) bool {
		return c.Type == corev1.DisruptionTarget && c.Status == corev1.ConditionTrue
	})
}

// job returns the Job of a command. It creates one pod, and no failure creates a
// second one: the Job has no retry, the kubelet does not restart the container,
// and the Job controller waits for a pod to end before it counts it.
func (r *Runner) job(c engine.Command, run *v1alpha1.Run) *batchv1.Job {
	var (
		one, none     int32 = 1, 0
		yes, no             = true, false
		user                = int64(containerUser)
		replacement         = batchv1.Failed
		deadline            = int64(r.options.timeout(c.Kind).Seconds())
		podDeadline         = deadline + int64(orphanDelay.Seconds())
		grace               = int64(r.options.StopTimeout.Seconds())
		tokenLifetime       = int64(time.Hour.Seconds())
		labels              = map[string]string{runLabel: c.Run, stepLabel: string(c.Kind)}
		owner               = ownedBy(run)
	)
	owner.Controller = &yes
	args := []string{
		"--controller=" + r.options.Endpoint,
		"--run=" + c.Run,
		"--step=" + string(c.Kind),
		"--token-file=" + path.Join(controllerDir, tokenFile),
		"--ca-file=" + path.Join(controllerDir, caFile),
		"--work-dir=" + workDir,
	}
	if c.Kind == engine.CommandApply {
		args = append(args, "--plan-service-account="+r.key(r.options.PlanServiceAccount).String())
	}
	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:       r.namespace,
			Name:            c.Name,
			Labels:          labels,
			OwnerReferences: []metav1.OwnerReference{owner},
		},
		Spec: batchv1.JobSpec{
			Parallelism:           &one,
			Completions:           &one,
			BackoffLimit:          &none,
			PodReplacementPolicy:  &replacement,
			ActiveDeadlineSeconds: &deadline,
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec: corev1.PodSpec{
					RestartPolicy:                 corev1.RestartPolicyNever,
					ActiveDeadlineSeconds:         &podDeadline,
					TerminationGracePeriodSeconds: &grace,
					ServiceAccountName:            r.options.serviceAccount(c.Kind),
					AutomountServiceAccountToken:  &yes,
					EnableServiceLinks:            &no,
					SecurityContext: &corev1.PodSecurityContext{
						RunAsNonRoot:   &yes,
						RunAsUser:      &user,
						RunAsGroup:     &user,
						FSGroup:        &user,
						SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
					},
					Containers: []corev1.Container{{
						Name:  containerName,
						Image: r.options.Image,
						Args:  args,
						Env:   []corev1.EnvVar{{Name: "HOME", Value: workDir}},
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{
								corev1.ResourceCPU:    resource.MustParse("100m"),
								corev1.ResourceMemory: minQuantity(resource.MustParse("256Mi"), r.options.Memory),
							},
							Limits: corev1.ResourceList{corev1.ResourceMemory: r.options.Memory},
						},
						SecurityContext: &corev1.SecurityContext{
							AllowPrivilegeEscalation: &no,
							ReadOnlyRootFilesystem:   &yes,
							Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
						},
						VolumeMounts: []corev1.VolumeMount{
							{Name: "work", MountPath: workDir},
							{Name: "controller", MountPath: controllerDir, ReadOnly: true},
						},
					}},
					Volumes: []corev1.Volume{
						{Name: "work", VolumeSource: corev1.VolumeSource{
							EmptyDir: &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumMemory},
						}},
						{Name: "controller", VolumeSource: corev1.VolumeSource{
							Projected: &corev1.ProjectedVolumeSource{Sources: []corev1.VolumeProjection{
								{ServiceAccountToken: &corev1.ServiceAccountTokenProjection{
									Audience: TokenAudience, ExpirationSeconds: &tokenLifetime, Path: tokenFile,
								}},
								{ConfigMap: &corev1.ConfigMapProjection{
									LocalObjectReference: corev1.LocalObjectReference{Name: r.options.CAConfigMap},
									Items:                []corev1.KeyToPath{{Key: caFile, Path: caFile}},
								}},
							}},
						}},
					},
				},
			},
		},
	}
}

func minQuantity(a, b resource.Quantity) resource.Quantity {
	if a.Cmp(b) < 0 {
		return a
	}
	return b
}
