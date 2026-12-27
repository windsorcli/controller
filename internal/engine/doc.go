// Package engine holds the rules and phases of a run: what may run, what is
// held, and what is drift. It MUST NOT import a Kubernetes package, so the same
// rules can run on a host with no Kubernetes API. Lint enforces this.
package engine
