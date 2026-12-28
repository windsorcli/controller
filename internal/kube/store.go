package kube

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/windsorcli/controller/api/v1alpha1"
	"github.com/windsorcli/controller/internal/engine"
)

const (
	// handoffLabel is on every Secret that windsor hands off. The controller reads
	// the content of no other Secret for a run.
	handoffLabel = "windsorcli.dev/handoff"
	secretsKey   = "secrets.json"

	planKey = "plan.json.gz"
	// planLimit is the largest compressed plan that a ConfigMap can hold.
	planLimit = corev1.MaxSecretSize
)

// Store keeps the state of the engine in the custom resources, the handoff
// Secrets, and one ConfigMap for each plan.
type Store struct {
	client    client.Client
	namespace string
	events    record.EventRecorder
}

var _ engine.Store = (*Store)(nil)

// NewStore returns the store of one namespace. The client MUST read from the API
// server and not from a cache, because the engine decides from what it reads
// whether a command already started.
func NewStore(c client.Client, namespace string) *Store {
	return &Store{client: c, namespace: namespace}
}

// Context implements [engine.Store].
func (s *Store) Context(ctx context.Context, name string) (engine.Context, error) {
	var c v1alpha1.Context
	if err := s.client.Get(ctx, s.key(name), &c); err != nil {
		return engine.Context{}, storeError(err, "read the context %s", name)
	}
	return contextToEngine(&c)
}

// Contexts implements [engine.Store].
func (s *Store) Contexts(ctx context.Context) ([]engine.Context, error) {
	var list v1alpha1.ContextList
	if err := s.client.List(ctx, &list, client.InNamespace(s.namespace)); err != nil {
		return nil, storeError(err, "list the contexts")
	}
	contexts := make([]engine.Context, 0, len(list.Items))
	for i := range list.Items {
		c, err := contextToEngine(&list.Items[i])
		if err != nil {
			return nil, err
		}
		contexts = append(contexts, c)
	}
	slices.SortFunc(contexts, func(a, b engine.Context) int { return strings.Compare(a.Name, b.Name) })
	return contexts, nil
}

// UpdateContextStatus implements [engine.Store].
func (s *Store) UpdateContextStatus(ctx context.Context, c engine.Context) (engine.Context, error) {
	var current v1alpha1.Context
	if err := s.client.Get(ctx, s.key(c.Name), &current); err != nil {
		return engine.Context{}, storeError(err, "read the context %s", c.Name)
	}
	if current.ResourceVersion != c.Version || string(current.UID) != c.UID {
		return engine.Context{}, fmt.Errorf("update the status of the context %s: %w", c.Name, engine.ErrConflict)
	}
	before := current.DeepCopy()
	current.Status = contextStatusFromEngine(c.Status)
	if err := s.client.Status().Patch(ctx, &current, lockedPatch(before)); err != nil {
		return engine.Context{}, storeError(err, "update the status of the context %s", c.Name)
	}
	return contextToEngine(&current)
}

// CreateRun implements [engine.Store].
func (s *Store) CreateRun(ctx context.Context, r engine.Run) (engine.Run, error) {
	spec, err := runSpecFromEngine(r.Spec)
	if err != nil {
		return engine.Run{}, fmt.Errorf("create the run %s: %w", r.Name, err)
	}
	run := &v1alpha1.Run{
		ObjectMeta: metav1.ObjectMeta{Namespace: s.namespace, Name: r.Name},
		Spec:       spec,
	}
	if err := s.client.Create(ctx, run); err != nil {
		return engine.Run{}, storeError(err, "create the run %s", r.Name)
	}
	return runToEngine(run)
}

// Run implements [engine.Store].
func (s *Store) Run(ctx context.Context, name string) (engine.Run, error) {
	var r v1alpha1.Run
	if err := s.client.Get(ctx, s.key(name), &r); err != nil {
		return engine.Run{}, storeError(err, "read the run %s", name)
	}
	return runToEngine(&r)
}

