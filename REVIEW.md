# Code Review — gke-hyperdisk-migrator

Date: 2026-06-04
Scope: full repo (6.5k LOC Go). Build ✅, `go vet` ✅, unit tests ✅, `-race` ✅
on pure packages. `staticcheck` could not run (built for go1.24, module is
go1.26); `golangci-lint` used instead.

Severity legend: **CRITICAL** (data loss / breaks core safety guarantee),
**HIGH** (core path broken or unsafe), **MEDIUM** (correctness/robustness),
**LOW** (polish/UX/docs).

---

## CRITICAL

### C1 — `cleanup` deletes the live migrated volume
`internal/cleanup/cleanup.go:104-107`

After deleting source disk + snapshot, cleanup also deletes
`newDiskName = item.PV+"-hd"`, `newPVC = item.PVC+"-hd"`, `newPV`. For
Copy-Migrate those are **not** intermediate — they are the *final* disk/PV/PVC
the workload is now running on. Cleanup destroys the production volume.

```go
// Delete intermediate Hyperdisk disk, PV, PVC (post-cleanup).
_ = compute.DeleteZonalDisk(ctx, item.SourceDisk.Zone, newDiskName) // ← live disk
_ = kc.DeletePVC(ctx, item.Namespace, newPVC)                       // ← live PVC
_ = kc.DeletePV(ctx, newPV)                                         // ← live PV
```

Fix: remove the whole block. Cleanup must delete **only** the source disk,
source snapshot, and (Copy-Migrate) the source PV/PVC. Also `DeleteZonalDisk`
is used unconditionally — wrong for regional items.

### C2 — destructive Convert rollback swallows every error
`internal/execute/convert.go:131-154` (`rollbackConvert`)

The Convert rollback does `DeleteZonalDisk` then `CreateZonalDiskFromSnapshot`
with `_ =` on **all** calls, then unconditionally sets
`item.Status = StatusRolledBack`. If the disk delete succeeds but the
snapshot-restore fails, the source disk is gone, restore did not happen, and the
plan records success — **silent data loss** on the one destructive path.

Fix: propagate errors; never mark RolledBack unless restore verified READY.
Order so the snapshot is confirmed present before deleting the converted disk.
(The standalone `internal/rollback/rollback.go` version is better — it returns
the restore error — but still ignores the delete error.)

---

## HIGH

### H1 — `verify` checks the wrong disk for Copy-Migrate
`internal/verify/verify.go:116-128`

`checkDiskType` inspects `item.SourceDisk.Name`. In Copy-Migrate the source disk
is intentionally left as `pd-balanced` (non-destructive), so `AlreadyHyperdisk()`
is always false → **verify never passes for Copy-Migrate**. Item stays
`migrated`, never `verified`, so `cleanup` is never eligible. Must check the
*target* disk (`item.PV+"-hd"`). For Convert the in-place name is correct.

### H2 — rollback leaves the pod unschedulable (no source node pool)
`internal/execute/migrate.go:297`, `convert.go:148`, `internal/rollback/rollback.go:81,110`

Rollback repoints with `nodePool=""`, and `RepointDeploymentPVC` always writes
`nodeSelector{cloud.google.com/gke-nodepool: ""}`. No node matches an empty pool
→ pod Pending. The original (N2) pool is never recorded in the plan. The
subsequent `WaitDeploymentRunningOnPool(..., item.Target.NodePool, ...)` then
waits on the **N4** pool it didn't schedule to.

Fix: record `sourceNodePool` in the inventory/plan at assess time; on rollback
restore that selector (or delete the key entirely).

### H3 — VolumeAttributesClass objects never created during `execute`
`internal/execute/pv.go:18,39,71` + `internal/execute/migrate.go:198`

The static PV/PVC reference `vac-<tier>`, but `EnsureVAC` is only called from the
`tune` CLI — never during `execute`. On a fresh cluster the referenced VAC does
not exist; the PVC modify/binding path stalls. (Disk perf itself is applied at
create time, so the VAC is mostly redundant for binding — but the dangling
reference is still wrong.) Either create the VACs from `plan.PerformanceTiers`
before building PV/PVC, or omit `volumeAttributesClassName` when the VAC is
absent.

### H4 — StatefulSet cutover can delete the source disk
`internal/execute/migrate.go:232-239` (`cutoverStatefulSet`)

It calls `DeletePVC(item.PVC)` on the STS-managed PVC. GKE dynamic PD PVs default
to `reclaimPolicy: Delete`, so deleting the PVC **deletes the source disk** —
breaking the non-destructive guarantee (§10.5). Source PV reclaim is never
patched to `Retain` first.

Fix: patch the source PV to `Retain` before deleting the PVC, or never delete the
source PVC (orphan + recreate STS).

### H5 — GitOps orchestrator is not wired in; suspend never commits to Git
`internal/cli/execute.go` (no `gitops.Orchestrator` use), `internal/gitops/gitops.go:85-101`

`execute` always does imperative K8s writes regardless of `item.GitOps`. In a
GitOps cluster, self-heal fights the tool and the disk never detaches — the exact
"gotcha #1" from design §9.5. Even in suspend mode, `commitAndResume` resumes the
controller **without committing the final state to Git**, so the reconciler
reverts the cutover. The collected `resumeFuncs` are also dead (`_ = fn`).

