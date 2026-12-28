// Package memory is a [engine.Store] for tests that keeps everything in memory.
// It MUST NOT get into an image, which lint enforces.
package memory

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"sync"

	"github.com/windsorcli/controller/internal/engine"
)

// Store is a store in memory. It also has the writes that windsor and a user do.
// The zero value is not usable: call [New].
type Store struct {
	planLimit int

	mu        sync.Mutex
	last      int
	contexts  map[string]engine.Context
	runs      map[string]engine.Run
	secrets   map[string]engine.Secret
	approvals map[string]engine.Approval
	plans     map[string][]byte
}

var _ engine.Store = (*Store)(nil)

// New returns an empty store. A plan document above planLimit bytes is an
// [engine.TooLargeError]. Zero means no limit.
func New(planLimit int) *Store {
	return &Store{
		planLimit: planLimit,
		contexts:  map[string]engine.Context{},
		runs:      map[string]engine.Run{},
		secrets:   map[string]engine.Secret{},
		approvals: map[string]engine.Approval{},
		plans:     map[string][]byte{},
	}
}

// next returns a value that no other object or version has.
func (s *Store) next() string {
	s.last++
	return strconv.Itoa(s.last)
}

// Context implements [engine.Store].
func (s *Store) Context(_ context.Context, name string) (engine.Context, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.contexts[name]
	if !ok {
		return engine.Context{}, fmt.Errorf("context %s: %w", name, engine.ErrNotFound)
	}
	return clone(c), nil
}

// Contexts implements [engine.Store].
func (s *Store) Contexts(context.Context) ([]engine.Context, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var list []engine.Context
	for _, name := range slices.Sorted(maps.Keys(s.contexts)) {
		list = append(list, clone(s.contexts[name]))
	}
	return list, nil
}

// UpdateContextStatus implements [engine.Store].
func (s *Store) UpdateContextStatus(_ context.Context, c engine.Context) (engine.Context, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	stored, ok := s.contexts[c.Name]
	switch {
	case !ok:
		return engine.Context{}, fmt.Errorf("context %s: %w", c.Name, engine.ErrNotFound)
	case stored.UID != c.UID || stored.Version != c.Version:
		return engine.Context{}, fmt.Errorf("context %s: %w", c.Name, engine.ErrConflict)
	}
	stored.Status = clone(c).Status
	stored.Version = s.next()
	s.contexts[c.Name] = stored
	return clone(stored), nil
}

// CreateRun implements [engine.Store].
func (s *Store) CreateRun(_ context.Context, r engine.Run) (engine.Run, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.runs[r.Name]; ok {
		return engine.Run{}, fmt.Errorf("run %s: %w", r.Name, engine.ErrExists)
	}
	stored := engine.Run{Name: r.Name, Version: s.next(), Spec: clone(r).Spec}
	s.runs[r.Name] = stored
	return clone(stored), nil
}

// Run implements [engine.Store].
func (s *Store) Run(_ context.Context, name string) (engine.Run, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.runs[name]
	if !ok {
		return engine.Run{}, fmt.Errorf("run %s: %w", name, engine.ErrNotFound)
	}
	return clone(r), nil
}

// Runs implements [engine.Store].
func (s *Store) Runs(_ context.Context, contextName string) ([]engine.Run, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var list []engine.Run
	for _, name := range slices.Sorted(maps.Keys(s.runs)) {
		if r := s.runs[name]; r.Spec.Context.Name == contextName {
			list = append(list, clone(r))
		}
	}
	return list, nil
}

// UpdateRunStatus implements [engine.Store].
func (s *Store) UpdateRunStatus(_ context.Context, r engine.Run) (engine.Run, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	stored, ok := s.runs[r.Name]
	switch {
	case !ok:
		return engine.Run{}, fmt.Errorf("run %s: %w", r.Name, engine.ErrNotFound)
	case stored.Version != r.Version:
		return engine.Run{}, fmt.Errorf("run %s: %w", r.Name, engine.ErrConflict)
	}
	stored.Status = clone(r).Status
	stored.Version = s.next()
	s.runs[r.Name] = stored
	return clone(stored), nil
}

