# GKE PD → Hyperdisk Migrator

[![CI](https://github.com/giorgioc/gke-hyperdisk-migrator/actions/workflows/ci.yml/badge.svg)](https://github.com/giorgioc/gke-hyperdisk-migrator/actions)
[![Go Report Card](https://goreportcard.com/badge/github.com/giorgioc/gke-hyperdisk-migrator)](https://goreportcard.com/report/github.com/giorgioc/gke-hyperdisk-migrator)
[![License](https://img.shields.io/badge/license-Apache%202.0-blue.svg)](LICENSE)

CLI in Go per la migrazione non distruttiva di workload GKE da **Persistent Disk** (nodi N2/N2D) a **Hyperdisk** (nodi N4/N4D/N4A). Il disco sorgente rimane intatto e riattaccabile fino a validazione superata.

> **Stato:** beta — logica core e flusso Copy-Migrate validati end-to-end su GKE reale. GitOps mode e operator-managed strategy sono marcati **[experimental]** e non vanno usati in produzione senza ulteriori test.

---

## Perché

I nodi N4/N4D/N4A non supportano Persistent Disk: parlano solo Hyperdisk. Spostare un workload stateful su N4 è quindi una migrazione di storage. Questo tool la rende un'operazione controllata, ripetibile e reversibile.

## Principio guida

**Non distruttivo per default.** L'unità atomica è il singolo PVC; il disco sorgente resta vivo e riattaccabile fino a validazione superata. La conversione in-place permanente (`convert`) è una fast-path opt-in solo per dischi zonali.

## Installazione

**Binario pre-compilato (consigliato)** — scarica dall'ultima [release](https://github.com/giorgioc/gke-hyperdisk-migrator/releases) l'archivio per la tua piattaforma (macOS arm64/x64, Linux arm64/x64), verifica il checksum e mettilo nel PATH:

```bash
tar xzf migrator_v0.1.0_darwin_arm64.tar.gz
sudo mv migrator_v0.1.0_darwin_arm64/migrator /usr/local/bin/migrator
migrator version
```

**Da sorgente:**

```bash
go install github.com/giorgioc/gke-hyperdisk-migrator/cmd/migrator@latest
# oppure:
make build              # → ./bin/migrator
make release VERSION=v0.1.0   # → ./dist/*.tar.gz + checksums.txt (tutte le piattaforme)
```

**Prerequisiti runtime:** `gcloud` autenticato, `kubectl` configurato sul cluster target. (`gcloud` serve anche per la strategia `convert` in-place.) Build: Go 1.26+.

## Documentazione & uso con agenti AI

- **[docs/cli-guide.md](docs/cli-guide.md)** — guida CLI completa: ogni sottocomando, flag, esempi, workflow.
- **AI skill** ([skills/gke-hyperdisk-migrator/](skills/gke-hyperdisk-migrator/)) — skill installabile per usare il tool con Claude Code o altri agenti: l'agente impara assess→plan→execute→verify→cleanup e le garanzie di sicurezza. Pacchetto: `skills/gke-hyperdisk-migrator.skill`.

## Workflow rapido

```bash
# 1. Inventario + sizing (read-only, sicuro in produzione)
migrator assess --project=my-project --cluster=my-cluster --location=europe-west1-b

# 2. Piano dichiarativo (read-only, da rivedere in PR)
migrator plan --project=my-project --cluster=my-cluster \
  --target-node-pool=n4-pool --output=plan.yaml

# 3. Esecuzione (dry-run per default)
migrator execute --plan=plan.yaml --dry-run

# 4. Esecuzione reale (un workload alla volta, idempotente)
migrator execute --plan=plan.yaml --dry-run=false

# 5. Verifica post-migrazione (read-only)
migrator verify --plan=plan.yaml

# 6. Cleanup (sorgenti rimossi solo dopo verify OK)
migrator cleanup --plan=plan.yaml --force
```

## Le quattro strategie

| Strategia | Quando | Distruttiva | Stato |
|---|---|---|---|
| **Copy-Migrate** (default) | zonale e regionale | No — sorgente intatto fino a cleanup | ✅ stabile |
| **Convert** (opt-in `--strategy=convert`) | solo zonale | Sì (permanente) | ✅ stabile |
| **Operator-managed** | risorse gestite da CRD (DB operator) | No | 🧪 experimental |
| _Regionale (HDBHA)_ | sottocaso Copy-Migrate per dischi regionali | No | ✅ stabile |

## Garanzie di sicurezza

- `assess` / `plan` / `verify` sono **read-only** e sicuri in produzione.
- Tutto ciò che scrive usa `--dry-run=true` per default.
- Snapshot obbligatorio e bloccante prima di qualsiasi mutazione.
- Gate applicativi (hook pre-detach e health hook post-attach) non aggirabili.
- Idempotenza e ripresa dopo interruzione: ogni step verifica lo stato corrente prima di agire.
- Risorse operator-managed: mai disk-surgery; CRD ignota → stop e richiesta revisione SME.

## GitOps mode [experimental]

```bash
migrator execute --plan=plan.yaml --gitops=suspend   # sospende reconciler, poi riprende
migrator execute --plan=plan.yaml --gitops=pr        # lavora tramite PR su Git
```

Stato suspend mode:
- **Config Sync**: implementato e **validato e2e** su GKE (pausa via scaling del reconciler, commit dello stato finale su Git, no-drift al resume — vedi [docs/gitops-e2e.md](docs/gitops-e2e.md)).
- **Flux**: implementato (pausa via `spec.suspend` sulla Kustomization, stesso commit-to-Git); **non ancora validato e2e**.
- **ArgoCD**: detection presente, flusso suspend non ancora completo.

PR mode è ancora sperimentale. Usare con cautela in ambienti GitOps critici.

## Operator-managed [experimental]

La detection CRD via `ownerReferences` e il registry degli operatori noti (CloudNativePG, Percona, Strimzi, ECK) sono funzionanti. Il flusso di migrazione via CR patch è un proof-of-concept: la sostituzione dei membri e lo switchover non sono testati end-to-end su cluster reale. CRD ignota → stop automatico.

## Documenti

| File | Contenuto |
|---|---|
| [docs/cli-guide.md](docs/cli-guide.md) | Guida CLI completa: sottocomandi, flag, esempi |
| [docs/design.md](docs/design.md) | Design completo: fasi, strategie, sizing, GitOps, e2e |
| [docs/architecture-diagrams.md](docs/architecture-diagrams.md) | Diagrammi Mermaid: pipeline, state machine, strategie |
| [docs/validation-report.md](docs/validation-report.md) | Field test N2→N4: percorsi zonale e regionale validati |
| [docs/e2e.md](docs/e2e.md) | Come eseguire la suite e2e |
| [docs/gitops-e2e.md](docs/gitops-e2e.md) | GitOps Config Sync suspend: setup + procedura validata |

## Test

```bash
# Unit test (tutti i package)
make test

# E2E su GKE reale (richiede cluster)
make e2e
```

Copertura e2e validata:
- ✅ Zonal Copy-Migrate (Deployment RWO) — 5 garanzie §10.5
- ✅ Zonal Convert in-place
- ✅ Regional Copy-Migrate → HDBHA
- ✅ Casi rifiutati (RWX, CRD ignota, ROX, già-Hyperdisk)

## Contribuire

Vedi [CONTRIBUTING.md](CONTRIBUTING.md).
