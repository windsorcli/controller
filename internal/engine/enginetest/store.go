// Package enginetest has the tests that every adapter of the engine MUST pass.
// An adapter runs them from a test in its own package:
//
//	func TestStore(t *testing.T) {
//		enginetest.TestStore(t, func(t *testing.T) enginetest.StoreAdapter { ... })
//	}
//
// The tests use only names and values that Kubernetes accepts, and they make no
// assumption about how an adapter keeps its state. This package MUST NOT get
// into an image, which lint enforces.
package enginetest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"

	"github.com/windsorcli/controller/internal/engine"
)

// deadline is how long one test waits for an adapter that does not answer.
const deadline = 2 * time.Minute

// Author does the writes that the engine never does. In a cluster, windsor
// writes the contexts and the Secrets, and a user writes the approvals and can
// delete anything.
type Author interface {
	// WriteContext creates the context or replaces its spec.
	WriteContext(ctx context.Context, name string, spec engine.ContextSpec) error
	// DeleteContext returns when the context is gone.
	DeleteContext(ctx context.Context, name string) error
	// DeleteRun returns when the run is gone.
	DeleteRun(ctx context.Context, name string) error
	CreateSecret(ctx context.Context, name string, values engine.Values) error
	// DeleteSecret returns when the Secret is gone.
	DeleteSecret(ctx context.Context, name string) error
	CreateApproval(ctx context.Context, a engine.Approval) error
	// DeleteApproval returns when the approval is gone.
	DeleteApproval(ctx context.Context, name string) error
}

// StoreAdapter is the store to test.
type StoreAdapter struct {
	// Open returns a store that shares its state with each other one that Open
	// returned, as two instances of the controller do.
	Open   func() engine.Store
	Author Author
}

// storeTest is the state of one test.
type storeTest struct {
	*testing.T
	ctx    context.Context
	store  engine.Store
	other  engine.Store
	author Author
}

// TestStore runs the tests of [engine.Store]. The function open returns an
// adapter with no objects in it, and cleans up with t.Cleanup.
func TestStore(t *testing.T, open func(t *testing.T) StoreAdapter) {
	for _, test := range []struct {
		name string
		run  func(storeTest)
	}{
		{"missing objects are not found", missingObjects},
		{"a context keeps its spec", contextSpec},
		{"a context keeps its status", contextStatus},
		{"a status update does not change the spec of a context", contextStatusOnly},
		{"an update of a context from an old version fails", staleContext},
		{"a new spec makes an update of the status fail", staleAfterSpec},
		{"another context with the same name refuses the update", recreatedContext},
		{"contexts are in the order of their names", listContexts},
		{"a new run has its spec and no status", createRun},
		{"a second run with the same name fails", createRunTwice},
		{"a run copies the blueprint of a context", copiedBlueprint},
		{"a run keeps its status", runStatus},
		{"a status update does not change the spec of a run", runStatusOnly},
		{"an update of a run from an old version fails", staleRun},
		{"one of two updates at the same time succeeds", concurrentUpdates},
		{"one of two runs created at the same time succeeds", concurrentCreates},
		{"runs belong to the name of a context", listRuns},
		{"a run outlives its context", runWithoutContext},
		{"a change of a returned object does not change the stored one", copies},
		{"a Secret keeps its values", secretValues},
		{"another Secret with the same name has another UID", recreatedSecret},
		{"approvals belong to a run", approvals},
		{"a deleted run takes its approvals with it", deleteRun},
		{"a plan keeps its bytes", planBytes},
		{"a plan does not change", planOnce},
		{"a large plan is stored whole or refused with its size", largePlan},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), deadline)
			t.Cleanup(cancel)
			adapter := open(t)
			test.run(storeTest{T: t, ctx: ctx, store: adapter.Open(), other: adapter.Open(), author: adapter.Author})
		})
	}
}

