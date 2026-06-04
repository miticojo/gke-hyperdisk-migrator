# GKE PD → Hyperdisk Migrator

[![CI](https://github.com/miticojo/gke-hyperdisk-migrator/actions/workflows/ci.yml/badge.svg)](https://github.com/miticojo/gke-hyperdisk-migrator/actions)
[![Go Report Card](https://goreportcard.com/badge/github.com/miticojo/gke-hyperdisk-migrator)](https://goreportcard.com/report/github.com/miticojo/gke-hyperdisk-migrator)
[![License](https://img.shields.io/badge/license-Apache%202.0-blue.svg)](LICENSE)

A Go CLI for the **non-destructive** migration of GKE workloads from **Persistent Disk** (N2/N2D nodes) to **Hyperdisk** (N4/N4D/N4A nodes). The source disk stays intact and re-attachable until validation passes.

> **Status:** beta — the core logic and the Copy-Migrate flow are validated end-to-end on real GKE. GitOps mode and the operator-managed strategy are marked **[experimental]** and should not be used in production without further testing.

---

## Why

N4/N4D/N4A nodes do not support Persistent Disk — they speak only Hyperdisk. Moving a stateful workload to N4 is therefore, underneath, a storage migration. This tool makes it a controlled, repeatable and reversible operation.

## Guiding principle

**Non-destructive by default.** The atomic unit is a single PVC; the source disk stays alive and re-attachable until validation passes. The permanent in-place conversion (`convert`) is an opt-in fast path, zonal disks only.

## Installation

**Pre-built binary (recommended)** — download the archive for your platform from the latest [release](https://github.com/miticojo/gke-hyperdisk-migrator/releases) (macOS arm64/x64, Linux arm64/x64), verify the checksum, and put it on your PATH:

```bash
tar xzf migrator_v0.1.1_darwin_arm64.tar.gz
sudo mv migrator_v0.1.1_darwin_arm64/migrator /usr/local/bin/migrator
migrator version
```

**From source:**

```bash
go install github.com/miticojo/gke-hyperdisk-migrator/cmd/migrator@latest
# or:
make build                     # → ./bin/migrator
make release VERSION=v0.1.1    # → ./dist/*.tar.gz + checksums.txt (all platforms)
```

**Runtime prerequisites:** authenticated `gcloud`, `kubectl` configured for the target cluster. (`gcloud` is also used by the in-place `convert` strategy.) Build: Go 1.26+.

## Documentation & use with AI agents

- **[docs/cli-guide.md](docs/cli-guide.md)** — full CLI guide: every subcommand, flag, example and workflow.
- **AI skill** ([skills/gke-hyperdisk-migrator/](skills/gke-hyperdisk-migrator/)) — an installable skill to drive the tool from Claude Code or other agents: the agent learns the assess→plan→execute→verify→cleanup flow and the safety guarantees. Packaged as `skills/gke-hyperdisk-migrator.skill`.

## Quick start

```bash
# 1. Inventory + sizing (read-only, safe in production)
migrator assess --project=my-project --cluster=my-cluster --location=europe-west1-b

# 2. Declarative plan (read-only, review it in a PR)
migrator plan --project=my-project --cluster=my-cluster \
  --target-pool=n4-pool --output=plan.yaml

# 3. Execution (dry-run by default)
migrator execute --plan=plan.yaml

# 4. Real execution (one workload at a time, idempotent)
migrator execute --plan=plan.yaml --apply

# 5. Post-migration verification (read-only)
migrator verify --plan=plan.yaml

# 6. Cleanup (sources removed only after verify passes)
migrator cleanup --plan=plan.yaml --force
```

## The four strategies

| Strategy | When | Destructive | Status |
|---|---|---|---|
| **Copy-Migrate** (default) | zonal and regional | No — source intact until cleanup | ✅ stable |
| **Convert** (opt-in `--strategy=convert`) | zonal only | Yes (permanent) | ✅ stable |
| **Operator-managed** | CRD-managed resources (DB operators) | No | 🧪 experimental |
| _Regional (HDBHA)_ | Copy-Migrate sub-case for regional disks | No | ✅ stable |

## Safety guarantees

- `assess` / `plan` / `verify` are **read-only** and safe to run in production.
- Everything that writes runs as `--dry-run` by default; pass `--apply` to act.
- A snapshot is mandatory and blocking before any mutation.
- Application gates (pre-detach hook and post-attach health hook) are non-bypassable.
- Idempotent and resumable: every step checks current state before acting.
- Operator-managed resources: never disk surgery; unknown CRD → stop and request SME review.

## GitOps mode [experimental]

```bash
migrator execute --plan=plan.yaml --apply --gitops=suspend   # pause reconciler, migrate, commit, resume
```

Suspend-mode status:
- **Config Sync**: implemented and **validated end-to-end** on GKE (pause by scaling the reconciler, commit the final state to Git, no drift on resume — see [docs/gitops-e2e.md](docs/gitops-e2e.md)).
- **Flux**: implemented (pause via `spec.suspend` on the Kustomization, same commit-to-Git); **not yet validated end-to-end**.
- **ArgoCD**: detection present, suspend flow not yet complete.

PR mode is still experimental. Use with care in critical GitOps environments.

## Operator-managed [experimental]

CRD detection via `ownerReferences` and the known-operator registry (CloudNativePG, Percona, Strimzi, ECK) work. The CR-patch migration flow is a proof of concept: member replacement and switchover are not yet tested end-to-end on a real cluster. Unknown CRD → automatic stop.

## Documents

| File | Contents |
|---|---|
| [docs/cli-guide.md](docs/cli-guide.md) | Full CLI guide: subcommands, flags, examples |
| [docs/design.md](docs/design.md) | Complete design: phases, strategies, sizing, GitOps, e2e |
| [docs/architecture-diagrams.md](docs/architecture-diagrams.md) | Mermaid diagrams: pipeline, state machine, strategies |
| [docs/validation-report.md](docs/validation-report.md) | N2→N4 field test: zonal and regional paths validated |
| [docs/e2e.md](docs/e2e.md) | How to run the e2e suite |
| [docs/gitops-e2e.md](docs/gitops-e2e.md) | GitOps Config Sync suspend: setup + validated procedure |

## Tests

```bash
# Unit tests (all packages)
make test

# E2E against a real GKE cluster (cluster required)
make e2e
```

Validated e2e coverage:
- ✅ Zonal Copy-Migrate (Deployment RWO) — the five §10.5 guarantees
- ✅ Zonal Convert (in-place)
- ✅ Regional Copy-Migrate → HDBHA
- ✅ StatefulSet ordinal Copy-Migrate
- ✅ Rollback, health-hook-fail rollback, idempotency/resume
- ✅ Node-pool drain endgame
- ✅ GitOps Config Sync suspend (no drift)
- ✅ Rejected cases (RWX, ROX, unknown CRD, already-Hyperdisk)

## Contributing

See [CONTRIBUTING.md](CONTRIBUTING.md).