This is non-core (§10.6 core matrix = none + one controller), but the feature is
currently unsafe rather than merely incomplete.

---

## MEDIUM

- **M1 — dry-run mutates the plan.** `internal/execute/execute.go:48-55`: sets
  `StatusInProgress` and fires `StatusCallback` (which saves to disk) *before*
  the `if DryRun { continue }`. A dry-run rewrites every selected item to
  `in-progress` on disk. Guard the status write behind `!DryRun`.
- **M2 — static PV has no `nodeAffinity`.** `internal/execute/pv.go`. Zonal
  Hyperdisk PVs need `topology.gke.io/zone` affinity (validation-report §11.8);
  regional need both zones. Without it the scheduler can place the pod where the
  disk can't attach.
- **M3 — `fsType` hardcoded `ext4`.** `pv.go:44`. If the source filesystem is
  `xfs`, mount fails. Read it from the source PV's `csi.fsType`.
- **M4 — `tune` JSON-Patch `replace` on an absent field.**
  `internal/tune/tune.go:29`. RFC6902 `replace` requires the path to exist; a PVC
  with no `volumeAttributesClassName` yet → 422. Use `add` (upsert).
- **M5 — over-cap tier name corrupts downstream.**
  `internal/plan/generate.go:113` emits `"<tier>+over-cap"`. Then
  `lookupTierPerformance` returns `0,0` (no match → no provisioned perf) and
  `vac-<tier>+over-cap` is an invalid object name. Keep the tier name clean;
  carry the over-cap flag in a separate field.
- **M6 — verify passes on the wrong node pool.** `internal/verify/verify.go:112`.
  A pool mismatch is appended to `Errors` but `Passed` only ANDs the four bools,
  so the item still verifies green with an error attached.
- **M7 — `NewOrchestrator` indexes `Items[0]`** without a length check
  (`gitops.go:30`) → panic on an empty plan; also derives mode from item[0] only.
- **M8 — operator-managed migration is a non-functional stub.**
  `internal/operator/migrate.go`. It patches the CR's existing
  `storageClass` field but never **adds a new member**, `triggerSwitchover`
  writes a meaningless `migrator.gke.io/switchover` annotation, and
  `removeOldMember` is a no-op. `buildNestedPatch`'s `[]` handling replaces an
  entire array with one synthetic entry (e.g. would clobber ECK `nodeSets`).
  Either gate this behind an explicit "experimental/unimplemented" error or
  finish it; today `--dry-run=false` would mutate the CR ineffectively.
- **M9 — rollout scope is over-broad.** `internal/execute/execute.go:120-134`:
  `label` and `nodepool` scope types fall through `default: return true`, so a
  label-cohort selector silently selects **everything**. Reject unknown scope
  types instead of matching all.

---

## LOW

- **L1 — `--apply` is documented but does not exist.** `root.go:34`,
  `execute.go:29` advertise `--apply`; the real flag is `--dry-run` (default
  true). Add an `--apply` alias or fix the help text.
- **L2 — dead code:** `(*Executor).runHook` (`convert.go:157`) is unused
  (golangci `unused`); inline hook execution is duplicated in
  `gateAndDetach`/`verifyGate` — consolidate onto `runHook`.
- **L3 — `cfgFile` referenced, never registered** as a flag (`root.go`); viper
  env binding is set up but flags are never bound to viper, so
  `MIGRATOR_PROJECT` etc. don't populate the flags.
- **L4 — gofmt:** 14 files unformatted (`gofmt -l .`). Add `gofmt`/`goimports`
  to CI.
- **L5 — `--max-concurrent` not implemented** (serial only) though the plan
  schema and design expose it.
- **L6 — e2e tests are placeholders.** `test/e2e/e2e_test.go` is mostly
  `t.Log("...")` stubs; no real Copy-Migrate cycle, non-destructive assertion,
  idempotency, or data-integrity checksum is actually executed against GKE. The
  §10 exit gate (the five guarantees of §10.5) is not yet covered.
- **L7 — cleanup dead branch:** `cleanup.go:44` checks `== StatusCleaned` after
  the `!= StatusVerified` guard already returned.

---

## What's good

- Clean package boundaries; pure domain logic (`sizing`, `classify`, `plan`,
  `gitops.Detect`, `operator` registry) is well isolated and genuinely
  unit-tested, including the negative cases the design calls out (RWX → stop,
  unknown CRD → stop, regional ignores `convert`).
- Idempotency checks on the cloud side (`SnapshotExists`, `DiskExists*`) are
  the right shape for resumability.
- Native Compute API for the default path with a documented gcloud shell-out
  only for in-place `convert` (no public API) is a sound, honest choice.
- Dry-run-by-default + `--force` gate on `cleanup` are the right safety
  defaults.

## Suggested fix order

1. C1, C2 (data-loss). 2. H1, H4 (core Copy-Migrate correctness +
non-destructive guarantee). 3. H2, H3. 4. M1, M2, M3, M5. 5. Make L6 real e2e to
prove §10.5 before any production use. GitOps (H5/M7) and operator (M8) can be
explicitly marked experimental until completed.