func missingObjects(t storeTest) {
	_, err := t.store.Context(t.ctx, "missing")
	t.wantError(err, engine.ErrNotFound)
	_, err = t.store.Run(t.ctx, "missing")
	t.wantError(err, engine.ErrNotFound)
	_, err = t.store.Secret(t.ctx, "missing")
	t.wantError(err, engine.ErrNotFound)

	c := t.context("prod")
	t.must(t.author.DeleteContext(t.ctx, "prod"))
	_, err = t.store.UpdateContextStatus(t.ctx, c)
	t.wantError(err, engine.ErrNotFound)

	r := t.run("prod-1", c)
	ref, err := t.store.CreatePlan(t.ctx, r.Name, []byte("{}"))
	t.must(err)
	_, err = t.store.Plan(t.ctx, ref+"-missing")
	t.wantError(err, engine.ErrNotFound)
	t.must(t.author.DeleteRun(t.ctx, r.Name))
	_, err = t.store.UpdateRunStatus(t.ctx, r)
	t.wantError(err, engine.ErrNotFound)

	runs, err := t.store.Runs(t.ctx, "missing")
	t.must(err)
	t.wantEqual(len(runs), 0)
}

func contextSpec(t storeTest) {
	want := contextSpecExample()
	t.must(t.author.WriteContext(t.ctx, "prod", want))
	first, err := t.store.Context(t.ctx, "prod")
	t.must(err)
	t.wantSpec(first.Spec, want)
	t.wantEqual(first.Name, "prod")
	if first.UID == "" || first.Version == "" || first.Generation == 0 {
		t.Errorf("the context has the UID %q, the version %q, and the generation %d", first.UID, first.Version, first.Generation)
	}

	want.Prune = !want.Prune
	t.must(t.author.WriteContext(t.ctx, "prod", want))
	second, err := t.store.Context(t.ctx, "prod")
	t.must(err)
	t.wantSpec(second.Spec, want)
	t.wantEqual(second.UID, first.UID)
	if second.Generation <= first.Generation {
		t.Errorf("a new spec has the generation %d after %d", second.Generation, first.Generation)
	}
	if second.Version == first.Version {
		t.Error("a new spec has the same version")
	}
}

func contextStatus(t storeTest) {
	c := t.context("prod")
	c.Status = contextStatusExample()
	updated, err := t.store.UpdateContextStatus(t.ctx, c)
	t.must(err)
	t.wantEqual(updated.Status, c.Status)
	if updated.Version == c.Version {
		t.Error("the update gives the same version")
	}
	// Another instance sees the write as soon as it completed.
	read, err := t.other.Context(t.ctx, "prod")
	t.must(err)
	t.wantEqual(read, updated)
}

func contextStatusOnly(t storeTest) {
	c := t.context("prod")
	changed := c
	changed.Spec.ID = "other"
	changed.Status.CurrentRun = "prod-1"
	_, err := t.store.UpdateContextStatus(t.ctx, changed)
	t.must(err)
	read, err := t.store.Context(t.ctx, "prod")
	t.must(err)
	t.wantEqual(read.Spec, c.Spec)
	t.wantEqual(read.Generation, c.Generation)
	t.wantEqual(read.Status.CurrentRun, "prod-1")
}

func staleContext(t storeTest) {
	c := t.context("prod")
	first := c
	first.Status.CurrentRun = "first"
	_, err := t.store.UpdateContextStatus(t.ctx, first)
	t.must(err)
	second := c
	second.Status.CurrentRun = "second"
	_, err = t.other.UpdateContextStatus(t.ctx, second)
	t.wantError(err, engine.ErrConflict)
	read, err := t.store.Context(t.ctx, "prod")
	t.must(err)
	t.wantEqual(read.Status.CurrentRun, "first")
}

func staleAfterSpec(t storeTest) {
	c := t.context("prod")
	spec := contextSpecExample()
	spec.Prune = !spec.Prune
	t.must(t.author.WriteContext(t.ctx, "prod", spec))
	c.Status.ObservedGeneration = c.Generation
	_, err := t.store.UpdateContextStatus(t.ctx, c)
	t.wantError(err, engine.ErrConflict)
}

func recreatedContext(t storeTest) {
	c := t.context("prod")
	t.must(t.author.DeleteContext(t.ctx, "prod"))
	recreated := t.context("prod")
	if recreated.UID == c.UID {
		t.Error("two contexts have the same UID")
	}
	t.wantEqual(recreated.Status, engine.ContextStatus{})
	c.Status.CurrentRun = "prod-1"
	_, err := t.store.UpdateContextStatus(t.ctx, c)
	t.wantError(err, engine.ErrConflict)
}

