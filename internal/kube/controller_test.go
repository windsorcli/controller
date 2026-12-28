package kube_test

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/windsorcli/controller/api/v1alpha1"
	"github.com/windsorcli/controller/internal/engine"
	"github.com/windsorcli/controller/internal/kube"
)

func controllerOptions(namespace string) kube.Options {
	return kube.Options{
		Namespace: namespace, Service: "windsor-controller",
		EndpointAddress: "127.0.0.1:0", MetricsAddress: "0", HealthAddress: "0",
		Job: jobOptions(), UnusedSecretAge: time.Hour, Log: slog.New(slog.DiscardHandler),
	}
}

// TestController runs the whole controller. One process can run only one,
// because the name of a controller is unique in a process.
func TestController(t *testing.T) {
	c := &cluster{T: t, author: author{newNamespace(t)}}
	o := controllerOptions(c.namespace)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	o.HealthAddress = listener.Addr().String()
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	ended := make(chan error, 1)
	go func() { ended <- kube.Run(ctx, restConfig, o) }()

	eventually(t, "the controller is ready", func() bool {
		select {
		case err := <-ended:
			t.Fatalf("the controller ended with %v", err)
		default:
		}
		response, err := http.Get("http://" + o.HealthAddress + "/readyz")
		if err != nil {
			return false
		}
		_ = response.Body.Close()
		return response.StatusCode == http.StatusOK
	})
	// The controller sets the logger of client-go when it starts, so the stand-in
	// node makes no call before that.
	c.node = startNode(t, c.namespace, c.engine())
	c.handOff("prod")
	c.node.behave("prod-*-"+string(engine.CommandPlan), c.outcome("prod", engine.CommandPlan,
		`{"action": "delete", "by": "flux", "kind": "ConfigMap", "namespace": "apps", "name": "old"}`))

	var jobs batchv1.JobList
	eventually(t, "a plan Job exists", func() bool {
		if err := k8s.List(ctx, &jobs, client.InNamespace(c.namespace)); err != nil {
			t.Fatal(err)
		}
		return len(jobs.Items) > 0
	})
	want := "--controller=https://windsor-controller." + c.namespace + ".svc"
	if args := jobs.Items[0].Spec.Template.Spec.Containers[0].Args; !slices.Contains(args, want) {
		t.Errorf("the arguments of the Job are %s, want %s", args, want)
	}

	var run v1alpha1.Run
	eventually(t, "the run is held and its plan Job has ended", func() bool {
		var runs v1alpha1.RunList
		if err := errors.Join(
			k8s.List(ctx, &runs, client.InNamespace(c.namespace)),
			k8s.List(ctx, &jobs, client.InNamespace(c.namespace)),
		); err != nil {
			t.Fatal(err)
		}
		run = runs.Items[0]
		return run.Status.Phase == v1alpha1.RunPhase(engine.PhaseHeld) && jobs.Items[0].Status.CompletionTime != nil
	})
	// The end of the Job starts a last pass. After it, only the approval can
	// start one.
	time.Sleep(time.Second)
	if err := c.CreateApproval(ctx, engine.Approval{
		Name: "approval", Run: run.Name, PlanDigest: string(run.Status.PlanDigest), ApprovedBy: "first@example.com",
	}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the approved run is applied", func() bool {
		if err := k8s.Get(ctx, client.ObjectKeyFromObject(&run), &run); err != nil {
			t.Fatal(err)
		}
		return run.Status.Phase == v1alpha1.RunPhase(engine.PhaseApplied)
	})
	if got := run.Status.Approval; got == nil || got.Name != "approval" || got.ApprovedBy != "first@example.com" {
		t.Errorf("the run has the approval %+v", got)
	}

	stop()
	select {
	case err := <-ended:
		if err != nil {
			t.Errorf("the controller ended with %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Error("the controller does not stop")
	}
}

func eventually(t *testing.T, what string, test func() bool) {
	t.Helper()
	for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		if test() {
			return
		}
	}
	t.Fatalf("it never happens that %s", what)
}

func TestControllerRefusesWrongOptions(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		change func(*kube.Options)
		want   string
	}{
		{"namespace", func(o *kube.Options) { o.Namespace = "" }, "namespace"},
		{"service", func(o *kube.Options) { o.Service = "" }, "Service"},
		{"image", func(o *kube.Options) { o.Job.Image = "" }, "image"},
		{"account", func(o *kube.Options) { o.Job.PlanServiceAccount = "" }, "ServiceAccount"},
		{"time limit", func(o *kube.Options) { o.Job.PlanTimeout = 0 }, "time limit"},
		{"secret age", func(o *kube.Options) { o.UnusedSecretAge = 0 }, "handoff Secret"},
		{"memory", func(o *kube.Options) { o.Job.Memory.Set(0) }, "memory"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			o := controllerOptions("default")
			tt.change(&o)
			if err := kube.Run(t.Context(), restConfig, o); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("Run() = %v, want an error about %s", err, tt.want)
			}
		})
	}
}