// Runs implements [engine.Store].
func (s *Store) Runs(ctx context.Context, contextName string) ([]engine.Run, error) {
	var list v1alpha1.RunList
	if err := s.client.List(ctx, &list, client.InNamespace(s.namespace)); err != nil {
		return nil, storeError(err, "list the runs")
	}
	var runs []engine.Run
	for i := range list.Items {
		if list.Items[i].Spec.ContextRef.Name != contextName {
			continue
		}
		r, err := runToEngine(&list.Items[i])
		if err != nil {
			return nil, err
		}
		runs = append(runs, r)
	}
	slices.SortFunc(runs, func(a, b engine.Run) int { return strings.Compare(a.Name, b.Name) })
	return runs, nil
}

// UpdateRunStatus implements [engine.Store].
func (s *Store) UpdateRunStatus(ctx context.Context, r engine.Run) (engine.Run, error) {
	var current v1alpha1.Run
	if err := s.client.Get(ctx, s.key(r.Name), &current); err != nil {
		return engine.Run{}, storeError(err, "read the run %s", r.Name)
	}
	if current.ResourceVersion != r.Version {
		return engine.Run{}, fmt.Errorf("update the status of the run %s: %w", r.Name, engine.ErrConflict)
	}
	before := current.DeepCopy()
	current.Status = runStatusFromEngine(r.Status)
	if err := s.client.Status().Patch(ctx, &current, lockedPatch(before)); err != nil {
		return engine.Run{}, storeError(err, "update the status of the run %s", r.Name)
	}
	s.announce(before, &current)
	return runToEngine(&current)
}

// DeleteRun implements [engine.Store]. It deletes the approvals first, so that a
// call after an error finds them again. The garbage collector deletes the plan
// and the Jobs, which the run owns.
func (s *Store) DeleteRun(ctx context.Context, name string) error {
	var approvals v1alpha1.ApprovalList
	if err := s.client.List(ctx, &approvals, client.InNamespace(s.namespace)); err != nil {
		return storeError(err, "list the approvals")
	}
	for i := range approvals.Items {
		if approvals.Items[i].Spec.RunRef.Name != name {
			continue
		}
		if err := client.IgnoreNotFound(s.client.Delete(ctx, &approvals.Items[i])); err != nil {
			return storeError(err, "delete the approval %s", approvals.Items[i].Name)
		}
	}
	run := &v1alpha1.Run{ObjectMeta: metav1.ObjectMeta{Namespace: s.namespace, Name: name}}
	err := s.client.Delete(ctx, run, client.PropagationPolicy(metav1.DeletePropagationBackground))
	if client.IgnoreNotFound(err) != nil {
		return storeError(err, "delete the run %s", name)
	}
	return nil
}

// Approvals implements [engine.Store].
func (s *Store) Approvals(ctx context.Context, run string) ([]engine.Approval, error) {
	var list v1alpha1.ApprovalList
	if err := s.client.List(ctx, &list, client.InNamespace(s.namespace)); err != nil {
		return nil, storeError(err, "list the approvals")
	}
	var approvals []engine.Approval
	for i := range list.Items {
		if list.Items[i].Spec.RunRef.Name == run {
			approvals = append(approvals, approvalToEngine(&list.Items[i]))
		}
	}
	slices.SortFunc(approvals, func(a, b engine.Approval) int { return strings.Compare(a.Name, b.Name) })
	return approvals, nil
}

// Secret implements [engine.Store]. A Secret without the handoff label is not
// found, so that a context cannot send another Secret of the namespace to a
// Job.
func (s *Store) Secret(ctx context.Context, name string) (engine.Secret, error) {
	var secret corev1.Secret
	if err := s.client.Get(ctx, s.key(name), &secret); err != nil {
		return engine.Secret{}, storeError(err, "read the Secret %s", name)
	}
	if secret.Labels[handoffLabel] != "true" {
		return engine.Secret{}, fmt.Errorf("the Secret %s has no label %s=true: %w", name, handoffLabel, engine.ErrNotFound)
	}
	values, ok := secret.Data[secretsKey]
	if !ok {
		return engine.Secret{}, fmt.Errorf("the Secret %s has no key %s: %w", name, secretsKey, engine.ErrNotFound)
	}
	return engine.Secret{Name: name, UID: string(secret.UID), Values: values}, nil
}