func listContexts(t storeTest) {
	for _, name := range []string{"staging", "local", "prod"} {
		t.context(name)
	}
	contexts, err := t.other.Contexts(t.ctx)
	t.must(err)
	var names []string
	for _, c := range contexts {
		names = append(names, c.Name)
	}
	t.wantEqual(names, []string{"local", "prod", "staging"})
	read, err := t.store.Context(t.ctx, "local")
	t.must(err)
	t.wantEqual(contexts[0], read)
}

func createRun(t storeTest) {
	want := engine.Run{Name: "prod-1", Spec: runSpecExample(t.context("prod")), Status: runStatusExample()}
	created, err := t.store.CreateRun(t.ctx, want)
	t.must(err)
	t.wantEqual(created.Name, want.Name)
	t.wantSpec(created.Spec, want.Spec)
	t.wantEqual(created.Status, engine.RunStatus{})
	if created.Version == "" {
		t.Error("the run has no version")
	}
	read, err := t.other.Run(t.ctx, want.Name)
	t.must(err)
	t.wantEqual(read, created)

	// The version from CreateRun is good for an update.
	created.Status.Phase = engine.PhaseSuperseded
	_, err = t.store.UpdateRunStatus(t.ctx, created)
	t.must(err)
}

func createRunTwice(t storeTest) {
	c := t.context("prod")
	first := t.run("prod-1", c)
	second := engine.Run{Name: "prod-1", Spec: runSpecExample(c)}
	second.Spec.Input.ID = "other"
	_, err := t.other.CreateRun(t.ctx, second)
	t.wantError(err, engine.ErrExists)
	read, err := t.store.Run(t.ctx, "prod-1")
	t.must(err)
	t.wantEqual(read, first)
}

func copiedBlueprint(t storeTest) {
	r := t.run("prod-1", t.context("prod"))
	c, err := t.other.Context(t.ctx, "prod")
	t.must(err)
	read, err := t.other.Run(t.ctx, r.Name)
	t.must(err)
	if !bytes.Equal(c.Spec.Blueprint, read.Spec.Input.Blueprint) {
		t.Errorf("the context has the blueprint %s, and the run has %s", c.Spec.Blueprint, read.Spec.Input.Blueprint)
	}
}

func runStatus(t storeTest) {
	r := t.run("prod-1", t.context("prod"))
	r.Status = runStatusExample()
	updated, err := t.store.UpdateRunStatus(t.ctx, r)
	t.must(err)
	t.wantEqual(updated.Status, r.Status)
	if updated.Version == r.Version {
		t.Error("the update gives the same version")
	}
	read, err := t.other.Run(t.ctx, r.Name)
	t.must(err)
	t.wantEqual(read, updated)
}

func runStatusOnly(t storeTest) {
	r := t.run("prod-1", t.context("prod"))
	changed := r
	changed.Spec.Input.ID = "other"
	changed.Status.Phase = engine.PhasePlanning
	_, err := t.store.UpdateRunStatus(t.ctx, changed)
	t.must(err)
	read, err := t.store.Run(t.ctx, r.Name)
	t.must(err)
	t.wantEqual(read.Spec, r.Spec)
	t.wantEqual(read.Status.Phase, engine.PhasePlanning)
}

func staleRun(t storeTest) {
	r := t.run("prod-1", t.context("prod"))
	first := r
	first.Status.Phase = engine.PhasePlanning
	_, err := t.store.UpdateRunStatus(t.ctx, first)
	t.must(err)
	second := r
	second.Status.Phase = engine.PhaseSuperseded
	_, err = t.other.UpdateRunStatus(t.ctx, second)
	t.wantError(err, engine.ErrConflict)
	read, err := t.store.Run(t.ctx, r.Name)
	t.must(err)
	t.wantEqual(read.Status.Phase, engine.PhasePlanning)
}

