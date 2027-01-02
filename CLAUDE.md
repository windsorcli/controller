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
| `config/controller` | The manifests that install the controller, without the CRDs |
| `config/prometheus` | The `PodMonitor` and `PrometheusRule`, which need the Prometheus Operator CRDs |
| `cmd/controller`, `cmd/runner` | The two programs, one image each |
| `internal/engine` | The rules and phases of a run |
| `internal/engine/enginetest` | The contract tests for a `Store` and a `Runner` |
| `internal/engine/memory`, `internal/engine/local` | A store in memory and a runner with local processes, for tests only |
| `internal/exchange` | The HTTPS endpoint of the controller that a run's container uses, and its client |
| `internal/kube` | The engine's storage and command execution on Kubernetes |
| `internal/runner` | The program in a run's container |
| `internal/runner/runnertest` | An endpoint and a runner of real processes, for tests only |
| `tests/e2e` | The tests against a cluster, and the stub `windsor` they use |

`internal/engine`, `internal/exchange`, and `internal/runner` MUST NOT
import a Kubernetes package (`k8s.io`, `sigs.k8s.io`, Flux, or another
Kubernetes API module), `api`, or `internal/kube`. The `no-kubernetes`
rule in `.golangci.yaml` enforces this.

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

### Contract tests

Each `Store` MUST pass `enginetest.TestStore`, and each `Runner` MUST pass
`enginetest.TestRunner`. A new adapter calls them from its own `_test.go`
file; `internal/engine/memory/store_test.go` is an example. When the engine
starts to rely on a new behavior of an adapter, add it to these tests. Only a
test may import `enginetest`, `memory`, `local`, or `runnertest`. The
`test-only` rule in `.golangci.yaml` enforces this.

### Tests against a cluster

`task e2e` starts a kind cluster with Flux and an OCI registry that needs
sign-in, runs every Chainsaw test, and removes the cluster. It needs
Docker. The state, with the kubeconfig of the cluster, is in `bin/e2e`.
While you write a test, keep the cluster:

- `task e2e:up` starts it.
- `task e2e:test` builds the stub and runs the tests. Run one test with
  `task e2e:test -- --include-test-regex 'chainsaw/<name>$'`.
- `task e2e:down` removes it.

A test is a folder in `tests/e2e` with a `chainsaw-test.yaml`; start from
`harness-smoke`. The tests run one at a time in the namespace
`system-gitops`, and each one MUST delete what it makes. A value from
`outputs` does not reach the next step. Use the steps in `tests/e2e/steps`:
`hand-off.yaml` pushes an artifact and writes the Secret and the `Context`,
and `run-stub.yaml` runs the stub in a Job and puts its outcome document in
the ConfigMap `<job>-outcome`.

The stub `windsor` does what the script in the ConfigMap
`windsor-stub-<context name>`, key `script.yaml`, tells it. The type
`Script` in `tests/e2e/internal/stub/script.go` has the fields, and
`testdata` next to it has examples. The stub reads the ConfigMap from the
cluster, so a test controls a Job that the controller makes by writing that
ConfigMap before the run. With no ConfigMap, the stub fails with the error
class `Internal`. A new test needs only a script; change the stub only when
the outcome contract changes.

An error in a Chainsaw expression fails an `assert` at once, with no more
tries. An `assert` with no name evaluates each object of the kind, such as the
earlier runs of a test. Give each value that can be missing a default, as in
`(contains(message || '', 'Held'))`. An `==` or `contains` that compares a
number from a cluster object with a number in the expression is always false.
Compare the text, as in `to_string(generation) == '1'`.

### The pending list

`tests/e2e/pending.yaml` names the tests that fail because the controller
does not have the function yet. The PR that adds a function MUST make its
tests pass and remove their names from the list, and MUST NOT change what
they assert. `task e2e:check -- <report>...` compares the reports of a
full run with the list. It fails when:

- a pending test passes;
- a test that is not in the list fails;
- a name in the list has no test;
- a test has no result;
- a pending test fails in a step whose name starts with `set up`, because
  the harness is broken there.

CI runs the suite in five shards, each with its own cluster, and the job
`e2e` checks the reports of all shards. To run one shard on your machine, set
`E2E_SHARDS=5 E2E_SHARD=0`.

The folder `tests/e2e/controller` is the one place that installs the
controller. Its `kustomization.yaml` takes `config/controller`, sets the
images, and says what the installed controller MUST do. Each test that
needs the controller starts with the step `steps/install-controller.yaml`.

### Tests with the windsor CLI

The tests with the prefix `windsor-` run the `windsor` CLI, whose path is in
`E2E_WINDSOR`. The other tests use the stub. In the kind shards nothing sets
`E2E_WINDSOR`, so there the `windsor-` tests fail in their first step and stay
in the pending list. `task e2e:windsor` builds `windsor` and runs them. Each
test makes its own cluster in Docker with `windsor bootstrap` and removes it,
one test at a time. `task e2e:windsor` fails when a pending test fails at its
bootstrap. Give Docker 5 CPUs, 12 GiB of memory, and 60 GiB of disk.

- Run one test with
  `task e2e:windsor -- --include-test-regex 'chainsaw/windsor-bootstrap$'`.
- `task e2e:windsor:down` removes the context that an interrupted test left in
  `bin/e2e-windsor-project`. Run it before you delete that folder.
- In CI, start the workflow `e2e with windsor` by hand. No required check needs
  it.

Two settings choose the versions:

- `WINDSOR_VERSION` in `tests/e2e/windsor.Dockerfile` is a release, a
  pre-release, or a commit of `github.com/windsorcli/cli`. On `main` it is the
  full SHA of a commit of `windsorcli/cli` `main`, and on a release it is an
  exact version. Renovate updates it because of the comment on the line above.
  The same build is in the image `runner-windsor:dev`, which
  `task e2e:windsor:build` makes. The CI job `image (runner)` builds it.
- `core.from` and `core.to` in `tests/e2e/shared/windsor-context.yaml` are the
  OCI references of the `core` that the tests install and of the one they
  upgrade to.

The kernel of the Docker host MUST have the module `br_netfilter`. Without it
flannel stops, no pod gets a network, and the bootstrap fails at `gitops/flux`
with `context deadline exceeded`.

On macOS, `windsor` publishes the DNS port of the cluster on `127.0.0.1:53`
of the Docker host. Colima runs `dnsmasq` on that port of its VM, and the
bootstrap fails with `address already in use`.

Fix both in a Colima profile that you use only for these tests:

```bash
colima ssh -p <profile> -- sudo sh -c 'echo br_netfilter > /etc/modules-load.d/02-e2e.conf && modprobe br_netfilter'
```

```bash
colima ssh -p <profile> -- sudo sh -c 'echo except-interface=lo > /etc/dnsmasq.d/02-e2e.conf && systemctl restart dnsmasq'
```

## Commits and pull requests

Commit and PR titles are `<type>(<scope>): <description>`, with a
lowercase description and at most 72 characters. Each PR has one type
label: `feature`, `enhancement`, `bug`, `chore`, or `documentation`.
The `claude-code-review.yaml` workflow writes the PR description.
