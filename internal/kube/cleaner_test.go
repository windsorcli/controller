package kube_test

import (
	"context"
	"log/slog"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/windsorcli/controller/api/v1alpha1"
	"github.com/windsorcli/controller/internal/engine"
	"github.com/windsorcli/controller/internal/kube"
)

type cleanerFixture struct {
	*testing.T
	author
}

func newCleaner(t *testing.T) *cleanerFixture {
	t.Helper()
	return &cleanerFixture{T: t, author: author{newNamespace(t)}}
}

func (f *cleanerFixture) must(err error) {
	f.Helper()
	if err != nil {
		f.Fatal(err)
	}
}

func (f *cleanerFixture) clean(age time.Duration) time.Duration {
	f.Helper()
	return f.cleanWith(openClient(f.T), age)
}

func (f *cleanerFixture) cleanWith(c client.Client, age time.Duration) time.Duration {
	f.Helper()
	result, err := kube.NewCleaner(c, f.namespace, age, slog.New(slog.DiscardHandler)).Reconcile(f.Context(), reconcile.Request{})
	f.must(err)
	return result.RequeueAfter
}

func (f *cleanerFixture) secret(name string) {
	f.Helper()
	f.must(f.CreateSecret(f.Context(), name, engine.Values(`{}`)))
}

// run stores a run that names the Secret and is at the phase.
func (f *cleanerFixture) run(name, secret string, phase v1alpha1.RunPhase) {
	f.Helper()
	run := &v1alpha1.Run{ObjectMeta: f.meta(name), Spec: v1alpha1.RunSpec{
		ContextRef: v1alpha1.ContextReference{Name: "prod", UID: "1234", Generation: 1},
		Trigger:    v1alpha1.RunTrigger(engine.TriggerHandoff),
		Input: v1alpha1.RunInput{ID: "prod", SecretRef: &v1alpha1.HandoffSecretReference{
			SecretReference: v1alpha1.SecretReference{Name: secret}, UID: types.UID("5678"),
		}},
	}}
	f.must(k8s.Create(f.Context(), run))
	if phase != "" {
		before := run.DeepCopy()
		run.Status.Phase = phase
		f.must(k8s.Status().Patch(f.Context(), run, client.MergeFrom(before)))
	}
}

func (f *cleanerFixture) wantSecret(name string, want bool) {
	f.Helper()
	err := k8s.Get(f.Context(), client.ObjectKey{Namespace: f.namespace, Name: name}, &corev1.Secret{})
	if client.IgnoreNotFound(err) != nil {
		f.Fatal(err)
	}
	if got := !apierrors.IsNotFound(err); got != want {
		f.Errorf("the Secret %s exists: %t, want %t", name, got, want)
	}
}

func TestCleanerKeepsSecretsInUse(t *testing.T) {
	t.Parallel()
	f := newCleaner(t)
	for _, name := range []string{"named", "new", "planning", "held", "applying", "applied", "failed", "last", "current", "unnamed"} {
		f.secret(name)
	}
	f.must(k8s.Create(f.Context(), &corev1.Secret{ObjectMeta: f.meta("registry")}))
	other := &corev1.Secret{ObjectMeta: f.meta("other")}
	other.Labels = map[string]string{"windsorcli.dev/handoff": "false"}
	f.must(k8s.Create(f.Context(), other))

	f.run("r-new", "new", "")
	f.run("r-planning", "planning", v1alpha1.RunPlanning)
	f.run("r-held", "held", v1alpha1.RunHeld)
	f.run("r-applying", "applying", v1alpha1.RunApplying)
	f.run("r-applied", "applied", v1alpha1.RunApplied)
	f.run("r-failed", "failed", v1alpha1.RunFailed)
	f.run("r-last", "last", v1alpha1.RunApplied)
	f.run("r-current", "current", v1alpha1.RunFailed)
	f.must(f.WriteContext(f.Context(), "prod", engine.ContextSpec{
		ID: "prod", Secret: "named", Blueprint: []byte(`{}`), Drift: engine.Drift{Action: "Report", Interval: time.Hour},
	}))
	var c v1alpha1.Context
	f.must(k8s.Get(f.Context(), client.ObjectKey{Namespace: f.namespace, Name: "prod"}, &c))
	before := c.DeepCopy()
	c.Status.CurrentRun = "r-current"
	c.Status.LastApplied = &v1alpha1.LastApplied{Run: "r-last"}
	f.must(k8s.Status().Patch(f.Context(), &c, client.MergeFrom(before)))

	if next := f.clean(time.Hour); next < 59*time.Minute || next > time.Hour {
		t.Errorf("the next pass is after %s, want the time until the Secrets are one hour old", next)
	}
	f.wantSecret("unnamed", true)

	if next := f.clean(0); next != 0 {
		t.Errorf("the next pass is after %s, want none", next)
	}
	for _, name := range []string{"named", "new", "planning", "held", "applying", "last", "current", "registry", "other"} {
		f.wantSecret(name, true)
	}
	for _, name := range []string{"applied", "failed", "unnamed"} {
		f.wantSecret(name, false)
	}
}

// TestCleanerKeepsNewSecretWithSameName replaces the Secret after the cleaner
// read it.
func TestCleanerKeepsNewSecretWithSameName(t *testing.T) {
	t.Parallel()
	f := newCleaner(t)
	f.secret("prod-1")
	scheme, err := kube.NewScheme()
	f.must(err)
	base, err := client.NewWithWatch(restConfig, client.Options{Scheme: scheme})
	f.must(err)
	c := interceptor.NewClient(base, interceptor.Funcs{
		Delete: func(ctx context.Context, c client.WithWatch, o client.Object, opts ...client.DeleteOption) error {
			f.must(f.DeleteSecret(ctx, "prod-1"))
			f.secret("prod-1")
			return c.Delete(ctx, o, opts...)
		},
	})
	if next := f.cleanWith(c, 0); next <= 0 {
		t.Error("there is no other pass after a delete that lost against a newer Secret")
	}
	f.wantSecret("prod-1", true)
}

// TestCleanerSeesRunOfChangedContext makes the run and changes its Context
// between the two lists of the cleaner.
func TestCleanerSeesRunOfChangedContext(t *testing.T) {
	t.Parallel()
	f := newCleaner(t)
	f.secret("prod-1")
	f.secret("prod-2")
	name := func(secret string) {
		f.must(f.WriteContext(f.Context(), "prod", engine.ContextSpec{
			ID: "prod", Secret: secret, Blueprint: []byte(`{}`), Drift: engine.Drift{Action: "Report", Interval: time.Hour},
		}))
	}
	name("prod-1")
	scheme, err := kube.NewScheme()
	f.must(err)
	base, err := client.NewWithWatch(restConfig, client.Options{Scheme: scheme})
	f.must(err)
	lists := 0
	c := interceptor.NewClient(base, interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			// The first list is the one of the Secrets.
			if lists++; lists == 3 {
				f.run("prod-1", "prod-1", v1alpha1.RunPlanning)
				name("prod-2")
			}
			return c.List(ctx, list, opts...)
		},
	})
	f.cleanWith(c, 0)
	if lists != 3 {
		t.Errorf("the cleaner does %d lists, want 3", lists)
	}
	f.wantSecret("prod-1", true)
}
