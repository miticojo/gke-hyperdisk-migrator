# Contributing

Thanks for your interest in the GKE PD → Hyperdisk Migrator.

## Ground rules

This tool performs **storage migrations on live clusters**. The non-negotiable
safety guarantees from [docs/design.md §8](./docs/design.md) must hold for every
change:

- `assess`, `plan`, `verify` stay **read-only**.
- Everything that writes is **dry-run by default**.
- A **snapshot is mandatory and blocking** before any mutation.
- The **source disk survives** until an explicit, confirmed `cleanup`.
- Operations are **idempotent and resumable**.

A change that weakens any of these will not be accepted without a strong,
reviewed rationale.

## Development

```bash
make build      # build ./bin/migrator
make test       # unit tests
make test-race  # unit tests with the race detector
make lint       # go vet (+ golangci-lint if installed)
make fmt        # gofmt -w .
```

Unit tests must pass and code must be `gofmt`-clean (CI enforces both). Pure
logic (sizing, classification, planning) is unit-tested without cloud access;
keep it that way — push cloud/k8s calls behind the `internal/gcp` and
`internal/k8s` clients so the domain stays testable.

## End-to-end tests

E2E runs against a real GKE cluster and is gated by the `e2e` build tag and the
`MIGRATOR_E2E_PROJECT` env var. See [docs/e2e.md](./docs/e2e.md). Plain
`go test ./...` never touches a cluster.

## Project layout

```
cmd/migrator        CLI entrypoint
internal/cli        cobra commands (assess/plan/execute/verify/tune/rollback/cleanup)
internal/inventory  shared domain model (assess output / plan input)
internal/assess     read-only cluster + cloud correlation
internal/classify   per-volume strategy decision tree
internal/sizing     performance sizing math + VAC tier quantization
internal/plan       versionable plan schema + generation
internal/execute    non-destructive state machine (Copy-Migrate / Convert)
internal/verify     post-migration verification
internal/tune       online VolumeAttributesClass changes
internal/rollback   rollback (repoint source / restore snapshot)
internal/cleanup    gated deletion of source disk + snapshot
internal/gitops     GitOps controller detection + suspend/PR coordination
internal/operator   operator registry + operator-managed cutover
internal/gcp        Compute + Monitoring clients
internal/k8s        client-go wrapper
test/e2e            end-to-end suite (build tag: e2e)
```

## Commits & PRs

- Keep commits focused; explain *why* in the body.
- Reference the relevant design section (e.g. "§6 step 4") where it helps.
- New behavior needs tests. Bug fixes should add a regression test where feasible.

## Status

Early development. The roadmap ([design.md §12](./docs/design.md)) drives
priority: read-only MVP → Copy-Migrate → verify/tune + regional → GitOps →
operator-managed → rollback/cleanup + full e2e matrix. GitOps and
operator-managed paths are still **experimental**.