// CreatePlan implements [engine.Store]. It writes the compressed plan to an
// immutable ConfigMap that the garbage collector deletes with the run. The
// limit applies to the compressed plan, and the error has the size of the plan
// itself.
func (s *Store) CreatePlan(ctx context.Context, run string, document []byte) (string, error) {
	name := run + "-plan"
	compressed, err := compress(document)
	if err != nil {
		return "", fmt.Errorf("compress the plan of the run %s: %w", run, err)
	}
	if len(compressed) > planLimit {
		return "", &engine.TooLargeError{Size: len(document), Limit: planLimit}
	}
	var owner v1alpha1.Run
	if err := s.client.Get(ctx, s.key(run), &owner); err != nil {
		return "", storeError(err, "read the run %s", run)
	}
	immutable := true
	err = s.client.Create(ctx, &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:       s.namespace,
			Name:            name,
			Labels:          map[string]string{runLabel: run},
			OwnerReferences: []metav1.OwnerReference{ownedBy(&owner)},
		},
		Immutable:  &immutable,
		BinaryData: map[string][]byte{planKey: compressed},
	})
	if !apierrors.IsAlreadyExists(err) {
		return name, storeError(err, "store the plan of the run %s", run)
	}
	stored, err := s.Plan(ctx, name)
	if err != nil {
		return "", err
	}
	if !bytes.Equal(stored, document) {
		return "", fmt.Errorf("the run %s has another plan: %w", run, engine.ErrExists)
	}
	return name, nil
}

// Plan implements [engine.Store].
func (s *Store) Plan(ctx context.Context, ref string) ([]byte, error) {
	var stored corev1.ConfigMap
	if err := s.client.Get(ctx, s.key(ref), &stored); err != nil {
		return nil, storeError(err, "read the plan %s", ref)
	}
	compressed, ok := stored.BinaryData[planKey]
	if !ok {
		return nil, fmt.Errorf("the ConfigMap %s has no key %s: %w", ref, planKey, engine.ErrNotFound)
	}
	document, err := decompress(compressed)
	if err != nil {
		return nil, fmt.Errorf("decompress the plan %s: %w", ref, err)
	}
	return document, nil
}

func (s *Store) key(name string) client.ObjectKey {
	return client.ObjectKey{Namespace: s.namespace, Name: name}
}

// lockedPatch returns a patch that the API server refuses when the object
// changed after it was read.
func lockedPatch(before client.Object) client.Patch {
	return client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})
}

// ownedBy returns the reference that makes the garbage collector delete an
// object after its run.
func ownedBy(run *v1alpha1.Run) metav1.OwnerReference {
	return metav1.OwnerReference{
		APIVersion: v1alpha1.GroupVersion.String(),
		Kind:       "Run",
		Name:       run.Name,
		UID:        run.UID,
	}
}

// storeError adds what failed to an error of the API server, and wraps the
// error of the engine that has the same meaning.
func storeError(err error, format string, args ...any) error {
	if err == nil {
		return nil
	}
	what := fmt.Sprintf(format, args...)
	for _, known := range []struct {
		is  func(error) bool
		err error
	}{
		{apierrors.IsNotFound, engine.ErrNotFound},
		{apierrors.IsConflict, engine.ErrConflict},
		{apierrors.IsAlreadyExists, engine.ErrExists},
	} {
		if known.is(err) {
			return fmt.Errorf("%s: %w", what, known.err)
		}
	}
	return fmt.Errorf("%s: %w", what, err)
}

func compress(document []byte) ([]byte, error) {
	var out bytes.Buffer
	w, err := gzip.NewWriterLevel(&out, gzip.BestCompression)
	if err != nil {
		return nil, err
	}
	if _, err := w.Write(document); err != nil {
		return nil, err
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

func decompress(compressed []byte) (document []byte, err error) {
	r, err := gzip.NewReader(bytes.NewReader(compressed))
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, r.Close()) }()
	return io.ReadAll(r)
}
