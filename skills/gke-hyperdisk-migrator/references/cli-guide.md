# GKE Hyperdisk Migrator CLI Guide

## 1. Overview

**GKE Hyperdisk storage migration, made easy.**

The GKE Hyperdisk Migrator automates the migration of Kubernetes PVCs from Persistent Disk to Hyperdisk, supporting the gen3→gen4 node family transition (N1/N2 → N3/N4). It handles the full lifecycle — inventory, planning, execution, verification, rollback, and cleanup — through a six-command CLI workflow.

### Core Principles

**Non-destructive by default (Copy-Migrate).** With the default Copy-Migrate strategy, the source Persistent Disk remains intact and re-attachable through every step. The tool never deletes a source disk until you run the explicit `cleanup` command with `--force`. The Convert strategy is destructive (in-place conversion), but still supports rollback via pre-conversion snapshot.

**Safety-first execution.** The two read-only commands (`assess`, `plan`) can run in production with zero risk. The write commands default to `--dry-run` — you must explicitly opt in to real changes (`execute --apply`, `rollback --dry-run=false`, `cleanup --force`).

**Idempotent.** All stateful operations are safe to re-run after partial failures. The executor tracks item status and picks up where it left off.

### Migration Strategies

| Strategy | When | Destructive | Status |
|---|---|---|---|
| **Copy-Migrate** (default) | Zonal and regional disks | No — source intact until cleanup | Stable |
| **Convert** (opt-in) | Zonal disks only | Yes (permanent in-place conversion) | Stable |
| **Operator-managed** | CRD-managed workloads (DB operators) | No | Experimental |
| **Regional / HDBHA** | Sub-case of Copy-Migrate for regional disks | No | Stable |

### The Six-Command Workflow

```
migrator assess     →  Read-only inventory + performance sizing
migrator plan       →  Generate a versionable, reviewable plan
migrator execute    →  Execute the plan (defaults to dry-run)
migrator verify     →  Post-migration checks
migrator rollback   →  Revert to original PD (if needed)
migrator cleanup    →  Delete source disks after validation
```

### Additional Capabilities

- **Online performance tuning** — Change IOPS/throughput on a bound PVC without downtime via `migrator tune`.
- **GitOps coordination** — Automatically suspend reconcilers or generate PRs for teams using declarative cluster management (experimental).
- **Automatic sizing** — Cloud Monitoring integration with a 14-day lookback derives IOPS/throughput targets from observed usage.

> **Status:** Beta. The Copy-Migrate core flow has been validated end-to-end. GitOps mode and Operator-managed strategies are experimental.

## 2. Installation & Prerequisites

### Installation

```bash
go install github.com/giorgioc/gke-hyperdisk-migrator/cmd/migrator@latest
```

Or build from source:

```bash
git clone https://github.com/giorgioc/gke-hyperdisk-migrator
cd gke-hyperdisk-migrator
make build    # produces ./bin/migrator
```

### Prerequisites