func concurrentUpdates(t storeTest) {
	r := t.run("prod-1", t.context("prod"))
	t.oneSucceeds(engine.ErrConflict, func(i int, store engine.Store) error {
		changed := r
		changed.Status.PlanRef = fmt.Sprint("plan-", i)
		_, err := store.UpdateRunStatus(t.ctx, changed)
		return err
	})
}

func concurrentCreates(t storeTest) {
	c := t.context("prod")
	t.oneSucceeds(engine.ErrExists, func(_ int, store engine.Store) error {
		_, err := store.CreateRun(t.ctx, engine.Run{Name: "prod-1", Spec: runSpecExample(c)})
		return err
	})
}

func listRuns(t storeTest) {
	first := t.context("prod")
	t.run("prod-b", first)
	t.run("staging-a", t.context("staging"))
	t.must(t.author.DeleteContext(t.ctx, "prod"))
	t.run("prod-a", t.context("prod"))

	runs, err := t.other.Runs(t.ctx, "prod")
	t.must(err)
	var names []string
	for _, r := range runs {
		names = append(names, r.Name)
	}
	t.wantEqual(names, []string{"prod-a", "prod-b"})
	read, err := t.store.Run(t.ctx, "prod-a")
	t.must(err)
	t.wantEqual(runs[0], read)
}

func runWithoutContext(t storeTest) {
	r := t.run("prod-1", t.context("prod"))
	t.must(t.author.DeleteContext(t.ctx, "prod"))
	r.Status.Phase = engine.PhaseSuperseded
	_, err := t.store.UpdateRunStatus(t.ctx, r)
	t.must(err)
}

func copies(t storeTest) {
	c := t.context("prod")
	want := c.Spec.Removals[0].Name
	c.Spec.Removals[0].Name = "changed"
	read, err := t.store.Context(t.ctx, "prod")
	t.must(err)
	t.wantEqual(read.Spec.Removals[0].Name, want)

	r := t.run("prod-1", read)
	r.Status.Plan = &engine.CommandStatus{Name: "prod-1-plan"}
	_, err = t.store.UpdateRunStatus(t.ctx, r)
	t.must(err)
	r.Status.Plan.Name = "changed"
	stored, err := t.store.Run(t.ctx, r.Name)
	t.must(err)
	t.wantEqual(stored.Status.Plan.Name, "prod-1-plan")
}

func secretValues(t storeTest) {
	values := []byte(`{"schemaVersion":1,"secrets":[]}`)
	t.must(t.author.CreateSecret(t.ctx, "prod-secrets", values))
	secret, err := t.store.Secret(t.ctx, "prod-secrets")
	t.must(err)
	t.wantEqual(secret.Name, "prod-secrets")
	if !bytes.Equal(secret.Values, values) {
		t.Error("the Secret has other values")
	}
	if secret.UID == "" {
		t.Error("the Secret has no UID")
	}
}

func recreatedSecret(t storeTest) {
	values := []byte(`{"schemaVersion":1,"secrets":[]}`)
	t.must(t.author.CreateSecret(t.ctx, "prod-secrets", values))
	first, err := t.store.Secret(t.ctx, "prod-secrets")
	t.must(err)
	t.must(t.author.DeleteSecret(t.ctx, "prod-secrets"))
	_, err = t.store.Secret(t.ctx, "prod-secrets")
	t.wantError(err, engine.ErrNotFound)
	t.must(t.author.CreateSecret(t.ctx, "prod-secrets", values))
	second, err := t.store.Secret(t.ctx, "prod-secrets")
	t.must(err)
	if first.UID == second.UID {
		t.Error("two Secrets have the same UID")
	}
}

