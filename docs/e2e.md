# Running the end-to-end tests

The e2e suite (`test/e2e`, build tag `e2e`) drives the real CLI flow
(`assess → plan → execute → verify → cleanup`) against a **real GKE cluster** and
asserts the five guarantees of [design.md §10.5](./design.md):

1. **Non-destructive** — the source PD still exists and is unchanged after a
   Copy-Migrate, until `cleanup`.
2. **Data integrity** — a heartbeat anchor line written before migration is still
   present after, and new lines are appended on the N4 pod.
3. **Idempotency** — re-running `execute` on a migrated item is a no-op (no second
   snapshot, no duplicate disk).
4. **Performance applied** — the new disk is a `hyperdisk-*` type with the
   provisioned IOPS/throughput of its tier.
5. **Correct rollout** — the pod lands and runs on the N4 target node pool.

## Prerequisites

- A GKE cluster (Standard) with **two node pools**: an N2/N2D source pool and an
  N4/N4D target pool in the **same zone** (zonal Copy-Migrate). The reference
  setup matches [validation-report.md §4–§6](./validation-report.md).
- `kubectl` configured for the cluster (the test also shells out to
  `kubectl exec` to read the heartbeat file).
- GCP credentials with permission to read/create/snapshot/delete Compute disks.

## Required IAM

The identity running the test needs, on the target project:

- `roles/compute.admin` (or a custom role with `compute.disks.{get,create,delete}`,
  `compute.snapshots.{get,create,delete}`, `compute.disks.createSnapshot`,
  `compute.disks.useReadOnly`)
- Kubernetes access to the cluster (e.g. `roles/container.developer`).

## Credentials

The Go Compute/Monitoring clients use Application Default Credentials by default:

```bash
gcloud auth application-default login --account=YOUR_ADMIN_ACCOUNT
```

If your ADC principal differs from the identity that has Compute permissions, set
an explicit OAuth token instead of reconfiguring ADC:

```bash
export MIGRATOR_ACCESS_TOKEN="$(gcloud auth print-access-token --account=YOUR_ADMIN_ACCOUNT)"
```

`MIGRATOR_ACCESS_TOKEN`, when set, overrides ADC for the GCP clients (see
`internal/gcp/auth.go`). Tokens are short-lived (~1h); the full cycle takes
~10–15 min.

## Run

```bash
export MIGRATOR_E2E_PROJECT=your-project
export MIGRATOR_E2E_CLUSTER=your-cluster
export MIGRATOR_E2E_LOCATION=europe-west1-b        # zone for zonal Copy-Migrate
export MIGRATOR_E2E_SOURCE_NODE_POOL=default-pool  # N2 pool
export MIGRATOR_E2E_TARGET_NODE_POOL=n4-pool       # N4 pool
# optional: MIGRATOR_E2E_NAMESPACE (auto-generated ephemeral ns if unset)

go test -tags e2e -run TestFullMigration -timeout 45m -v ./test/e2e/...
```

The test creates an ephemeral namespace, a `pd-balanced` StorageClass/PVC, and a
busybox heartbeat Deployment, migrates it, asserts the five guarantees, runs
`cleanup`, and tears everything down (including the namespace, StorageClass, and
migrated disk) on completion.

> The suite is gated by the `e2e` build tag and by `MIGRATOR_E2E_PROJECT`; plain
> `go test ./...` never touches a cluster.
