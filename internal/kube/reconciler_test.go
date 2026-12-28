package kube_test

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/windsorcli/controller/api/v1alpha1"
	"github.com/windsorcli/controller/internal/engine"
	"github.com/windsorcli/controller/internal/engine/enginetest"
	"github.com/windsorcli/controller/internal/kube"
)

type cluster struct {
	*testing.T
	author
	node *node
}

func newCluster(t *testing.T) *cluster {
	t.Helper()
	c := &cluster{T: t, author: author{newNamespace(t)}}
	c.node = startNode(t, c.namespace, c.engine())
	return c
}

// succeed makes the command of the context end with a success.
func (c *cluster) succeed(name string, kind engine.CommandKind) {
	c.node.behave(name+"-*-"+string(kind), c.outcome(name, kind, `{"action": "create"}`))
}

// outcome returns a command that succeeds with the changes in its document.
func (c *cluster) outcome(name string, kind engine.CommandKind, changes string) enginetest.Behavior {
	return enginetest.Behavior{Outcome: fmt.Appendf(nil, `{
		"schemaVersion": 1, "command": %q, "windsorVersion": "v0.10.0",
		"context": {"name": %q, "id": %q},
		"startedAt": "2027-03-02T09:14:05Z", "finishedAt": "2027-03-02T09:14:19Z",
		"result": "Succeeded", "planDigest": "sha256:%s", "clusterChanged": %t,
		"sources": [], "changes": [%s], "kustomizations": [], "orphans": []
	}`, kind, name, name, strings.Repeat("a", 64), kind == engine.CommandApply, changes)}
}

func (c *cluster) engine() *engine.Engine {
	k := openClient(c.T)
	return engine.New(engine.Options{
		Store: kube.NewStore(k, c.namespace), Runner: kube.NewRunner(k, c.namespace, jobOptions()),
		GitopsNamespace: c.namespace,
	})
}

// handOff writes what windsor hands off. The plan and the apply succeed when the
// test gives them no other behavior after it.
func (c *cluster) handOff(name string) {
	c.Helper()
	if err := c.CreateSecret(c.Context(), name+"-secrets", engine.Values(`{"schemaVersion":1,"salt":"c2FsdA==","secrets":[]}`)); err != nil {
		c.Fatal(err)
	}
	c.write(name)
}

func (c *cluster) write(name string) {
	c.Helper()
	if c.node != nil {
		c.succeed(name, engine.CommandPlan)
		c.succeed(name, engine.CommandApply)
	}
	if err := c.WriteContext(c.Context(), name, engine.ContextSpec{
		ID: name, Secret: name + "-secrets",
		Blueprint: json.RawMessage(fmt.Sprintf(`{"sources":[{"name":"core","url":"oci://ghcr.io/windsorcli/core:v1","digest":"sha256:%s",`+
			`"ref":{"tag":"v1"}}],"kustomize":[{"name":"dns","path":"dns","source":"core"}]}`, strings.Repeat("b", 64))),
		Drift: engine.Drift{Action: "Report", Interval: time.Hour},
	}); err != nil {
		c.Fatal(err)
	}
}

// pass does one pass as a controller that started a moment ago.
func (c *cluster) pass() (reconcile.Result, error) {
	return kube.NewReconciler(openClient(c.T), c.namespace, c.engine()).Reconcile(c.Context(), reconcile.Request{})
}

// until does passes until the test is true for the context.
func (c *cluster) until(name, what string, test func(*v1alpha1.Context) bool) *v1alpha1.Context {
	c.Helper()
	var got *v1alpha1.Context
	for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if _, err := c.pass(); err != nil {
			c.Fatal(err)
		}
		if got = c.read(name); test(got) {
			return got
		}
	}
	c.Fatalf("the context %s never %s: %+v", name, what, got.Status)
	return nil
}

func (c *cluster) read(name string) *v1alpha1.Context {
	c.Helper()
	got := &v1alpha1.Context{}
	if err := k8s.Get(c.Context(), client.ObjectKey{Namespace: c.namespace, Name: name}, got); err != nil {
		c.Fatal(err)
	}
	return got
}

