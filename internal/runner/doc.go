// Package runner is the program in a run's container: it gets the input of one
// command from the controller, starts windsor, relays signals, and sends the
// outcome. It MUST NOT import a Kubernetes package. Lint enforces this.
//
// The program is process 1 of the container. The kernel does not give process 1 a
// signal that it has no handler for, and it makes process 1 the parent of each
// process whose own parent ended.
package runner
