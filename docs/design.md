# GKE PD → Hyperdisk Migrator — Revised design (non-destructive)

*Design document for a Go CLI that automates the migration of GKE workloads from Persistent Disk (N2/N2D) to Hyperdisk (N4/N4D/N4A), starting from a data-driven assessment.*

Status: architecture draft — June 2026
Context: consolidates the field-test evidence (zonal in-place + regional snapshot/restore migration) and the deep-dives on sizing from Cloud Monitoring and VolumeAttributesClass.

---

## 1. Guiding principle: non-destructive by default

The key piece of evidence that reorients the whole design is this: `gcloud compute disks convert` is **permanent**. Once a disk is converted in place, the original Persistent Disk no longer exists. For regional disks, moreover, the command is not even supported.

So, if the stated goal is to manage the migration in a **non-destructive** way, the reference model cannot be in-place conversion. It must be the one that for regional disks was the *only* path, and for zonal disks is simply the safest:

> **snapshot → create a NEW Hyperdisk → new PV/PVC → workload cutover → validation → (only then) cleanup of the source**

In this model the source disk **stays intact and attachable** until validation passes. Rollback is trivial: re-attach the old PVC. We call it **Copy-Migrate** and it is the default.

In-place conversion stays available as an **opt-in fast path** (`--strategy=convert`), for zonal disks only, when you knowingly accept permanence in exchange for not duplicating storage and time. Even then the pre-conversion snapshot is mandatory and blocking.

| Strategy | Default | Destructive? | Applies to | Rollback |
|---|---|---|---|---|
| **Copy-Migrate** (snapshot → new disk → new PV/PVC) | ✅ yes | No (source intact) | Zonal **and** regional, **not** operator-managed | Re-attach source PVC |
| **Convert** (in-place `disks convert`) | opt-in | Yes (permanent) | Zonal only, **not** operator-managed | From snapshot only |
| **Operator-managed** (rolling member replacement via CR) | auto if managed by a known CRD | No (source member alive until sync) | Workloads managed by a known operator | Remove the new member / switch back |

## 2. Migration strategies

There are **three independent dimensions**. Keeping them separate is what makes the tool flexible without becoming dangerous: the tool **exposes** the choices to the user with conservative defaults, it does not impose them.

### 2.1 Per-volume strategy selection

`assess` classifies each volume and proposes a strategy; the user can override.

- **Zonal** → default Copy-Migrate; `convert` selectable as a fast path.
- **Regional** (`replication-type: regional-pd`) → Copy-Migrate only, to `hyperdisk-balanced-high-availability` with `--replica-zones`. Convert does not exist for regional disks.
- **Already Hyperdisk** → no storage migration; at most a node-pool move and performance re-tuning.
- **Managed by operator/CRD** (`ownerReferences` chain climbing up to a CRD) → **Operator-managed** strategy (§2.3): never disk surgery, delegate to the operator's native procedure. Unknown CRD → stop and SME review.
- **RWX / multi-attach, disks below threshold or with constraints** → marked for manual review, never migrated by blind automation.

### 2.2 Granularity, scope and sequencing (rollout)

This is the *blast radius* dimension: what you include in a batch and in what order you run it. It is entirely in the user's hands.

**Atomic unit (fixed, not configurable): the single volume/PVC.** It is what the state machine, the snapshot and the non-destructive guarantee operate on. Everything else is just *how you select and group* these atoms.

**Selection scope (declarative, from finest to coarsest):**

| Scope | Selected unit | When |
|---|---|---|
| **Single PVC** | one disk | The most critical stateful workload (primary DB): one thing at a time |
| **StatefulSet ordinal** | one replica/PVC inside the STS | HA DB/quorum: one replica at a time while keeping quorum |
| **Workload** (Deployment/STS) | all PVCs of an app | Natural unit: consistency gates and health hooks are per-app |
| **Namespace** | all workloads in the ns | Team/ownership boundary; often = ArgoCD Application / Kustomization / RepoSync |
| **Label/selector cohort** | a slice across namespaces | Wave by risk: `env=staging`, `tier=stateless`, `criticality=low` |
| **Node pool (drain)** | all workloads on the N2 pool | Infra endgame: drain the N2 pool toward N4 and then delete it |
| **Whole cluster** | everything | Never as a single window: the sequenced sum of the batches above |
| **Fleet / multi-cluster** | cluster-by-cluster | Enterprise customer with N clusters |

