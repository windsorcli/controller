package kube_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/windsorcli/controller/api/v1alpha1"
	"github.com/windsorcli/controller/internal/engine"
	"github.com/windsorcli/controller/internal/engine/enginetest"
	"github.com/windsorcli/controller/internal/kube"
)

func TestStore(t *testing.T) {
	enginetest.TestStore(t, func(t *testing.T) enginetest.StoreAdapter {
		namespace := newNamespace(t)
		return enginetest.StoreAdapter{
			Open:   func() engine.Store { return kube.NewStore(openClient(t), namespace) },
			Author: author{namespace},
		}
	})
}

func TestSecretWithoutLabelIsNotFound(t *testing.T) {
	namespace := newNamespace(t)
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "registry"},
		Data:       map[string][]byte{"secrets.json": []byte(`{}`)},
	}
	if err := k8s.Create(t.Context(), secret); err != nil {
		t.Fatal(err)
	}
	if _, err := kube.NewStore(k8s, namespace).Secret(t.Context(), "registry"); !errors.Is(err, engine.ErrNotFound) {
		t.Fatalf("Secret() error = %v, want ErrNotFound", err)
	}
}

func TestPlanGoesWithItsRun(t *testing.T) {
	namespace := newNamespace(t)
	store := kube.NewStore(k8s, namespace)
	run := createRun(t, store, "prod-1")
	ref, err := store.CreatePlan(t.Context(), run.Name, []byte(`{"plan":1}`))
	if err != nil {
		t.Fatal(err)
	}

	var plan corev1.ConfigMap
	if err := k8s.Get(t.Context(), client.ObjectKey{Namespace: namespace, Name: ref}, &plan); err != nil {
		t.Fatal(err)
	}
	var owner v1alpha1.Run
	if err := k8s.Get(t.Context(), client.ObjectKey{Namespace: namespace, Name: run.Name}, &owner); err != nil {
		t.Fatal(err)
	}
	if len(plan.OwnerReferences) != 1 || plan.OwnerReferences[0].UID != owner.UID {
		t.Errorf("owner references = %v, want the run %s", plan.OwnerReferences, owner.UID)
	}
	if plan.Immutable == nil || !*plan.Immutable {
		t.Error("the plan is not immutable")
	}
}

// createRun stores a run that refers to a context that does not exist.
func createRun(t *testing.T, store engine.Store, name string) engine.Run {
	t.Helper()
	return createRunOf(t, store, name, `{"sources":[{"name":"core","url":"oci://registry.test/core","digest":"sha256:`+strings.Repeat("0", 64)+`"}]}`)
}

func createRunOf(t *testing.T, store engine.Store, name, blueprint string) engine.Run {
	t.Helper()
	run, err := store.CreateRun(t.Context(), engine.Run{Name: name, Spec: engine.RunSpec{
		Context: engine.ContextReference{Name: "prod", UID: "1234", Generation: 1},
		Trigger: engine.TriggerHandoff,
		Input: engine.RunInput{
			ID:        "w1a2b3c4",
			Blueprint: json.RawMessage(blueprint),
		},
	}})
	if err != nil {
		t.Fatal(err)
	}
	return run
}

// author does the writes of windsor and of a user.
type author struct{ namespace string }

func (a author) meta(name string) metav1.ObjectMeta {
	return metav1.ObjectMeta{Namespace: a.namespace, Name: name}
}

func (a author) WriteContext(ctx context.Context, name string, spec engine.ContextSpec) error {
	c := &v1alpha1.Context{ObjectMeta: a.meta(name)}
	err := k8s.Get(ctx, client.ObjectKeyFromObject(c), c)
	if client.IgnoreNotFound(err) != nil {
		return err
	}
	missing := err != nil
	c.Spec = v1alpha1.ContextSpec{
		ID:      spec.ID,
		Prune:   spec.Prune,
		Suspend: spec.Suspend,
		Drift: v1alpha1.DriftSpec{
			Action:     v1alpha1.DriftAction(spec.Drift.Action),
			Interval:   &metav1.Duration{Duration: spec.Drift.Interval},
			MaxChanges: spec.Drift.MaxChanges,
			MaxRepairs: spec.Drift.MaxRepairs,
		},
	}
	if err := json.Unmarshal(spec.Blueprint, &c.Spec.Blueprint); err != nil {
		return err
	}
	if spec.Secret != "" {
		c.Spec.SecretRef = &v1alpha1.SecretReference{Name: spec.Secret}
	}
	for _, r := range spec.Removals {
		c.Spec.Removals = append(c.Spec.Removals, v1alpha1.ObjectReference(r))
	}
	if spec.Origin != nil {
		origin := v1alpha1.Origin(*spec.Origin)
		c.Spec.Origin = &origin
	}
	if missing {
		return k8s.Create(ctx, c)
	}
	return k8s.Update(ctx, c)
}

func (a author) DeleteContext(ctx context.Context, name string) error {
	return deleteAndWait(ctx, &v1alpha1.Context{ObjectMeta: a.meta(name)})
}

func (a author) DeleteRun(ctx context.Context, name string) error {
	return deleteAndWait(ctx, &v1alpha1.Run{ObjectMeta: a.meta(name)})
}

func (a author) CreateSecret(ctx context.Context, name string, values engine.Values) error {
	meta := a.meta(name)
	meta.Labels = map[string]string{"windsorcli.dev/handoff": "true"}
	return k8s.Create(ctx, &corev1.Secret{ObjectMeta: meta, Data: map[string][]byte{"secrets.json": values}})
}

func (a author) DeleteSecret(ctx context.Context, name string) error {
	return deleteAndWait(ctx, &corev1.Secret{ObjectMeta: a.meta(name)})
}

func (a author) CreateApproval(ctx context.Context, approval engine.Approval) error {
	return k8s.Create(ctx, &v1alpha1.Approval{
		ObjectMeta: a.meta(approval.Name),
		Spec: v1alpha1.ApprovalSpec{
			RunRef:     v1alpha1.RunReference{Name: approval.Run},
			PlanDigest: v1alpha1.Digest(approval.PlanDigest),
			ApprovedBy: approval.ApprovedBy,
		},
	})
}

func (a author) DeleteApproval(ctx context.Context, name string) error {
	return deleteAndWait(ctx, &v1alpha1.Approval{ObjectMeta: a.meta(name)})
}

func deleteAndWait(ctx context.Context, o client.Object) error {
	if err := k8s.Delete(ctx, o); err != nil {
		return err
	}
	return wait.PollUntilContextCancel(ctx, 20*time.Millisecond, true, func(ctx context.Context) (bool, error) {
		err := k8s.Get(ctx, client.ObjectKeyFromObject(o), o)
		return apierrors.IsNotFound(err), client.IgnoreNotFound(err)
	})
}
