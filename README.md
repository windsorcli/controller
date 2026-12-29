# controller

[![CI](https://github.com/windsorcli/controller/actions/workflows/ci.yaml/badge.svg?branch=main)](https://github.com/windsorcli/controller/actions/workflows/ci.yaml)
[![License: MPL 2.0](https://img.shields.io/badge/license-MPL%202.0-blue.svg)](LICENSE)
[![OpenSSF Scorecard](https://api.securityscorecards.dev/projects/github.com/windsorcli/controller/badge)](https://scorecard.dev/viewer/?uri=github.com/windsorcli/controller)

A Kubernetes operator that applies the cluster layer of a Windsor
context from inside the cluster. It starts the
[`windsor`](https://github.com/windsorcli/cli) command in Jobs.

The operator is not usable yet: `controller` and `runner` build and
report their version, and do nothing else.

## Remove the controller

When Flux removes the install package, the CustomResourceDefinitions stay,
and so do the `Context`, `Run` and `Approval` objects. A new install of the
package finds them.

The admission policy `windsor-approvals` and its binding stay too, so the API
server still refuses an `Approval` whose `spec.approvedBy` names another user.

To uninstall everything, delete the CRDs and the policy after the package is
gone. The first command also deletes every `Context`, `Run` and `Approval` in
the cluster:

```bash
kubectl delete crd approvals.windsorcli.dev contexts.windsorcli.dev runs.windsorcli.dev
```

```bash
kubectl delete validatingadmissionpolicy,validatingadmissionpolicybinding windsor-approvals
```

Only Flux keeps these. If you delete the package with `kubectl delete`, the
CRDs, their objects and the policy are deleted with it.

## Develop

Install [aqua](https://aquaproj.github.io/), then:

```bash
aqua i
task              # build, lint, and test
task generate     # generate the CRDs after a change in api/
task images       # build the two container images
task e2e          # run the end-to-end tests in a kind cluster
task e2e:windsor  # run the end-to-end tests with the windsor CLI
```

## License

[MPL-2.0](LICENSE)