// Approvals implements [engine.Store].
func (s *Store) Approvals(_ context.Context, run string) ([]engine.Approval, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var list []engine.Approval
	for _, a := range s.approvals {
		if a.Run == run {
			list = append(list, a)
		}
	}
	slices.SortFunc(list, func(a, b engine.Approval) int { return cmp.Compare(a.Name, b.Name) })
	return list, nil
}

// Secret implements [engine.Store].
func (s *Store) Secret(_ context.Context, name string) (engine.Secret, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	secret, ok := s.secrets[name]
	if !ok {
		return engine.Secret{}, fmt.Errorf("secret %s: %w", name, engine.ErrNotFound)
	}
	secret.Values = bytes.Clone(secret.Values)
	return secret, nil
}

// CreatePlan implements [engine.Store].
func (s *Store) CreatePlan(_ context.Context, run string, document []byte) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.planLimit > 0 && len(document) > s.planLimit {
		return "", &engine.TooLargeError{Size: len(document), Limit: s.planLimit}
	}
	ref := run + "-plan"
	if stored, ok := s.plans[ref]; ok && !bytes.Equal(stored, document) {
		return "", fmt.Errorf("plan %s: %w", ref, engine.ErrExists)
	}
	s.plans[ref] = bytes.Clone(document)
	return ref, nil
}

// Plan implements [engine.Store].
func (s *Store) Plan(_ context.Context, ref string) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	document, ok := s.plans[ref]
	if !ok {
		return nil, fmt.Errorf("plan %s: %w", ref, engine.ErrNotFound)
	}
	return bytes.Clone(document), nil
}

// WriteContext creates the context, or changes its spec, as windsor does. The
// spec that is already stored changes nothing.
func (s *Store) WriteContext(_ context.Context, name string, spec engine.ContextSpec) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	spec = clone(engine.Context{Spec: spec}).Spec
	c, ok := s.contexts[name]
	switch {
	case !ok:
		c = engine.Context{Name: name, UID: s.next()}
	case reflect.DeepEqual(c.Spec, spec):
		return nil
	}
	c.Spec = spec
	c.Generation++
	c.Version = s.next()
	s.contexts[name] = c
	return nil
}

// DeleteContext deletes the context and leaves its runs.
func (s *Store) DeleteContext(_ context.Context, name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.contexts, name)
	return nil
}

// DeleteRun implements [engine.Store]. The plan stays, as it does for a while
// when a garbage collector deletes it.
func (s *Store) DeleteRun(_ context.Context, name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.runs, name)
	maps.DeleteFunc(s.approvals, func(_ string, a engine.Approval) bool { return a.Run == name })
	return nil
}

// CreateSecret creates a handoff Secret.
func (s *Store) CreateSecret(_ context.Context, name string, values engine.Values) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.secrets[name]; ok {
		return fmt.Errorf("secret %s: %w", name, engine.ErrExists)
	}
	s.secrets[name] = engine.Secret{Name: name, UID: s.next(), Values: bytes.Clone(values)}
	return nil
}

// DeleteSecret deletes a handoff Secret.
func (s *Store) DeleteSecret(_ context.Context, name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.secrets, name)
	return nil
}

// CreateApproval creates an approval.
func (s *Store) CreateApproval(_ context.Context, a engine.Approval) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.approvals[a.Name]; ok {
		return fmt.Errorf("approval %s: %w", a.Name, engine.ErrExists)
	}
	s.approvals[a.Name] = a
	return nil
}

// DeleteApproval deletes an approval.
func (s *Store) DeleteApproval(_ context.Context, name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.approvals, name)
	return nil
}

// Dump returns every stored context, run, and approval as JSON. A test searches
// it for values that MUST NOT be stored.
func (s *Store) Dump() ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return json.Marshal([]any{s.contexts, s.runs, s.approvals})
}

// clone returns a deep copy. A context and a run have a JSON form with every
// field, and a secret value in one of them has none, so the copy panics.
func clone[T engine.Context | engine.Run](v T) T {
	data, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	var copied T
	if err := json.Unmarshal(data, &copied); err != nil {
		panic(err)
	}
	return copied
}