**Sequencing and concurrency (orthogonal to scope):**

- **Risk waves** (default): dev/staging → non-critical prod → critical prod; each wave validates before opening the next.
- **Canary**: one low-risk workload first, `verify` green, then expand.
- **Node-pool drain**: cordon the N2 pool → migrate the workloads → drain/delete the pool. It is the strategy that *closes* the migration: as long as an N2 with unmigrated disks exists, you are not done.
- **Concurrency**: serial (default, minimal blast radius) or `--max-concurrent=N`, bounded by quota (snapshots/disk creates in flight), per-VM cap and risk tolerance.

**Conservative default of the tool:** atom = PVC, scope = namespace or label cohort, sequencing = canary → risk waves, concurrency = serial.

**Two invariants `plan` enforces regardless of the chosen scope:**

- **Dependencies**: workloads that share data or are tiers of the same app must be migrated together or in a defined order — the plan does not split them across two waves.
- **GitOps alignment**: in GitOps mode the scope follows ownership boundaries (Application/Kustomization/RepoSync, often = namespace), so each batch is a coherent set of PRs for that owner.

### 2.3 Operator-managed resources (CRD)

This is the most dangerous case: an operator (CloudNativePG, Percona, Strimzi, ECK, MongoDB, Zalando, …) is **a third reconciler** beyond Kubernetes and GitOps. Our snapshot+disk state machine is invisible to the operator while it acts at the Compute Engine level, but as soon as it touches the Kubernetes objects (scaling down the StatefulSet, patching the `nodeSelector`, recreating the PVC) the operator reacts — and it does not just correct the drift: it can interpret the missing pod as a **failure** and trigger a failover, or re-initialize the volume considering it lost.

**Hard rule: on operator-managed resources, Copy-Migrate and Convert (disk surgery) never apply.** No DB operator supports an in-place storage-class change on the existing PVC: the source of truth is the **Custom Resource**, not the PVC.

**`operator-managed` strategy — cutover via rolling member replacement.** It is non-destructive and application-consistent by construction, because replication and consistency are guaranteed by the database itself:

```
1. Add a NEW member (replica) with the Hyperdisk storageClass + VAC
   of the sized tier, on the N4 node pool   → via CR edit, not PVC
2. The operator replicates the data into the new member (streaming / SST / shard rebalance)
3. Wait for "in sync" by reading the operator STATUS (not the K8s events)
4. Switchover / promote to the new member
5. Remove the old member on PD   → repeat for each replica/ordinal
```

The old member stays alive until the new one is in sync → trivial rollback (remove the new member or switch back).

**Role of the tool: orchestrator/advisor, not surgeon.**

- **Detection (`assess`)**: climb the `ownerReferences` chain from Pod → StatefulSet → root CR. If the root is a CRD, mark the workload as operator-managed and record the GVK (e.g. `Cluster.postgresql.cnpg.io`, `PerconaXtraDBCluster`, `Kafka.kafka.strimzi.io`, `Elasticsearch.elasticsearch.k8s.elastic.co`).
- **Operator registry**: a table of known operators → recommended migration procedure, the CR field for storageClass/resources, and the status conditions to observe for "sync". Extensible per customer.
- **Execution (for known operators)**: the tool patches the **CR** (adds the member on the new storageClass/VAC + N4 pool), observes the **operator status conditions**, triggers the switchover, removes the old member. The sizing/VAC of the rest of the design feeds the storageClass of the new members.
- **GitOps interaction (double)**: the CR is often in Git → the change goes through a **PR on the CR** → GitOps applies → the operator executes. Two reconcilers in a chain, both respected, zero direct writes.
- **Fallback**: if the operator does not support online member replacement, use its **native backup/restore** into a new cluster on Hyperdisk, then cut over traffic (Service/DNS).
- **Unknown CRD → stop**: GVK not in the registry → workload marked "operator-managed: unknown, requires SME review", never touched by automation. A non-negotiable safety rule.

## 3. Phased architecture

Seven subcommands, separated by risk. The first two phases are **read-only** and shippable right away.

```
migrator assess   → inventory + classification + performance sizing   [READ-ONLY]
migrator plan     → declarative, versionable plan, with VAC tiering    [READ-ONLY]
migrator execute  → runs the plan, one workload at a time, idempotent  [WRITE, gated]
migrator verify   → post-state check (pod/attach/data/health hook)     [READ-ONLY]
migrator tune     → re-tunes performance via VolumeAttributesClass (day-2)  [WRITE, online]
migrator rollback → restore from snapshot or re-attach the source      [WRITE, gated]
migrator cleanup  → delete sources/snapshots ONLY after validation     [WRITE, gated]
```

