// Package runner is the program in a run's container: it starts windsor, relays
// signals, and sends the outcome. It MUST NOT import a Kubernetes package. Lint
// enforces this.
package runner