func approvals(t storeTest) {
	c := t.context("prod")
	t.run("prod-1", c)
	t.run("prod-2", c)
	want := []engine.Approval{
		{Name: "a", Run: "prod-1", PlanDigest: exampleDigest("a"), ApprovedBy: "first@example.com"},
		{Name: "c", Run: "prod-1", PlanDigest: exampleDigest("c"), ApprovedBy: "second@example.com"},
	}
	t.must(t.author.CreateApproval(t.ctx, want[1]))
	t.must(t.author.CreateApproval(t.ctx, engine.Approval{
		Name: "b", Run: "prod-2", PlanDigest: exampleDigest("b"), ApprovedBy: "first@example.com",
	}))
	t.must(t.author.CreateApproval(t.ctx, want[0]))
	for _, s := range []engine.Store{t.store, t.other} {
		got, err := s.Approvals(t.ctx, "prod-1")
		t.must(err)
		t.wantEqual(got, want)
	}
	t.must(t.author.DeleteApproval(t.ctx, "a"))
	got, err := t.store.Approvals(t.ctx, "prod-1")
	t.must(err)
	t.wantEqual(got, want[1:])
}

// deleteRun deletes a run with a plan and an approval, and then deletes it again.
// The plan MAY stay for some time, so the test does not look for it.
func deleteRun(t storeTest) {
	c := t.context("prod")
	for i, name := range []string{"prod-1", "prod-2"} {
		t.run(name, c)
		_, err := t.store.CreatePlan(t.ctx, name, []byte("{}"))
		t.must(err)
		t.must(t.author.CreateApproval(t.ctx, engine.Approval{
			Name: "approval-" + name, Run: name, PlanDigest: exampleDigest(strconv.Itoa(i)), ApprovedBy: "first@example.com",
		}))
	}
	t.must(t.store.DeleteRun(t.ctx, "prod-1"))
	t.must(t.other.DeleteRun(t.ctx, "prod-1"))
	for _, s := range []engine.Store{t.store, t.other} {
		_, err := s.Run(t.ctx, "prod-1")
		t.wantError(err, engine.ErrNotFound)
		runs, err := s.Runs(t.ctx, "prod")
		t.must(err)
		if len(runs) != 1 || runs[0].Name != "prod-2" {
			t.Errorf("the runs after the delete are %+v, want only prod-2", runs)
		}
		for name, want := range map[string]int{"prod-1": 0, "prod-2": 1} {
			got, err := s.Approvals(t.ctx, name)
			t.must(err)
			if len(got) != want {
				t.Errorf("run %s has the approvals %+v, want %d", name, got, want)
			}
		}
	}
}

func planBytes(t storeTest) {
	r := t.run("prod-1", t.context("prod"))
	// The digest of a plan covers its bytes, so the spaces and the order of the
	// fields stay.
	document := []byte("{ \"z\": 1,\n\t\"a\": \"<\u00e9>\" }\n")
	ref, err := t.store.CreatePlan(t.ctx, r.Name, document)
	t.must(err)
	read, err := t.other.Plan(t.ctx, ref)
	t.must(err)
	if !bytes.Equal(read, document) {
		t.Errorf("the plan is %q, want %q", read, document)
	}
}

func planOnce(t storeTest) {
	c := t.context("prod")
	r := t.run("prod-1", c)
	first, err := t.store.CreatePlan(t.ctx, r.Name, []byte(`{"plan":1}`))
	t.must(err)
	again, err := t.other.CreatePlan(t.ctx, r.Name, []byte(`{"plan":1}`))
	t.must(err)
	t.wantEqual(again, first)
	_, err = t.other.CreatePlan(t.ctx, r.Name, []byte(`{"plan":2}`))
	t.wantError(err, engine.ErrExists)
	read, err := t.store.Plan(t.ctx, first)
	t.must(err)
	t.wantEqual(string(read), `{"plan":1}`)

	other, err := t.store.CreatePlan(t.ctx, t.run("prod-2", c).Name, []byte(`{"plan":2}`))
	t.must(err)
	if other == first {
		t.Error("the plans of two runs have the same name")
	}
}