### 3.1 `assess` (read-only)

For each PVC/PV in the cluster it collects and correlates:

- StorageClass, provisioner, `volumeBindingMode`, access mode;
- the underlying Compute Engine disk via `volumeHandle` (name, type, zone/region, size, `replica-zones`);
- current node pool and machine family (N2/N2D → to migrate; N4/N4D → already fine);
- membership in a StatefulSet / `volumeClaimTemplates`.

And above all the **performance sizing** (see §4), which produces for each disk an `iops` / `throughput` recommendation with a **confidence level**.

Output: a JSON/YAML inventory file that is both a readable report and the input to the `plan` phase. No writes to the cluster or cloud.

### 3.2 `plan` (read-only)

Turns the inventory into a **declarative, versionable plan** (see schema §7): for each workload the chosen strategy, the operation order, the disk→target-node-pool mapping, the snapshot names, and the **performance tier** the sizing was quantized into (see §5). The plan is the artifact a person reviews and approves in a PR before any execution.

### 3.3 `execute` (write, gated)

Runs the plan **one workload at a time**, `--dry-run` by default, **idempotent and resumable**: every step checks the current state before acting (snapshot already present? disk already detached? new PVC already bound?). It implements the non-destructive state machine described in §6, with explicit manual gates where application consistency is needed.

### 3.4 `verify` (read-only)

Pod `Running` on the target node pool, `SuccessfulAttachVolume` event, expected disk type, performance applied, and a pluggable **application health hook** (the generalization of the field-test heartbeat: a command/probe provided by the user that returns 0 if the data is intact).

### 3.5 `tune` (write, online)

Changes the `volumeAttributesClassName` on an already-bound PVC to re-tune IOPS/throughput **without downtime** (ModifyVolume). Used both to reconcile converted disks that come out with defaults, and for day-2 re-sizing if Monitoring shows drift.

### 3.6 `rollback` / `cleanup` (write, gated)

`rollback`: in the Copy-Migrate model it is repointing the workload to the source PVC (still alive); in the Convert model it is a restore from snapshot. `cleanup`: deletes source disks and snapshots **only** after `verify` has succeeded and with explicit confirmation.

## 4. Performance sizing from real data

Classic PD does not expose provisioned IOPS to copy: performance is derived from type + size and capped by the VM. So `assess` cross-references:

1. **Theoretical source capacity** (type + size + N2-family cap).
2. **Real observed consumption** from Cloud Monitoring (`instance/disk/read_ops_count`, `write_ops_count`, throughput), looking at **p95/p99 and peaks** over a long window (weeks) to catch batches, backups, periodic spikes.

The recommendation is `max(observed peak + headroom, minimum threshold)`, **clamped** by:

- the free Hyperdisk Balanced baseline (3,000 IOPS / 140 MiB/s): below it makes no sense;
- the per-volume maximum (160,000 IOPS / 2,400 MiB/s);
- the **per-VM limit of the target N4** (scales with vCPUs): take the minimum of "what is needed" and "what the target VM actually delivers" — provisioning beyond it is waste.

Notes: `pd-standard` is throughput-oriented (driver = MiB/s, not IOPS); if the migration changes the vCPU size, the caps are recomputed on the **target**. If the metric history is short or the pattern is very bursty → **low** confidence, flagged for manual review instead of a hard number.

## 5. Applying performance: one SC per type + VolumeAttributesClass

A design decision derived from the VolumeAttributesClass evidence (GA in Kubernetes 1.34, supported by `pd.csi.storage.gke.io`, available on GKE 1.35):

- **A single StorageClass per disk type** (`hyperdisk-balanced`, `hyperdisk-balanced-high-availability`), **without** IOPS/throughput inside.
- Performance lives in a small set of **VolumeAttributesClass** profiles (tiers).
- The PVC references the profile with `volumeAttributesClassName`.

The tool does **not** generate one profile per disk: it quantizes the sizing recommendations into **5–6 tiers** (e.g. silver/gold/platinum…) and assigns each PVC the right tier. Because the VAC is **mutable and online**, `tune` can promote/demote a volume by changing only the reference — no recreation, no downtime. It is also the clean way to reconcile disks coming out of `convert` with their defaults.