| Requirement | Details |
|---|---|
| **Go 1.26+** | Required for `go install` |
| **gcloud CLI** | Authenticated and configured with access to the target GCP project ([install guide](https://cloud.google.com/sdk/docs/install)) |
| **kubectl** | Configured with access to the target GKE cluster |
| **GCP IAM roles** | `compute.admin`, `container.admin`, `monitoring.viewer` on the project ([IAM guide](https://cloud.google.com/iam/docs/granting-changing-revoking-access)) |
| **GKE cluster 1.28+** | Required — VolumeAttributesClass support for performance tiering is only available on GKE 1.28 and later |

### Authentication

The tool uses application-default credentials for GCP APIs and your current kubeconfig context for Kubernetes operations.

```bash
# Ensure GCP auth is configured
gcloud auth application-default login
gcloud config set project YOUR_PROJECT_ID

# Ensure kubectl is pointed at your cluster
gcloud container clusters get-credentials CLUSTER_NAME --location ZONE_OR_REGION

# Verify connectivity
kubectl get nodes
```

### Configuration Resolution

Flags, environment variables, and config files are resolved in this order (later overrides earlier):

1. **Config file** — `migrator.yaml` in the current directory or `$HOME/.migrator/migrator.yaml`
2. **Environment variables** — `MIGRATOR_*` (e.g., `MIGRATOR_PROJECT`, `MIGRATOR_CLUSTER`)
3. **CLI flags** — Highest priority

This allows you to set defaults in a config file, override per-session via env vars, and pin specific values with flags.

**Example `migrator.yaml`:**

```yaml
project: my-project
cluster: my-cluster
location: us-central1
namespace: default
verbose: false
```

`rollback`, `cleanup`, and `tune` commands also inherit global flags from the config file.

## 3. Quick Start (End-to-End)

This walkthrough migrates a single PVC from Persistent Disk to Hyperdisk using Copy-Migrate (the default, non-destructive strategy). Every step is safe to run in production.

### Step 1: Assess — Inventory and Sizing

```bash
migrator assess \
  --project my-project \
  --cluster my-cluster \
  --location us-central1 \
  --output inventory.yaml
```

This connects to your GKE cluster and Cloud Monitoring, enumerates all PVCs, correlates each with its Compute Engine disk, and sizes IOPS/throughput from 14 days of observed usage. The output is a YAML inventory file.

**Example output snippet:**

```yaml
volumes:
  - namespace: default
    name: data-volume
    sourceDisk:
      name: pvc-abc123
      type: pd-balanced
      sizeGb: 100
      zone: us-central1-a
    sizing:
      readIops: 1200
      writeIops: 800
      readThroughput: 60
      writeThroughput: 40
      iops: 2000
      throughput: 100
```

### Step 2: Plan — Generate a Migration Plan

```bash
migrator plan \
  --inventory inventory.yaml \
  --output plan.yaml \
  --target-pool n4-pool
```

Reads the inventory and produces a versionable, reviewable plan. Each PVC is assigned a strategy (Copy-Migrate by default), quantized to the nearest performance tier, and sequenced according to the rollout strategy.

### Step 3: Execute (Validate) — Dry Run

```bash
migrator execute \
  --plan plan.yaml \
  --dry-run
```

Validates the plan without making changes. The executor walks through every item, checks preconditions (source disk exists, target PVC absent), and reports any issues.

### Step 4: Execute (Apply) — Real Migration

```bash
migrator execute \
  --plan plan.yaml \
  --apply
```

> **Warning:** Migration involves downtime. The workload is scaled to 0 during cutover and restarted once the new Hyperdisk is attached. Plan maintenance windows accordingly.

> **Warning:** Migration involves downtime. The workload is scaled to 0 during cutover and restarted once the new Hyperdisk is attached. Plan maintenance windows accordingly.

Runs the real migration. For each PVC:

1. Pre-check: source disk exists, target PVC does not
2. App-consistency gate: records original replica count, scales workload to 0, waits for detach
3. Creates a snapshot of the source disk
4. Creates a Hyperdisk from the snapshot (with IOPS/throughput from the plan)
5. Creates a static PV + PVC pointing to the new Hyperdisk
6. Cutover: repoints the workload to the new PVC and node pool
7. Restores original replica count, waits for `Running` + `SuccessfulAttachVolume`
8. Verify gate: runs health hook (if configured); rollback on failure

The source PD remains intact throughout.

### Step 5: Verify — Post-Migration Checks

```bash
migrator verify --plan plan.yaml
```

Confirms each workload is running on the target node pool with the correct Hyperdisk type. Checks:

- Pod is `Running` on the expected node pool
- `SuccessfulAttachVolume` event exists
- Backing disk is Hyperdisk (not PD)
- Optional health hook passes

### Step 6: Cleanup — Remove Source Disks (Optional)

```bash
migrator cleanup --plan plan.yaml               # validate what would be deleted (dry-run)
migrator cleanup --plan plan.yaml --dry-run=false --force  # delete source disks
```

Only deletes source resources for items in `StatusVerified`. Requires `--force` to confirm. The source PD and pre-migration snapshot are removed. You can skip this if you want to keep the source disk as a backup.

### Full Pipeline (One-Liner)

```bash
migrator assess --project p --cluster c --location z -o inventory.yaml \
  && migrator plan -i inventory.yaml -o plan.yaml --target-pool n4-pool \
  && migrator execute -p plan.yaml --dry-run \
  && migrator execute -p plan.yaml --apply \
  && migrator verify -p plan.yaml
```

## 4. Command Reference

### 4.1 Global Flags

These flags are available on every subcommand. They can also be set via environment variables (`MIGRATOR_*`) or a config file.

| Flag | Env Var | Type | Default | Description |
|---|---|---|---|---|
| `--project` | `MIGRATOR_PROJECT` | string | *(required)* | GCP project ID |
| `--cluster` | `MIGRATOR_CLUSTER` | string | *(required)* | GKE cluster name |
| `--location` | `MIGRATOR_LOCATION` | string | `""` | GKE cluster location (zone or region; auto-detected if omitted) |
| `--kube-context` | `MIGRATOR_KUBE_CONTEXT` | string | `""` | Kubernetes context (defaults to current context) |
| `-n, --namespace` | `MIGRATOR_NAMESPACE` | string | `""` | Kubernetes namespace (empty = all namespaces) |
| `-v, --verbose` | — | bool | `false` | Enable verbose output |
| `--config` | — | string | `""` | Path to config file |

### 4.2 `migrator assess`

Read-only inventory and performance sizing. Safe to run in production.

```
migrator assess [flags]
```

Connects to the GKE cluster and Cloud Monitoring, enumerates all PVCs, correlates each with its Compute Engine disk, classifies migration strategy, and sizes performance from 14 days of observed metrics.

| Flag | Type | Default | Description |
|---|---|---|---|
| `--headroom` | int | `30` | Headroom percentage added to peak observed IOPS/throughput |
| `--metrics-days` | int | `14` | Cloud Monitoring lookback window in days |
| `-o, --output` | string | `inventory.yaml` | Output inventory file path |
| `--vm-cap-iops` | int64 | `0` | Per-VM IOPS ceiling on target N4 (0 = unconstrained) |
| `--vm-cap-throughput` | int64 | `0` | Per-VM throughput ceiling on target N4 in MiB/s (0 = unconstrained) |
| `--report` | string | `""` | Optional path for a human-readable report (separate from the YAML inventory) |

**Example:**

```bash
migrator assess \
  --project my-project \
  --cluster my-cluster \
  --location us-central1 \
  --headroom 30 \
  --metrics-days 14 \
  --output inventory.yaml \
  --report assess-report.txt
```

**Output:** A YAML inventory file containing all discovered volumes with their source disk metadata, observed performance, and recommended sizing.

### 4.3 `migrator plan`

Read-only plan generation. Produces a versionable, reviewable migration plan from an inventory file.

```
migrator plan [flags]
```

Assigns a strategy per volume, quantizes performance recommendations into VolumeAttributesClass tiers, and captures rollout sequencing.

| Flag | Type | Default | Description |
|---|---|---|---|
| `-i, --inventory` | string | `inventory.yaml` | Input inventory file path |
| `-o, --output` | string | `plan.yaml` | Output plan file path |
| `--target-pool` | string | `n4-pool` | Target GKE node pool name |
| `--strategy-convert` | bool | `false` | Prefer in-place Convert strategy for zonal disks (default is Copy-Migrate) |
| `--scope-type` | string | `namespace` | Rollout scope: `pvc`, `workload`, `namespace`, `label`, `nodepool`, `cluster` |
| `--scope-selector` | string | `""` | Scope selector (e.g., namespace name, label selector like `env=prod`) |
| `--sequencing` | string | `canary` | Sequencing strategy: `canary`, `risk-waves`, `nodepool-drain` |
| `--max-concurrent` | int | `1` | Maximum concurrent migrations |
| `--drain-pool` | []string | — | Node pools to cordon and drain after migration |
| `--wave` | []string | `[staging,prod-noncritical,prod-critical]` | Custom risk wave ordering (used with `risk-waves` sequencing) |
| `--headroom` | int | `30` | Headroom percentage for performance sizing (overrides assess value) |
| `--report` | string | `""` | Optional path for a human-readable report |

**Scope examples:**

```bash
# Migrate a single PVC
migrator plan -i inventory.yaml --scope-type pvc --scope-selector data-volume

# Migrate an entire namespace
migrator plan -i inventory.yaml --scope-type namespace --scope-selector production

# Migrate by label
migrator plan -i inventory.yaml --scope-type label --scope-selector "env=prod,tier=db"
```

**Sequencing strategies:**

| Strategy | Description |
|---|---|
| `canary` | One PVC at a time, proceed to next only after verification passes |
| `risk-waves` | Groups volumes by risk wave (`staging` → `prod-noncritical` → `prod-critical`); completes each wave before advancing |
| `nodepool-drain` | Migrates all volumes on a node pool, then drains the pool |

### 4.4 `migrator execute`

Executes the migration plan. **Defaults to dry-run** — pass `--apply` for real changes.

```
migrator execute [flags]
```

Runs the Copy-Migrate state machine (pre-check → snapshot → new disk → new PV/PVC → cutover → verify) for each item in the plan. Idempotent — safe to re-run after partial failure.

| Flag | Type | Default | Description |
|---|---|---|---|
| `-p, --plan` | string | `plan.yaml` | Migration plan file |
| `--dry-run` | bool | `true` | Validate without applying changes (default) |
| `--apply` | bool | `false` | Alias for `--dry-run=false` — makes real changes. If both `--apply` and `--dry-run` are passed, the later flag wins |
| `--gitops` | string | `""` | GitOps coordination mode: `suspend` or `pr` (experimental) |

**Example:**

```bash
# Validate first
migrator execute --plan plan.yaml --dry-run

# Apply when ready
migrator execute --plan plan.yaml --apply
```

### 4.5 `migrator verify`

Read-only post-migration verification.

```
migrator verify [flags]
```

Checks that each migrated workload is running on the target node pool with the correct disk type and expected performance.

| Flag | Type | Default | Description |
|---|---|---|---|
| `-p, --plan` | string | `plan.yaml` | Migration plan file |
| `--health-hook` | string | `""` | Path to a health check script/command to run post-migration |

**Verification checks:**

1. Pod is `Running` on the target node pool
2. `SuccessfulAttachVolume` event exists for the new PVC
3. Backing Compute Engine disk is Hyperdisk (not PD)
4. Optional: runs the health hook command (non-zero exit = failure)

**Example:**

```bash
# Basic verification
migrator verify --plan plan.yaml

# With custom health check
migrator verify --plan plan.yaml --health-hook "./verify-app.sh"
```

### 4.6 `migrator tune`

Online performance tuning — changes the VolumeAttributesClass on a bound PVC without downtime.

```
migrator tune [flags]
```

Uses Kubernetes ModifyVolume to update the `volumeAttributesClassName` on an existing PVC. No pod restart required.

| Flag | Type | Default | Description |
|---|---|---|---|
| `-p, --pvc` | string | *(required)* | PVC name to tune |
| `-n, --namespace` | string | `default` | PVC namespace |
| `--tier` | string | `""` | Performance tier: `silver`, `gold`, `platinum` |
| `--vac` | string | `""` | VolumeAttributesClass name (overrides `--tier`) |
| `--iops` | int64 | `0` | IOPS for VAC creation (used with `--vac` when VAC doesn't exist) |
| `--throughput` | int64 | `0` | Throughput in MiB/s for VAC creation |
| `--create-vac` | bool | `true` | Create the VAC if it does not exist |
| `--dry-run` | bool | `true` | Validate without applying changes |

**Performance tiers:**

| Tier | IOPS | Throughput (MiB/s) |
|---|---|---|
| `silver` | 3,000 | 188 |
| `gold` | 6,000 | 345 |
| `platinum` | 12,000 | 600 |

**Examples:**

```bash
# Use a named tier
migrator tune --pvc data-volume --namespace default --tier gold

# Use a custom VAC with specific IOPS/throughput
migrator tune --pvc data-volume --namespace default \
  --vac custom-performance --iops 8000 --throughput 500

# Validate without applying
migrator tune --pvc data-volume --tier gold --dry-run
```

### 4.7 `migrator rollback`

Rolls back a migrated workload to its original Persistent Disk.

```
migrator rollback [flags]
```

| Flag | Type | Default | Description |
|---|---|---|---|
| `-p, --plan` | string | `plan.yaml` | Migration plan file |
| `--dry-run` | bool | `true` | Validate without applying changes |

**Rollback behavior by strategy:**

| Strategy | Rollback mechanism |
|---|---|
| **Copy-Migrate** | Repoints the workload to the original PVC (still alive — source PD was never deleted) |
| **Convert** | Creates a new PD from the mandatory pre-conversion snapshot and attaches it, detaching the converted Hyperdisk |

**Example:**

```bash
# See what would happen (dry-run is the default)
migrator rollback --plan plan.yaml

# Execute rollback
migrator rollback --plan plan.yaml --dry-run=false
```

### 4.8 `migrator cleanup`

Deletes source Persistent Disks and their pre-migration snapshots for migrated workloads.

```
migrator cleanup [flags]
```

**Gated:** Only acts on items in `StatusVerified`. Requires `--force` to proceed.

| Flag | Type | Default | Description |
|---|---|---|---|
| `-p, --plan` | string | `plan.yaml` | Migration plan file |
| `--dry-run` | bool | `true` | Show what would be deleted without deleting |
| `--force` | bool | `false` | Skip confirmation prompt (required for real deletion) |

**Example:**

```bash
# See what would be deleted (dry-run is the default)
migrator cleanup --plan plan.yaml

# Actually delete source disks (--force skips the safety confirmation)
migrator cleanup --plan plan.yaml --dry-run=false --force
```

## 5. Migration Strategies

### Copy-Migrate (Default)

**When to use:** All scenarios. Zonal disks, regional disks, any workload type.

**How it works:** Creates a snapshot of the source PD, provisions a new Hyperdisk from the snapshot, creates new PV/PVC objects pointing to the Hyperdisk, and cuts over the workload. The source disk is never modified.

**Safety:** Source PD remains intact and re-attachable at every step. Rollback repoints to the original PVC.

**State machine (8 steps):**

```
Pre-check → Gate-and-detach → Snapshot → New disk → New PV/PVC → Cutover → Start & wait → Verify gate
```

If verification fails at the final gate, the executor automatically rolls back (repoints to the source PVC).

### Convert (In-Place)

**When to use:** Zonal disks only. Opt-in via `--strategy-convert` on `migrator plan`.

**How it works:** Creates a pre-conversion snapshot, then converts the existing PD in-place to Hyperdisk. The same PV/PVC objects remain — only the backing disk type changes.

**Safety:** Destructive. The conversion is permanent. However, the pre-conversion snapshot enables rollback via `migrator rollback`.

**Trade-off:** Faster than Copy-Migrate (no new PV/PVC creation, no cutover). But if something goes wrong during conversion, you must restore from snapshot.

### Operator-Managed (Experimental)

**When to use:** Stateful workloads managed by Kubernetes operators (databases, message queues) where a naive PVC swap would break the operator's reconciliation loop.

**How it works:** Instead of directly swapping PVC references, the migrator patches the custom resource (CR) to instruct the operator to perform a storage migration using its native mechanism.

**Supported operators:**

- CloudNativePG (PostgreSQL)
- Percona XtraDB (MySQL)
- Strimzi (Kafka)
- Elastic Cloud on Kubernetes (ECK)

**Safety:** Experimental. Test thoroughly in a non-production environment first.

### No-Op / Stop (Classification Outputs)

The `plan` command may classify certain volumes as:

| Classification | Meaning |
|---|---|
| **No-Op** | Volume is already Hyperdisk — no action needed |
| **Stop** | Volume requires manual review before proceeding (e.g., unsupported topology, unmanaged PVC pattern) |

### Choosing a Strategy

| Condition | Recommended Strategy |
|---|---|
| Zonal disk, want maximum safety | **Copy-Migrate** |
| Zonal disk, want fastest path | **Convert** |
| Regional disk | **Copy-Migrate** (HDBHA) |
| CRD-managed database | **Operator-managed** (experimental) |
| Disk is already Hyperdisk | **No-Op** (nothing to do) |
| Complex or unknown topology | **Stop** (manual review) |

## 6. Workflow Phases

### Phase 1: Assess — Discovery & Sizing

**Command:** `migrator assess`

Read-only. Enumerates all PVCs in the cluster, correlates each with its Compute Engine disk, collects 14 days of Cloud Monitoring metrics, and sizes IOPS/throughput recommendations.

**What happens:**

1. Discovers all PVCs (optionally filtered by namespace)
2. Resolves each PVC's backing Compute Engine disk (zonal or regional)
3. Queries Cloud Monitoring for read/write IOPS and throughput metrics (14-day lookback)
4. Adds headroom (configurable, default 30%) to peak observed values
5. Applies per-VM caps if specified
6. Classifies each volume into a migration strategy
7. Writes a YAML inventory file

**Key safety:** Zero mutations. Can run in production at any time.

### Phase 2: Plan — Generate the Migration Plan

**Command:** `migrator plan`

Read-only. Converts the inventory into a versionable, reviewable plan. This is the artifact you commit to version control, review in a PR, and pass to subsequent commands.

**What happens:**

1. Reads the inventory file
2. Applies strategy overrides (e.g., `--strategy-convert`)
3. Quantizes performance recommendations into the nearest VAC tier
4. Assigns rollout sequencing (canary, risk-waves, or nodepool-drain)
5. Applies scope filters (single PVC, namespace, label, etc.)
6. Writes a YAML plan file

**Plan statuses** (tracked per item):

| Status | Description |
|---|---|
| `Planned` | Initial state — ready for execution |
| `InProgress` | Migration in progress |
| `Migrated` | Migration completed successfully |
| `Verified` | Post-migration verification passed |
| `RolledBack` | Rolled back to source PD |
| `Cleaned` | Source disk and snapshot deleted |
| `ManualReview` | Requires human inspection |

### Phase 3: Execute — Run the Migration

**Command:** `migrator execute`

Write phase, gated by `--dry-run` (default) or `--apply`.

> **Warning:** Migration involves downtime. The workload is scaled to 0 during the gate-and-detach step and restarted once the new Hyperdisk is attached. Plan maintenance windows accordingly.

**The Copy-Migrate state machine (per item):**

```
┌─────────────┐
│  Pre-check   │  Verify source disk exists, target PVC absent, etc.
└──────┬──────┘
       ↓
┌──────────────────────┐
│  Gate-and-detach      │  Record replica count → scale to 0 → wait for detach
└──────┬──────┘
       ↓
┌─────────────┐
│  Snapshot   │  Create PD snapshot (idempotent, skips if exists)
└──────┬──────┘
       ↓
┌──────────────┐
│  New disk     │  Create Hyperdisk from snapshot with target IOPS/throughput
└──────┬──────┘
       ↓
┌───────────────┐
│  New PV/PVC   │  Create static PV + PVC pointing to the new Hyperdisk
└──────┬──────┘
       ↓
┌──────────┐
│  Cutover │  Repoint workload to new PVC, apply node selector for target pool
└──────┬──┘
       ↓
┌──────────────┐
│  Start & wait │  Restore original replica count, wait for Running + SuccessfulAttachVolume
└──────┬──────┘
       ↓
┌──────────────┐
│  Verify gate  │  Run health hook → mark Migrated or rollback
└──────────────┘
```

The original replica count is recorded during the gate-and-detach step and restored during start-and-wait. A Deployment with 5 replicas will have 5 replicas after migration. Each step checks preconditions before acting. If the tool is interrupted, re-running the same command picks up from where it left off. Steps that already completed (e.g., snapshot already exists) are skipped.

**If verification fails at the final gate (auto-rollback):** The executor automatically rolls back by repointing the workload to the original PVC (reversing the cutover step). The Hyperdisk and its PV/PVC are left in place for inspection. The item status is set to `RolledBack`. This auto-rollback is part of the `execute` command — you do not need to run `migrator rollback` separately.

**When to use the separate `migrator rollback` command:** Use `migrator rollback` when migration completed (status `Migrated` or `Verified`) but you later discover issues — e.g., performance is below expectations, or monitoring alerts trigger after the workload has been running on Hyperdisk for some time. The auto-rollback during `execute` only fires on immediate verify gate failure.

**Plan YAML example:**

```yaml
apiVersion: migrator.gke.io/v1alpha1
kind: MigrationPlan
metadata:
  generated: "2026-06-04T12:00:00Z"
  scope:
    type: namespace
    selector: default
defaults:
  targetPool: n4-pool
  strategy: copy-migrate
  sequencing: canary
  maxConcurrent: 1
items:
  - namespace: default
    name: data-volume
    status: Planned
    sourceDisk:
      name: pvc-abc123
      type: pd-balanced
      sizeGb: 100
      zone: us-central1-a
    target:
      diskName: hd-pvc-abc123
      diskType: hyperdisk-balanced
      iops: 3000
      throughput: 188
      vac: silver
    strategy: copy-migrate
    rollout:
      wave: staging
```

**The Convert state machine (per item):**

```
┌──────────────┐
│  Pre-check    │  Verify disk is zonal, snapshot doesn't exist
└──────┬───────┘
       ↓
┌──────────────────────┐
│  Gate-and-detach      │  Scale to 0, wait for detach
└──────┬──────┘
       ↓
┌──────────────────┐
│  Pre-conversion   │  Create mandatory snapshot (for rollback)
│  snapshot         │
└──────┬───────────┘
       ↓
┌──────────────┐
│  Convert disk │  gcloud compute disks update --type=hyperdisk-balanced
└──────┬───────┘
       ↓
┌──────────────┐
│  Start & wait │  Scale to 1, wait for Running + SuccessfulAttachVolume
└──────┬──────┘
       ↓
┌──────────────┐
│  Verify gate  │  Run health hook → mark Migrated or rollback (from snapshot)
└──────────────┘
```

Convert is faster but destructive — rollback requires recreating the disk from the pre-conversion snapshot.

### Phase 4: Verify — Post-Migration Checks

**Command:** `migrator verify`

Read-only. Confirms workloads are healthy on Hyperdisk.

**Checks performed:**

1. Pod is `Running` on the target node pool
2. `SuccessfulAttachVolume` event exists
3. Backing Compute Engine disk is Hyperdisk type
4. Optional: executes a user-supplied health hook command

Items that pass all checks are marked `Verified`, which is the prerequisite for `cleanup`.

### Phase 5: Rollback (If Needed)

**Command:** `migrator rollback`

Write phase, gated by `--dry-run`. Reverts migrated workloads to the original Persistent Disk.

**Copy-Migrate rollback:** Repoints the workload back to the original PVC (which was never deleted — the source PD was left intact). The new Hyperdisk PV/PVC are cleaned up.

**Convert rollback:** Creates a new disk from the pre-conversion snapshot and attaches it. The original disk (now Hyperdisk) is detached.

### Phase 6: Cleanup — Remove Source Resources

**Command:** `migrator cleanup`

Write phase, gated by `--force`. Only operates on items in `StatusVerified`.

Deletes:
- Source Persistent Disk (unattached, still contains original data)
- Pre-migration snapshot

After cleanup, rollback is no longer possible via the tool. Ensure verification is thorough before running this step.

## 7. Advanced Usage

### GitOps Coordination (Experimental)

For teams using GitOps workflows (Config Sync, Flux, ArgoCD), the migrator can coordinate with your cluster's reconciler to avoid conflicts.

```
migrator execute --plan plan.yaml --apply --gitops <mode>
```

| Mode | Behavior |
|---|---|
| `suspend` | Suspends the GitOps reconciler before execution, commits the plan changes, and resumes after migration completes |
| `pr` | Creates pull requests for the scale-down and cutover steps instead of applying them directly |

**Limitations:** Experimental. Test in a non-production environment first.

### Canary Sequencing

The default sequencing strategy migrates one PVC at a time, waiting for verification to pass before proceeding:

```bash
migrator plan -i inventory.yaml \
  --sequencing canary \
  --max-concurrent 1 \
  -o plan.yaml
```

For higher throughput, increase `--max-concurrent`:

```bash
migrator plan -i inventory.yaml \
  --sequencing canary \
  --max-concurrent 3 \
  -o plan.yaml
```

### Risk-Wave Sequencing

Group volumes by risk profile and migrate each wave to completion before advancing:

```bash
migrator plan -i inventory.yaml \
  --sequencing risk-waves \
  --wave staging,prod-noncritical,prod-critical \
  -o plan.yaml
```

### Custom VAC Performance Tiers

The default tiers (silver/gold/platinum) may not fit your workloads. Create a custom VolumeAttributesClass and reference it directly:

```bash
migrator tune --pvc data-volume \
  --vac my-custom-tier \
  --iops 10000 \
  --throughput 700 \
  --create-vac
```

### Health Hooks

Supply a custom health check script during verification:

```bash
migrator verify --plan plan.yaml --health-hook "./check-app.sh"
```

The hook receives the namespace and PVC name as environment variables (`NAMESPACE`, `PVC_NAME`). Exit code 0 = healthy, non-zero = failed.

### Human-Readable Reports

Both `assess` and `plan` support a `--report` flag for a plain-text summary alongside the YAML output:

```bash
migrator assess ... --report assess-summary.txt
migrator plan ... --report plan-summary.txt
```

This is useful for sharing with stakeholders who don't need the full YAML detail.

## 8. Rollback & Cleanup

### When to Rollback

Rollback is appropriate when:
- Post-migration verification (`verify`) reports failures
- Application health checks (manual or automated) show degraded behavior on Hyperdisk
- Performance is below expectations and tuning doesn't resolve it

### Rollback by Strategy

**Copy-Migrate rollback** — The source PD was never touched. Rollback repoints the workload to its original PVC. The Hyperdisk PV/PVC are removed.

```bash
# Preview (dry-run is the default)
migrator rollback --plan plan.yaml

# Execute
migrator rollback --plan plan.yaml --dry-run=false
```

**Convert rollback** — Because the original disk was converted in-place, rollback creates a new PD from the pre-conversion snapshot, attaches it to the workload, and detaches the Hyperdisk. The Hyperdisk is left in place (not deleted) so you can inspect it or re-attach manually if needed.

### When to Cleanup

Only run cleanup after thorough verification. Consider:
- Has the application been running on Hyperdisk for at least 24h without issues?
- Have you validated performance meets expectations?
- Is there a backup of the original data elsewhere?

```bash
# Preview deletions (dry-run is the default)
migrator cleanup --plan plan.yaml

# Delete source resources
migrator cleanup --plan plan.yaml --dry-run=false --force
```

**After cleanup:** Rollback is no longer possible via the tool. If you need the source data later, restore from your own backups.

### Rollback After Cleanup (Manual)

If you already ran `cleanup` and need to go back, the pre-migration snapshot may still exist if it wasn't deleted yet (e.g., if you skipped `cleanup` for individual items, or the snapshot was created but not cleaned up). Check Compute Engine for snapshots matching `<disk-name>-presnapshot-*`.

If the snapshot has also been deleted, restore from your own backups instead.

Manual restoration steps:
1. Create a new PD from the snapshot
2. Manually create PV/PVC objects pointing to the restored PD
3. Repoint the workload

## 9. Troubleshooting

### Common Issues

#### "Source disk not found"

The tool can't find the Compute Engine disk backing the PVC.

**Check:**
- The PVC's `volumeName` references a PV that exists
- The PV's `gcePersistentDisk` spec has the correct disk name
- The disk exists in the expected project and zone

#### "Target PVC already exists"

A previous execution created the target PVC but didn't complete. The executor should handle this via idempotency — re-run the same command.

**If the PVC is stuck:** Delete the target PVC manually and re-run.

#### "Failed to attach Hyperdisk"

The new disk was created but the GKE node can't attach it.

**Check:**
- The node pool is in the same zone as the Hyperdisk
- The Hyperdisk IOPS/throughput don't exceed the per-VM cap for N4
- The Compute Engine API quota isn't exhausted

#### "Dry run fails with validation errors"

- Run `migrator plan` again — some plan options may conflict with inventory data
- Check the plan YAML manually for incorrect scope selectors
- Verify the target node pool exists: `kubectl get nodes -l cloud.google.com/gke-nodepool=n4-pool`

#### "Health hook failed"

The `--health-hook` script exited non-zero during verification.

**Check:**
- The script path is correct and executable
- Environment variables (`NAMESPACE`, `PVC_NAME`) are handled in the script
- The script exits 0 on success

### Plan Items Stuck in `ManualReview`

Some volumes are classified as `Stop` (requires manual review). Common causes:

- The PVC is backed by a regional PD but the plan scope doesn't account for multi-zone topology
- The PVC is managed by an operator not in the operator registry
- The volume uses a non-standard access mode or reclaim policy

**Resolution:** Review the plan YAML, understand the volume's configuration, and either exclude it or adjust the plan options.

### Reset an Item's Status

If an item is stuck in `InProgress` or `Migrated` and you want to restart it, edit the plan YAML directly:

```yaml
items:
  - namespace: default
    name: data-volume
    status: Planned   # Reset from InProgress to Planned
```

Then re-run `migrator execute --plan plan.yaml --apply`.

### Logging and Debugging

Use `--verbose` (-v) on any command for detailed logging:

```bash
migrator execute --plan plan.yaml --dry-run -v
```

For issues related to specific operations, check:

- Kubernetes events: `kubectl describe pvc <name>`
- GCP audit logs: Cloud Logging with `protoPayload.serviceName="compute.googleapis.com"`
- Cloud Monitoring: Verify metrics are available for the PVC's namespace