func (c *cluster) wantCondition(got *v1alpha1.Context, kind string, status metav1.ConditionStatus, reason string) {
	c.Helper()
	condition := meta.FindStatusCondition(got.Status.Conditions, kind)
	switch {
	case condition == nil && status == "":
	case condition == nil || condition.Status != status || condition.Reason != reason || condition.ObservedGeneration != got.Generation:
		c.Errorf("the condition %s of %s is %+v, want %s with the reason %q", kind, got.Name, condition, status, reason)
	}
}

// commands returns how many Jobs of the step there are.
func (c *cluster) commands(step engine.CommandKind) int {
	c.Helper()
	var jobs batchv1.JobList
	if err := k8s.List(c.Context(), &jobs, client.InNamespace(c.namespace), client.MatchingLabels{"windsorcli.dev/step": string(step)}); err != nil {
		c.Fatal(err)
	}
	return len(jobs.Items)
}

func ready(status metav1.ConditionStatus) func(*v1alpha1.Context) bool {
	return func(c *v1alpha1.Context) bool {
		return meta.IsStatusConditionPresentAndEqual(c.Status.Conditions, v1alpha1.ConditionReady, status)
	}
}

func TestContextIsApplied(t *testing.T) {
	t.Parallel()
	c := newCluster(t)
	c.handOff("prod")

	c.until("prod", "started", func(got *v1alpha1.Context) bool {
		if got.Status.CurrentRun == "" {
			return false
		}
		c.wantCondition(got, v1alpha1.ConditionReconciling, metav1.ConditionTrue, engine.ReasonPlanning)
		return true
	})
	got := c.until("prod", "became ready", ready(metav1.ConditionTrue))

	c.wantCondition(got, v1alpha1.ConditionReady, metav1.ConditionTrue, engine.ReasonApplied)
	c.wantCondition(got, v1alpha1.ConditionReconciling, "", "")
	if got.Status.LastApplied == nil || got.Status.Blueprint != "core:v1" {
		t.Errorf("the status is %+v", got.Status)
	}
	if _, err := c.pass(); err != nil {
		t.Fatal(err)
	}
	if again := c.read("prod"); again.ResourceVersion != got.ResourceVersion {
		t.Error("a pass with nothing to do writes the context")
	}
	if plans, applies := c.commands(engine.CommandPlan), c.commands(engine.CommandApply); plans != 1 || applies != 1 {
		t.Errorf("there are %d plan Jobs and %d apply Jobs, want one of each", plans, applies)
	}
}

func TestSuspendedInputIsNotReady(t *testing.T) {
	t.Parallel()
	c := newCluster(t)
	c.handOff("prod")
	got := c.until("prod", "became ready", ready(metav1.ConditionTrue))

	got.Spec.Prune = !got.Spec.Prune
	got.Spec.Suspend = true
	if err := k8s.Update(c.Context(), got); err != nil {
		t.Fatal(err)
	}
	got = c.until("prod", "stopped being ready", ready(metav1.ConditionFalse))
	c.wantCondition(got, v1alpha1.ConditionReady, metav1.ConditionFalse, engine.ReasonSuspended)

	got.Spec.Suspend = false
	if err := k8s.Update(c.Context(), got); err != nil {
		t.Fatal(err)
	}
	got = c.until("prod", "waited for a handoff", func(got *v1alpha1.Context) bool {
		return got.Status.ObservedGeneration == got.Generation
	})
	c.wantCondition(got, v1alpha1.ConditionSuspended, metav1.ConditionFalse, engine.ReasonAwaitingHandoff)
	c.wantCondition(got, v1alpha1.ConditionReady, metav1.ConditionFalse, engine.ReasonSuspended)
}

