# windsorcli/controller

A Kubernetes operator that applies the cluster layer of a Windsor
context from inside the cluster. It starts the `windsor` command in
Jobs. [`windsorcli/cli`](https://github.com/windsorcli/cli) does the
composition and the apply, so this repo MUST NOT implement them again.

## Layout

| Path | Contents |
|---|---|
| `api/v1alpha1` | The Go types of `Context`, `Run`, and `Approval` |
| `config/crd` | The CRDs, generated from the Go types |
| `cmd/controller`, `cmd/runner` | The two programs, one image each |
| `internal/engine` | The rules and phases of a run |
| `internal/kube` | The engine's storage and command execution on Kubernetes |
| `internal/runner` | The program in a run's container |

`internal/engine` and `internal/runner` MUST NOT import a Kubernetes
package (`k8s.io`, `sigs.k8s.io`, Flux, or another Kubernetes API
module), `api`, or `internal/kube`. The `no-kubernetes` rule in
`.golangci.yaml` enforces this.

## Commands

`aqua i` installs the versions of Go and the other tools that CI uses.
Run `task` before a push: it builds, lints, and tests. After a change in
`api`, run `task generate` and commit the CRDs and deepcopy methods that
it writes; CI fails when they are out of date. `task images` builds both
container images.

## Tests

Unit tests are Go tests next to the code. The tests in `api/v1alpha1`
start a local Kubernetes API server, which `task test` downloads. Each
default and each validation rule MUST have a test there. Tests against a
cluster are [Chainsaw](https://kyverno.github.io/chainsaw/) tests in
`tests/e2e`. Do not write shell tests.

## Commits and pull requests

Commit and PR titles are `<type>(<scope>): <description>`, with a
lowercase description and at most 72 characters. Each PR has one type
label: `feature`, `enhancement`, `bug`, `chore`, or `documentation`.
The `claude-code-review.yaml` workflow writes the PR description.
