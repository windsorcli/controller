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

The package also has the admission policy that checks that `spec.approvedBy`
names the user who creates an `Approval`, and Flux removes that policy. An
`Approval` that someone creates while the package is not installed can name
another user. Before you install the package again, delete the `Approval`
objects:

```bash
kubectl delete approvals.windsorcli.dev --all --all-namespaces
```

To uninstall everything, delete the CRDs after the package is gone. This
command also deletes every `Context`, `Run` and `Approval` in the cluster:

```bash
kubectl delete crd approvals.windsorcli.dev contexts.windsorcli.dev runs.windsorcli.dev
```

Only Flux keeps the CRDs. If you delete the package with `kubectl delete`, the
CRDs and their objects are deleted with it.

## Develop

Install [aqua](https://aquaproj.github.io/), then:

```bash
aqua i
task            # build, lint, and test
task generate   # generate the CRDs after a change in api/
task images     # build the two container images
```

## License

[MPL-2.0](LICENSE)
