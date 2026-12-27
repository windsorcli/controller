# controller

A Kubernetes operator that applies the cluster layer of a Windsor
context from inside the cluster. It starts the
[`windsor`](https://github.com/windsorcli/cli) command in Jobs.

The operator is not usable yet: `controller` and `runner` build and
report their version, and do nothing else.

## Develop

Install [aqua](https://aquaproj.github.io/), then:

```bash
aqua i
task          # build, lint, and test
task images   # build the two container images
```

## License

[MPL-2.0](LICENSE)