func largePlan(t storeTest) {
	r := t.run("prod-1", t.context("prod"))
	// Random text does not get smaller when an adapter compresses it.
	source := rand.New(rand.NewPCG(1, 2)) //nolint:gosec // The text is not a secret.
	const letters = "0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ-_"
	document := make([]byte, 4<<20)
	for i := range document {
		document[i] = letters[source.IntN(len(letters))]
	}
	ref, err := t.store.CreatePlan(t.ctx, r.Name, document)
	var tooLarge *engine.TooLargeError
	switch {
	case errors.As(err, &tooLarge):
		t.wantEqual(tooLarge.Size, len(document))
		if tooLarge.Limit <= 0 || tooLarge.Limit >= tooLarge.Size {
			t.Errorf("the limit is %d for a plan of %d bytes", tooLarge.Limit, tooLarge.Size)
		}
	case err != nil:
		t.Fatal(err)
	default:
		read, err := t.store.Plan(t.ctx, ref)
		t.must(err)
		if !bytes.Equal(read, document) {
			t.Error("the plan has other bytes")
		}
	}
}

// oneSucceeds calls the function several times at once and wants one success and
// the error from every other call.
func (t storeTest) oneSucceeds(want error, call func(i int, store engine.Store) error) {
	t.Helper()
	const calls = 8
	errs := make([]error, calls)
	begin := make(chan struct{})
	var group sync.WaitGroup
	for i := range calls {
		store := t.store
		if i%2 == 1 {
			store = t.other
		}
		group.Go(func() {
			<-begin
			errs[i] = call(i, store)
		})
	}
	close(begin)
	group.Wait()
	succeeded := 0
	for _, err := range errs {
		if err == nil {
			succeeded++
			continue
		}
		t.wantError(err, want)
	}
	t.wantEqual(succeeded, 1)
}

// context writes a context with the name and reads it.
func (t storeTest) context(name string) engine.Context {
	t.Helper()
	t.must(t.author.WriteContext(t.ctx, name, contextSpecExample()))
	c, err := t.store.Context(t.ctx, name)
	t.must(err)
	return c
}

// run creates a run of the context.
func (t storeTest) run(name string, c engine.Context) engine.Run {
	t.Helper()
	r, err := t.store.CreateRun(t.ctx, engine.Run{Name: name, Spec: runSpecExample(c)})
	t.must(err)
	return r
}

func (t storeTest) must(err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func (t storeTest) wantError(err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Errorf("the error is %v, want %v", err, want)
	}
}

func (t storeTest) wantEqual(got, want any) {
	t.Helper()
	if diff := cmp.Diff(want, got, cmpopts.EquateEmpty()); diff != "" {
		t.Errorf("unexpected value (-want +got):\n%s", diff)
	}
}

// wantSpec compares two specs. An adapter can change the layout of a blueprint,
// so the comparison looks at its JSON value.
func (t storeTest) wantSpec(got, want any) {
	t.Helper()
	sameJSON := cmp.Comparer(func(a, b json.RawMessage) bool {
		var x, y any
		return json.Unmarshal(a, &x) == nil && json.Unmarshal(b, &y) == nil && cmp.Equal(x, y)
	})
	if diff := cmp.Diff(want, got, cmpopts.EquateEmpty(), sameJSON); diff != "" {
		t.Errorf("unexpected spec (-want +got):\n%s", diff)
	}
}

func exampleDigest(hexDigit string) string {
	return "sha256:" + strings.Repeat(hexDigit, 64)
}

func contextSpecExample() engine.ContextSpec {
	return engine.ContextSpec{
		ID: "w1a2b3c4",
		Blueprint: json.RawMessage(`{
			"sources": [{"name": "core", "url": "oci://ghcr.io/windsorcli/core:v0.10.0", "digest": "` + exampleDigest("a") + `"}],
			"kustomize": [{"name": "dns", "path": "dns", "source": "core"}]
		}`),
		Secret:   "prod-secrets",
		Prune:    true,
		Removals: []engine.ObjectReference{{Group: "apps", Kind: "Deployment", Namespace: "system-dns", Name: "coredns"}},
		Origin:   &engine.Origin{Windsor: "v0.10.0", Commit: strings.Repeat("a", 40)},
		Suspend:  true,
		Drift:    engine.Drift{Action: "Repair", Interval: time.Hour, MaxChanges: 5, MaxRepairs: 3},
	}
}

