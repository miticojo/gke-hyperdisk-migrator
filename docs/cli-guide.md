# GKE Hyperdisk Migrator CLI Guide

## 1. Overview

**GKE Hyperdisk storage migration, made easy.**

The GKE Hyperdisk Migrator automates the migration of Kubernetes PVCs from Persistent Disk to Hyperdisk, supporting the gen3→gen4 node family transition (N1/N2 → N3/N4). It handles the full lifecycle — inventory, planning, execution, verification, rollback, and cleanup — through a six-command CLI workflow.

### Core Principles

**Non-destructive by design.** The source Persistent Disk remains intact and re-attachable through every step. The tool never deletes a source disk until you run the explicit `cleanup` command with `--force`. This means you can always roll back and verify before committing.

**Safety-first execution.** The two read-only commands (`assess`, `plan`) can run in production with zero risk. The write commands (`execute`, `cleanup`, `rollback`) default to `--dry-run` — you must explicitly pass `--apply` or `--force` to make real changes.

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
| **Go 1.26+** | Required for `go install` (or use the prebuilt binary from releases) |
| **gcloud CLI** | Authenticated and configured with access to the target GCP project |
| **kubectl** | Configured with access to the target GKE cluster |
| **GCP IAM roles** | `compute.admin`, `container.admin`, `monitoring.viewer` on the project |
| **GKE cluster** | Any modern GKE version. VolumeAttributesClass support required for performance tiering (GKE 1.28+) |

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

Runs the real migration. For each PVC:

1. Pre-check: source disk exists, target PVC does not
2. App-consistency gate: scales workload to 0, waits for detach
3. Creates a snapshot of the source disk
4. Creates a Hyperdisk from the snapshot (with IOPS/throughput from the plan)
5. Creates a static PV + PVC pointing to the new Hyperdisk
6. Cutover: repoints the workload to the new PVC and node pool
7. Starts the workload, waits for `Running` + `SuccessfulAttachVolume`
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
migrator cleanup --plan plan.yaml --dry-run   # validate what would be deleted
migrator cleanup --plan plan.yaml --force      # delete source disks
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
| `--apply` | bool | `false` | Alias for `--dry-run=false` — makes real changes |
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
| **Convert** | Restores the original disk from the mandatory pre-conversion snapshot |

**Example:**

```bash
migrator rollback --plan plan.yaml --dry-run   # see what would happen
migrator rollback --plan plan.yaml             # execute rollback
```

### 4.8 `migrator cleanup`

Deletes source Persistent Disks and pre-migration snapshots for migrated workloads.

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
# See what would be deleted
migrator cleanup --plan plan.yaml --dry-run

# Actually delete source disks
migrator cleanup --plan plan.yaml --force
```

## 5. Migration Strategies

[To be written]

## 6. Workflow Phases

[To be written]

## 7. Advanced Usage

[To be written]

## 8. Rollback & Cleanup

[To be written]

## 9. Troubleshooting

[To be written]