```yaml
apiVersion: storage.k8s.io/v1beta1
kind: VolumeAttributesClass
metadata:
  name: gold
driverName: pd.csi.storage.gke.io
parameters:
  iops: "6000"
  throughput: "345Mi"
---
# the PVC chooses type (SC) and performance (VAC) separately
spec:
  storageClassName: hyperdisk-balanced
  volumeAttributesClassName: gold
```

## 6. Non-destructive state machine (Copy-Migrate)

The sequence run by `execute` per workload, with the gates highlighted. Everything is idempotent.

```
[1] PRE-CHECK        verify plan, quota, target zones, N4 node pool existence
[2] APP-CONSISTENCY  ⛔ GATE: pre-detach hook (DB checkpoint / flush / quiesce)
                     scale-down workload → wait for detach (users: [])
[3] SNAPSHOT         create a snapshot of the source → wait READY → record name
[4] NEW DISK         create a NEW Hyperdisk from the snapshot
                     (zonal: hyperdisk-balanced; regional: -high-availability
                      with --replica-zones), with the tier's iops/throughput
[5] NEW PV/PVC       create a static PV + PVC pointing at the new disk + VAC
[6] CUTOVER          patch workload: new claimName + nodeSelector = n4-pool
                     remove the scheduling guard for THIS workload only
[7] START            scale-up → wait Running + SuccessfulAttachVolume
[8] VERIFY           ⛔ GATE: the application health hook must pass
[9] (manual/cleanup) the SOURCE stays intact → rollback = repoint to the old PVC
                     cleanup source+snapshot ONLY after verify OK + confirmation
```

Non-destructive points: the source disk is never mutated; up to step [9] source and destination exist *at the same time*; rollback does not depend on the snapshot but on the still-alive original volume.

For the `convert` fast path (zonal only), steps [4]–[5] are replaced by the in-place conversion on the same `volumeHandle`, but [3] snapshot stays mandatory and rollback goes back to depending on the snapshot.

## 7. Plan schema (versionable artifact)

```yaml
plan:
  cluster: gke-pd-to-hyperdisk-test
  generatedAt: 2026-06-04T10:00:00Z
  defaults:
    strategy: copy-migrate          # non-destructive
    targetNodePool: n4-pool
    headroomPct: 30
  rollout:                          # §2.2 — chosen by the user, conservative default
    scope:                          # selector: pvc|workload|namespace|label|nodepool|cluster
      type: label
      selector: "criticality=low"
    waves: [staging, prod-noncritical, prod-critical]
    sequencing: canary              # canary|risk-waves|nodepool-drain
    maxConcurrent: 1                # serial by default
    drainNodePools: [n2-pool]       # endgame: drain and then delete
  performanceTiers:                  # sizing quantization → VAC
    - name: silver   {iops: 3000,  throughput: 188Mi}
    - name: gold     {iops: 6000,  throughput: 345Mi}
    - name: platinum {iops: 12000, throughput: 600Mi}
  items:
    - namespace: default
      workload: pv-writer
      pvc: data-pd
      pv: pvc-13843ff8-...
      sourceDisk: {name: pvc-13843ff8-..., type: pd-balanced, scope: zonal, zone: europe-west1-b, sizeGi: 20}
      target:     {diskType: hyperdisk-balanced, tier: gold, nodePool: n4-pool}
      sizing:     {observedP99Iops: 4100, observedPeakMiBps: 210, recommendedTier: gold, confidence: high}
      strategy:   copy-migrate
      snapshotName: pvc-13843ff8-...-before-hyperdisk
      gates:      {appConsistencyHook: ./hooks/quiesce.sh, healthHook: ./hooks/verify.sh}
      status:     planned             # planned|in-progress|migrated|verified|rolled-back|cleaned
```

The per-item status makes `execute` resumable: on restart it reads the plan + the real cluster/cloud state and skips what is already done.

## 8. Cross-cutting guardrails (summary)