func TestPlanFailure(t *testing.T) {
	t.Parallel()
	c := newCluster(t)
	c.handOff("prod")
	c.node.behave("prod-*-plan", enginetest.Behavior{ExitCode: 1})

	got := c.until("prod", "failed", ready(metav1.ConditionFalse))

	c.wantCondition(got, v1alpha1.ConditionReady, metav1.ConditionFalse, v1alpha1.ReasonPlanFailed)
	c.wantCondition(got, v1alpha1.ConditionStalled, metav1.ConditionTrue, v1alpha1.ReasonPlanFailed)
	c.wantCondition(got, v1alpha1.ConditionReconciling, "", "")
	if applies := c.commands(engine.CommandApply); applies != 0 {
		t.Errorf("there are %d apply Jobs", applies)
	}
}

func TestHandoffWaitsForItsSecret(t *testing.T) {
	t.Parallel()
	c := newCluster(t)
	c.write("prod")

	if _, err := c.pass(); err == nil {
		t.Error("a pass without the handoff Secret gives no error, so nothing asks for another one")
	}
	got := c.read("prod")
	if got.Status.CurrentRun != "" {
		t.Errorf("the context has the run %s", got.Status.CurrentRun)
	}
	if !ready(metav1.ConditionFalse)(got) {
		t.Errorf("the conditions are %+v", got.Status.Conditions)
	}

	if err := c.CreateSecret(t.Context(), "prod-secrets", engine.Values(`{"schemaVersion":1,"salt":"c2FsdA==","secrets":[]}`)); err != nil {
		t.Fatal(err)
	}
	c.until("prod", "became ready", ready(metav1.ConditionTrue))
}

func TestSecondContextWaits(t *testing.T) {
	t.Parallel()
	c := newCluster(t)
	c.handOff("prod")
	c.node.behave("prod-*-plan", enginetest.Behavior{Hold: true})
	c.until("prod", "started", func(got *v1alpha1.Context) bool { return got.Status.CurrentRun != "" })

	// Its name goes first, and its creation time can be the same.
	c.handOff("a-second")
	got := c.until("a-second", "got a conflict", func(got *v1alpha1.Context) bool {
		return meta.IsStatusConditionTrue(got.Status.Conditions, v1alpha1.ConditionConflict)
	})

	c.wantCondition(got, v1alpha1.ConditionReady, metav1.ConditionFalse, v1alpha1.ReasonConflict)
	if got.Status.ObservedGeneration != got.Generation || got.Status.CurrentRun != "" {
		t.Errorf("the status is %+v", got.Status)
	}
	if first := c.read("prod"); meta.FindStatusCondition(first.Status.Conditions, v1alpha1.ConditionConflict) != nil {
		t.Error("the context that has the cluster has a conflict")
	}

	if err := c.DeleteContext(t.Context(), "prod"); err != nil {
		t.Fatal(err)
	}
	got = c.until("a-second", "became ready", ready(metav1.ConditionTrue))
	c.wantCondition(got, v1alpha1.ConditionConflict, "", "")
}

func TestApplyOfDeletedContextEndsFirst(t *testing.T) {
	t.Parallel()
	c := newCluster(t)
	c.handOff("prod")
	c.node.behave("prod-*-apply", enginetest.Behavior{Hold: true})
	c.until("prod", "started its apply", func(*v1alpha1.Context) bool { return c.commands(engine.CommandApply) == 1 })
	if err := c.DeleteContext(t.Context(), "prod"); err != nil {
		t.Fatal(err)
	}
	c.handOff("other")

	for range 5 {
		if _, err := c.pass(); err != nil {
			t.Fatal(err)
		}
	}
	if got := c.read("other"); got.Status.CurrentRun != "" {
		t.Errorf("the run %s starts while an apply of another context runs", got.Status.CurrentRun)
	}

	var pods corev1.PodList
	if err := k8s.List(t.Context(), &pods, client.InNamespace(c.namespace), client.MatchingLabels{"windsorcli.dev/step": "apply"}); err != nil {
		t.Fatal(err)
	}
	for i := range pods.Items {
		if err := k8s.Delete(t.Context(), &pods.Items[i]); err != nil {
			t.Fatal(err)
		}
	}
	c.until("other", "became ready", ready(metav1.ConditionTrue))
}
