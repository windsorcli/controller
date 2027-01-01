# Review rules

Report as important:

- A change to `.golangci.yaml` that removes a package or a file pattern from the `no-kubernetes` or `test-only` rule, or a `//nolint` that gets past one of them.
- Composition or apply logic that the `windsor` CLI already does. This controller only starts `windsor` in Jobs.
- A behavior that the engine newly relies on in a `Store` or a `Runner`, without a case for it in `enginetest`.
- A new `Store` or `Runner` whose tests do not call `enginetest.TestStore` or `enginetest.TestRunner`.
- A test that leaves something behind: a cluster object, a kind or Docker cluster, a process, or a file outside its temporary directory. A Chainsaw test MUST delete what it makes, also when a step fails.
- A change of a default or a validation rule in `api` without a test in `api/v1alpha1`.
- A PR that removes a name from `tests/e2e/pending.yaml` and also changes what that test asserts.

Do not report formatting or lint findings, because CI runs `golangci-lint`. Do not review the generated CRDs or `zz_generated.deepcopy.go`.

The shared workflow that `claude-code-review.yaml` calls sets the job conditions, permissions, concurrency, and credential scan. Do not report one as missing from the caller.
