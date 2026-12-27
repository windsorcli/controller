// Package engine holds the rules and phases of a run: what may run, what is
// held, and what is drift. It MUST NOT import a Kubernetes package, so the same
// rules can run on a host with no Kubernetes API. Lint enforces this.
//
// An [Engine] keeps no state between two calls. It reads everything from its
// [Store] and writes each decision there before it acts on it, so another
// Engine can continue after any call. Each write names the version that the
// Engine read, and that version check is the only lock.
//
// The packages memory and local are adapters for tests. The package enginetest
// has the tests that every [Store] and [Runner] MUST pass.
package engine