- **Read-only first**: `assess`/`plan`/`verify` never write. Shippable and usable in production right away.
- **Dry-run by default** on everything that writes; real execution only with `--apply`.
- **Mandatory, blocking snapshot** before any mutation, in both strategies.
- **Non-bypassable application gates** by default (pre-detach consistency, post-attach health); hooks provided by the user, because the tool cannot know how to checkpoint Postgres.
- **Scheduling guards** (taint/nodeSelector): unconverted stays on N2, migrated goes to N4, nothing lands on incompatible families during the window.
- **Idempotency + persisted state**: resumable after interruption, no double actions.
- **One workload at a time** (and for StatefulSets, one ordinal at a time with verification between each).
- **Inventory as source of truth**: bridges the gap between the Compute layer (the disk becomes Hyperdisk) and the Kubernetes layer (the StorageClass is not rewritten).
- **Separate, explicit cleanup**: sources are deleted only after `verify` OK.

## 9. GitOps mode (Config Sync, Flux, ArgoCD)

At a GitOps customer the **source of truth is Git** and the controller reconciles continuously: a direct `kubectl scale`/`patch` is seen as *drift* and undone. The case that breaks the flow: the tool scales to 0 to detach the disk → the reconciler restores `replicas` to the value in Git → the pod restarts → the disk never detaches → snapshot/convert blocked. The tool **must never write to the live cluster**.

### 9.1 Principle: separate operations by owner

- **Compute Engine layer** (snapshot, new Hyperdisk creation, convert, set IOPS/throughput): **not in Git**. The tool always runs these **directly**.
- **Kubernetes layer** (`replicas`, `nodeSelector`, `claimName`, PV/PVC, StorageClass, VolumeAttributesClass): **in Git**. The tool reaches it via Git or by suspending reconciliation, never with a direct write.

### 9.2 Two coordination modes

**`--gitops=suspend` (orchestrated window).** Suspends the workload's reconciliation, runs the imperative + cloud steps, **commits the final state to Git**, resumes. Simpler, but for the duration of the window cluster ≠ Git: the tool must re-converge cleanly at the end.

**`--gitops=pr` (Git-native, recommended for critical workloads).** The K8s changes are **commits/PRs**; the reconciler applies them; the tool only does the cloud operations and orchestrates the timing by watching reconciliation. The gates become "PR merged & reconciled". Typical sequence:

```
PR-1: scale-to-0 in Git  → wait reconcile → wait detach (users: [])
[cloud] snapshot + create new Hyperdisk from snapshot        (outside Git)
PR-2: static PV + new PVC + VAC, repoint claimName,
      nodeSelector=n4-pool, scale-to-1  → wait reconcile + attach
[verify] health hook → (rollback = revert the commit)
```

### 9.3 Detection and suspension matrix

| Controller | Detection (label/annotation) | Suspension / ignore-drift |
|---|---|---|
| **ArgoCD** | `app.kubernetes.io/instance`, Application owner | disable `automated.selfHeal` or sync manually; for single fields `ignoreDifferences` **+** `RespectIgnoreDifferences=true` in `syncOptions` |
| **Flux** | `kustomize.toolkit.fluxcd.io/name`, `/namespace` | `flux suspend kustomization\|helmrelease`, or the annotation `kustomize.toolkit.fluxcd.io/reconcile: disabled`; `flux resume` at the end |
| **Config Sync** | `configsync.gke.io/resource-id`, `app.kubernetes.io/managed-by: configmanagement.gke.io` | object-level annotation `configmanagement.gke.io/managed: disabled` (after a first clean sync), or pause `RootSync`/`RepoSync` |

> Note on `RespectIgnoreDifferences`: without it, `ignoreDifferences` in ArgoCD only applies to the UI and **not** to the sync — self-heal would keep overwriting `replicas`/`nodeSelector`.

### 9.4 Phase impacts

- **`assess`** detects the controller and **who owns each workload** (without an owner it does not know where to commit); the owner ends up in the inventory.
- **`plan`** emits **two artifacts**: a cloud-operations plan + a set of Git patches (the diffs to open as PRs), reviewable in the customer's same GitOps flow.
- **`execute`** runs in `suspend` or `pr`; in `pr` mode it opens the PRs and waits for merge+reconcile between phases.
- **`rollback`** = revert the commit/PR; the non-destructive model pays off because the source disk is still alive.

### 9.5 Specific caveats

- **StatefulSet**: `volumeClaimTemplates` are immutable → the storage change goes through Git and often forces recreating the STS (or `orphan` + recreate), ordinal-by-ordinal via PR with verification between each.
- **Order in suspend mode**: suspending/committing the `scale-to-0` must precede the detach attempt, otherwise self-heal fights the tool and the disk never detaches. It is gotcha number one.

