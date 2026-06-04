# GKE PD → Hyperdisk Migrator

Specifiche di sviluppo per una CLI in Go che automatizza, **in modo non distruttivo**, la migrazione di workload GKE da Persistent Disk (nodi N2/N2D) a Hyperdisk (nodi N4/N4D/N4A), partendo da un assessment basato su dati reali.

> Questo repository contiene le **spec** del tool (design, diagrammi ed evidenze di validazione), non ancora il codice. È la base di partenza per lo sviluppo.

## Perché

I nodi di quarta generazione (N4/N4D/N4A) **non supportano Persistent Disk**: parlano solo Hyperdisk. Spostare un workload stateful su N4 è quindi, sotto, una **migrazione di storage**. Il tool la rende un'operazione controllata, ripetibile e reversibile.

## Principio guida

**Non distruttivo per default.** L'unità atomica è il singolo PVC; il disco sorgente resta vivo e riattaccabile fino a validazione superata. La conversione in-place permanente è una fast-path opt-in.

## Le quattro strategie

| Strategia | Quando | Distruttiva |
|---|---|---|
| **Copy-Migrate** (default) | zonale e regionale | No |
| **Convert** (opt-in) | solo zonale | Sì (permanente) |
| **Operator-managed** | risorse gestite da CRD (DB operator) | No |
| _Regionale (HDBHA)_ | sottocaso Copy-Migrate per dischi regionali | No |

## Documenti

- **[docs/design.md](./docs/design.md)** — design completo: fasi (`assess`/`plan`/`execute`/`verify`/`tune`/`rollback`/`cleanup`), strategie, rollout/scoping, sizing performance da Cloud Monitoring, StorageClass + VolumeAttributesClass, GitOps mode, test e2e, stack Go, roadmap.
- **[docs/architecture-diagrams.md](./docs/architecture-diagrams.md)** — diagrammi d'insieme (Mermaid): pipeline, classificazione, 4 flussi di strategia, state machine non distruttiva, operator cutover, modalità GitOps.
- **[docs/validation-report.md](./docs/validation-report.md)** — field test che ha validato i percorsi zonale (in-place) e regionale (snapshot/restore) con continuità dei dati su N4.
- **[docs/medium-article.md](./docs/medium-article.md)** — articolo divulgativo sul percorso di migrazione (comunicazione/background).

## Stato del design

Pronto per lo sviluppo. Roadmap consigliata (vedi design §12): partire dall'**MVP read-only** (`assess` + `plan`), che ha valore immediato e rischio zero.

## Garanzie di sicurezza (da preservare in implementazione)

- `assess`/`plan`/`verify` sono **read-only**; tutto ciò che scrive è `--dry-run` per default.
- Snapshot obbligatorio e bloccante prima di ogni mutazione.
- Gate applicativi non aggirabili (consistenza pre-detach, health post-attach).
- Idempotenza e ripresa dopo interruzione.
- Risorse operator-managed: mai disk-surgery; CRD ignota → stop.
