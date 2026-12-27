# controller

[![CI](https://github.com/windsorcli/controller/actions/workflows/ci.yaml/badge.svg?branch=main)](https://github.com/windsorcli/controller/actions/workflows/ci.yaml)
[![License: MPL 2.0](https://img.shields.io/badge/license-MPL%202.0-blue.svg)](LICENSE)
[![OpenSSF Scorecard](https://api.securityscorecards.dev/projects/github.com/windsorcli/controller/badge)](https://scorecard.dev/viewer/?uri=github.com/windsorcli/controller)

A Kubernetes operator that applies the cluster layer of a Windsor
context from inside the cluster. It starts the
[`windsor`](https://github.com/windsorcli/cli) command in Jobs.

The operator is not usable yet: `controller` and `runner` build and
report their version, and do nothing else.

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