### 9.6 Extended plan schema (GitOps)

```yaml
items:
  - namespace: default
    workload: pv-writer
    gitops:
      controller: argocd            # argocd|flux|configsync|none
      owner: apps/pv-writer          # Application / Kustomization / RootSync
      mode: pr                       # pr|suspend
      repo: git@github.com:org/cluster-config.git
      path: apps/pv-writer/
      patches:                       # K8s diffs to commit, in order
        - id: pr-1-scale-down
          change: {replicas: 0}
        - id: pr-2-cutover
          change: {claimName: data-hd, nodeSelector: n4-pool, replicas: 1,
                   add: [pv-static.yaml, pvc-hd.yaml, vac-gold.yaml]}
      reconcileTimeoutSec: 600
```

## 10. End-to-end tests (full coverage)

Goal: cover **every step** of the state machine and **every possible configuration**, with explicit verification of the non-destructiveness and data-integrity guarantees. The pyramid has three levels; the real e2e tests run on **real GKE** (PD CSI, Hyperdisk and `disks convert` are not faithfully mockable) in a throwaway test project with guaranteed teardown.

### 10.1 Test levels

- **Unit** (pure logic, no cloud): sizing math (theoretical capacity, p95/p99, headroom, clamping on baseline/max-volume/per-VM cap), VAC tier quantization, zonal/regional classification, inventory parsing, plan and Git-diff generation, state-machine idempotency (the "skip vs act" decision given a state).
- **Integration** (mock/fake): faked GCP clients and Kubernetes via `envtest` (apiserver+etcd without nodes) for PVC/PV/SC/VAC, patches, event watches; mocked GitOps controllers to validate PR/suspend generation.
- **E2E** (real GKE): the whole flow, with the two N2/N4 node pools, on an ephemeral cluster.

### 10.2 Coverage by step (state machine)

| Step | Happy path | Error / negative cases to cover |
|---|---|---|
| `assess` | correct inventory, classification and sizing | no Monitoring data → *low* confidence; orphan PVC; StorageClass that would regenerate PD; disk already Hyperdisk |
| `plan` | coherent plan + Git diffs | tier not representable; target zone without node pool; insufficient quota detected |
| pre-check | quota/zones/node pool OK | N4 node pool absent; disk zone ≠ pool zone; missing IAM permissions |
| app-consistency gate | hook returns 0, scale-down, detach | hook fails → **stop, no mutation**; detach timeout (`users` does not empty) |
| snapshot | snapshot READY, name recorded | snapshot failed → abort before touching the disk; snapshot already exists → idempotent |
| new disk | Hyperdisk created with tier iops/throughput | minimum size (`pd-standard` 200Gi); regional with `--replica-zones`; iops beyond per-VM cap → clamp |
| new PV/PVC | bound to the new disk + VAC | wrong `volumeHandle`; binding failed; VAC missing |
| cutover | patch claimName/nodeSelector, guard removed | guard not removed → pod Pending; in GitOps without a merged PR → no effect |
| start | Running + `SuccessfulAttachVolume` | attach failed on N4; pod CrashLoop; wrong zone |
| verify | health hook passes, expected disk type | hook fails → trigger rollback; performance not applied |
| `tune` | online VAC change, ModifyVolume OK | downgrade/upgrade; driver does not support ModifyVolume; value beyond cap |
| `rollback` | repoint to source PVC / restore snapshot | source already deleted (must fail if early cleanup); revert PR |
| `cleanup` | delete source+snapshot after verify | block if `verify` not OK; explicit confirmation required |

### 10.3 Configuration matrix (combinatorial)

Each row must be tested e2e at least once; the high-risk combinations in CI per release.

- **Disk scope**: zonal × regional
- **Source type**: `pd-balanced`, `pd-ssd`, `pd-standard`
- **Strategy**: `copy-migrate` (default) × `convert` (zonal only)
- **Target**: `hyperdisk-balanced` (zonal) × `hyperdisk-balanced-high-availability` (regional, replica-zones)
- **Workload**: Deployment RWO 1 replica × multi-ordinal StatefulSet × **operator-managed** (known CRD, e.g. CloudNativePG)
- **Performance**: explicit VAC tier × post-convert default × day-2 `tune`
- **Sizing confidence**: high (auto) × low (manual flag)
- **GitOps**: none × ArgoCD × Flux × Config Sync, each in `suspend` × `pr`
- **Execution**: `--dry-run` × `--apply` × **resume after interruption** at every step
- **Scope & sequencing** (§2.2): single PVC × workload × namespace × label cohort × **node-pool drain**; canary × risk waves; serial concurrency × `--max-concurrent=N`