func contextStatusExample() engine.ContextStatus {
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	object := engine.ObjectReference{Kind: "ConfigMap", Namespace: "system-dns", Name: "coredns"}
	return engine.ContextStatus{
		ObservedGeneration: 1,
		Conditions: []engine.Condition{{
			Type: engine.ConditionReady, Status: engine.StatusTrue, ObservedGeneration: 1,
			LastTransitionTime: at, Reason: engine.ReasonApplied, Message: "windsor applied the plan",
		}},
		Blueprint:  "core:v0.10.0",
		CurrentRun: "prod-1",
		LastApplied: &engine.LastApplied{Run: "prod-1", Time: at, Sources: []engine.AppliedSource{{
			Name: "core", URL: "oci://ghcr.io/windsorcli/core:v0.10.0", Digest: exampleDigest("a"),
		}}},
		Drift:             &engine.DriftStatus{Count: 1, Objects: []engine.ObjectReference{object}, CheckedAt: at},
		Orphans:           []engine.ObjectName{{Namespace: "system-gitops", Name: "old"}},
		DeletesNotChecked: []string{"dns"},
	}
}

func runSpecExample(c engine.Context) engine.RunSpec {
	return engine.RunSpec{
		Context: engine.ContextReference{Name: c.Name, UID: c.UID, Generation: c.Generation},
		Trigger: engine.TriggerHandoff,
		RetryOf: "prod-0",
		Input: engine.RunInput{
			ID:              c.Spec.ID,
			Blueprint:       c.Spec.Blueprint,
			Secret:          &engine.SecretReference{Name: "prod-secrets", UID: "0c7d1a4e-0000-4000-8000-000000000000"},
			Prune:           c.Spec.Prune,
			Removals:        c.Spec.Removals,
			PreviousSecrets: []engine.ObjectName{{Namespace: "system-dns", Name: "token"}},
			Origin:          c.Spec.Origin,
		},
	}
}

func runStatusExample() engine.RunStatus {
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	changed := true
	object := engine.ObjectReference{Group: "apps", Kind: "Deployment", Namespace: "system-dns", Name: "coredns"}
	return engine.RunStatus{
		Phase: engine.PhaseFailed,
		Conditions: []engine.Condition{{
			Type: engine.ConditionReady, Status: engine.StatusFalse,
			LastTransitionTime: at, Reason: engine.ReasonApplyFailed, Message: "NotReady: coredns is not ready",
		}},
		Secrets:    []engine.ObjectName{{Namespace: "system-dns", Name: "token"}},
		PlanDigest: exampleDigest("b"),
		PlanRef:    "prod-1-plan",
		Changes:    &engine.ChangeCounts{Create: 1, Change: 2, Delete: 3, Unknown: 4},
		Holds: []engine.Hold{{
			Reason: engine.HoldDeleteNotShown, Message: "windsor did not show this delete",
			Object: &object, Cascades: true, Recreate: true,
		}, {
			Reason: engine.HoldDeleteNotShown, Message: "windsor did not show this delete",
			Object: &engine.ObjectReference{Kind: "Namespace", Name: "apps"}, Cascades: true,
		}, {
			Reason: engine.HoldSourceChanged, Message: "the source core has another digest",
		}},
		Approval: &engine.ApprovalRecord{Name: "a", ApprovedBy: "first@example.com"},
		Plan: &engine.CommandStatus{
			Name: "prod-1-plan", UID: "0c7d1a4e-0000-4000-8000-000000000001", InputGivenAt: at,
			Outcome: &engine.Outcome{
				Digest: exampleDigest("c"), Result: engine.ResultSucceeded, WindsorVersion: "v0.10.0",
				StartedAt: at, FinishedAt: at.Add(time.Minute),
			},
		},
		Apply: &engine.CommandStatus{
			Name: "prod-1-apply", UID: "0c7d1a4e-0000-4000-8000-000000000002", InputGivenAt: at,
			Outcome: &engine.Outcome{
				Digest: exampleDigest("d"), Result: engine.ResultFailed, WindsorVersion: "v0.10.0",
				ClusterChanged: &changed, StartedAt: at, FinishedAt: at.Add(time.Minute),
				Error: &engine.OutcomeError{Class: "NotReady", Message: "coredns is not ready", Retryable: true, Object: &object},
			},
		},
		StartedAt:  at,
		FinishedAt: at.Add(2 * time.Minute),
	}
}
