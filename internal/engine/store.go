package engine

import (
	"context"
	"errors"
	"fmt"
)

var (
	// ErrNotFound means that the object does not exist.
	ErrNotFound = errors.New("not found")
	// ErrExists means that another object has the name.
	ErrExists = errors.New("already exists")
	// ErrConflict means that the object changed after the caller read it.
	ErrConflict = errors.New("changed since it was read")
)

// TooLargeError means that a store cannot hold a plan document.
type TooLargeError struct {
	Size  int
	Limit int
}

func (e *TooLargeError) Error() string {
	return fmt.Sprintf("the plan has %d bytes, and the limit is %d", e.Size, e.Limit)
}

// Store holds contexts, runs, approvals, handoff Secrets, and plans. It has only
// what the engine does with each: windsor writes the contexts and the Secrets,
// and a user writes the approvals.
//
// A Store MUST meet these rules:
//
//   - A read shows every write that completed before the read began, from any
//     instance. A cache that lags behind does not.
//   - Each write of an object, also of its spec, changes its Version. The value
//     has no other meaning.
//   - An update compares the Version that the caller read, and fails with
//     [ErrConflict] when the object changed or when another object has its name.
//     Of two updates from one version, one succeeds.
//   - The caller may change what it passed or received with no effect on the
//     stored object.
//   - A blueprint that the engine copies from a context into a run has the same
//     bytes in both when it reads them again.
//   - An error has no secret value in it.
//
// Times keep at least the precision of a second.
type Store interface {
	// Context returns one context, or ErrNotFound.
	Context(ctx context.Context, name string) (Context, error)
	// Contexts returns every context, in the order of the names.
	Contexts(ctx context.Context) ([]Context, error)
	// UpdateContextStatus stores the status and ignores a change of the spec. It
	// returns the stored context with its new version. A context that no longer
	// exists is ErrNotFound.
	UpdateContextStatus(ctx context.Context, c Context) (Context, error)

	// CreateRun stores a run with an empty status, and returns it with its
	// version. When a run has the name, the error is ErrExists.
	CreateRun(ctx context.Context, r Run) (Run, error)
	// Run returns one run, or ErrNotFound.
	Run(ctx context.Context, name string) (Run, error)
	// Runs returns the runs of every context that had the name, in the order of
	// the names of the runs.
	Runs(ctx context.Context, contextName string) ([]Run, error)
	// UpdateRunStatus stores the status and ignores a change of the spec. It
	// returns the stored run with its new version. A run that no longer exists is
	// ErrNotFound.
	UpdateRunStatus(ctx context.Context, r Run) (Run, error)

	// DeleteRun deletes a run and the approvals that name it. The plan document
	// goes with the run, and MAY go later. A run that does not exist is no error.
	DeleteRun(ctx context.Context, name string) error

	// Approvals returns the approvals that name the run, in the order of the names
	// of the approvals.
	Approvals(ctx context.Context, run string) ([]Approval, error)

	// Secret returns a handoff Secret, or ErrNotFound.
	Secret(ctx context.Context, name string) (Secret, error)

	// CreatePlan stores the plan document of a run and returns the name to read it
	// with. The same bytes again give the same name. Other bytes for the same run
	// are ErrExists, and a document above the limit of the store is a
	// *TooLargeError.
	CreatePlan(ctx context.Context, run string, document []byte) (string, error)
	// Plan returns the bytes of a plan document, or ErrNotFound.
	Plan(ctx context.Context, ref string) ([]byte, error)
}