Cases explicitly **not supported** to verify they are *cleanly rejected*: regional + `convert`; RWX/multi-attach; convert on a still-attached disk; **disk surgery on an operator-managed resource**; **unknown CRD** (operator not in the registry) → stop with an SME-review message.

### 10.4 Fault-injection tests (resilience & idempotency)

- **Kill the tool at every step** → restart: it must resume without double actions (no second snapshot, no duplicate disk) and without corrupting the state.
- **Detach timeout** (workload that does not go down) → no conversion, clear error, source intact.
- **Conversion/disk-creation failure** → automatic rollback to the pre-mutation state.
- **GitOps self-heal conflict**: with the reconciler active and without suspend/PR, the tool must **detect the drift and stop**, not loop.
- **Post-attach health-hook failure** → rollback to the source PVC (Copy-Migrate) or to the snapshot (Convert).

### 10.5 Guarantees to assert explicitly

- **Non-destructiveness**: in Copy-Migrate, for the whole duration up to `cleanup`, the source disk **exists and is re-attachable** (assert against Compute Engine).
- **Data integrity**: the test file (generalized heartbeat) contains **pre- and post-migration lines** in the same volume; identical dataset checksum before/after.
- **Idempotency**: two consecutive runs of the plan produce the same final state (the second is a no-op).
- **Performance applied**: the target disk exposes the tier's `provisionedIops`/`provisionedThroughput`; after `tune`, the values update online without restarting the pod.
- **GitOps convergence**: at the end of the migration cluster == Git (no residual drift); reverting the commit restores the previous state.
- **Correct rollout** (§2.2): dependencies are not split across waves; after a `nodepool-drain` the N2 pool is **empty and deletable**; `--max-concurrent` never exceeds N active parallel migrations.
- **Operator-managed** (§2.3): the tool **never touches** PVC/StatefulSet directly on CRD-managed resources (assert: no patch to objects with an `ownerReference` to a CRD); it only drives the CR; during cutover the source member stays in sync before the switchover; **unknown CRD → execution refused** with no mutation.

### 10.6 Harness and exit criteria

- E2E clusters provisioned on-demand (Terraform/`gcloud`) in an isolated project, **guaranteed teardown** even on failure (trap/defer), dedicated budget/quota.
- Reproducible synthetic data; simulated Monitoring window for the sizing tests (or controlled backfill).
- **Release exit gate**: 100% of the §10.2 steps green on the core matrix (zonal+regional, copy-migrate, none+one GitOps controller), all "not supported" cases correctly rejected, and the five §10.5 asserts passing.

## 11. Technical stack (Go)

- **CLI**: `spf13/cobra` + `viper` for config/flags.
- **GCP**: `cloud.google.com/go/compute/apiv1` (disks, snapshots, node pools), `cloud.google.com/go/container` (GKE), `cloud.google.com/go/monitoring` (sizing).
- **Kubernetes**: `k8s.io/client-go` (PVC/PV/StorageClass/VolumeAttributesClass, deployment patches, attach-event watches).
- **State/plan**: versionable YAML file (no DB); optional GCS lock for concurrent runs.
- Distribution: a single static binary.

## 12. Recommended roadmap

1. **Read-only MVP**: `assess` + `plan`, including sizing from Monitoring, zonal/regional classification and GitOps detection. Immediate value, zero risk, shippable to production right away.
2. **`execute` Copy-Migrate** (the non-destructive default) with dry-run, snapshot, gates and idempotency, first for single zonal volumes (Deployment RWO), non-GitOps mode.
3. **`verify` + `tune`** (VolumeAttributesClass) and regional support (HA).
4. **GitOps mode** (`suspend` then `pr`) for the three controllers, and StatefulSet handling ordinal-by-ordinal.
5. **`operator-managed` strategy** (§2.3): detection via `ownerReferences`, operator registry, cutover via CR for the first known operator (e.g. CloudNativePG), and clean rejection of unknown CRDs.
6. **`rollback`/`cleanup`** complete and the e2e suite on the core matrix (§10).

---

*All write logic must be validated in a non-production cluster before running it on critical data. The tool's default is and stays non-destructive: the source survives until validation passes.*
