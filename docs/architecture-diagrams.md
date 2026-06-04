# Architecture Diagrams — GKE PD → Hyperdisk Migrator

Diagrammi d'insieme delle specifiche di sviluppo. Renderizzati nativamente da GitHub (Mermaid). Fonte di verità: [`design.md`](./design.md).

---

## 0. Vista d'insieme (pipeline + strategie + GitOps)

Come si incastrano le fasi, la classificazione in 4 strategie e il wrapper GitOps.

```mermaid
flowchart TB
    subgraph PIPE["Pipeline (fasi)"]
        direction LR
        A["assess<br/>READ-ONLY"] --> P["plan<br/>READ-ONLY"] --> E["execute<br/>WRITE gated"] --> V["verify<br/>READ-ONLY"]
        V --> T["tune<br/>online"]
        V --> R["rollback"]
        V --> C["cleanup"]
    end

    P --> CLS{"Classificazione<br/>per volume"}
    CLS -->|"zonale"| S1["Copy-Migrate<br/>(default, non distruttivo)"]
    CLS -->|"zonale + --strategy=convert"| S2["Convert in-place<br/>(opt-in, permanente)"]
    CLS -->|"regionale"| S1
    CLS -->|"gestito da CRD nota"| S3["Operator-managed<br/>(rolling member)"]
    CLS -->|"CRD ignota / RWX / vincoli"| STOP["STOP<br/>SME review"]

    S1 --> SM["State machine<br/>(sez. 3)"]
    S2 --> SM
    S3 --> OP["Operator cutover<br/>(sez. 4)"]

    subgraph GO["Wrapper GitOps (se gestito da Config Sync / Flux / ArgoCD)"]
        direction LR
        G1["suspend<br/>(sospendi + commit + resume)"]
        G2["pr<br/>(PR su Git, gate = merge & reconcile)"]
    end

    E -.attraverso.-> GO
    OP -.CR via PR.-> GO
```

---

## 1. Classificazione: scelta della strategia (`assess`)

L'albero decisionale che assegna una delle quattro strategie a ogni PV/PVC.

```mermaid
flowchart TD
    START(["PV / PVC"]) --> OWN{"ownerReferences<br/>risale a una CRD?"}
    OWN -->|"sì"| KNOWN{"operatore nel<br/>registry?"}
    KNOWN -->|"sì"| OPM["Strategia: Operator-managed"]
    KNOWN -->|"no"| SME["STOP: operator-managed ignoto<br/>→ SME review"]

    OWN -->|"no"| HD{"già Hyperdisk?"}
    HD -->|"sì"| NOOP["Nessuna migrazione storage<br/>(eventuale move pool + tune)"]
    HD -->|"no"| ACC{"access mode / vincoli"}
    ACC -->|"RWX / multi-attach / sotto soglia"| MAN["STOP: revisione manuale"]
    ACC -->|"RWO ok"| SCOPE{"scope del disco?"}

    SCOPE -->|"regionale"| CMR["Copy-Migrate<br/>→ hyperdisk-balanced-high-availability<br/>(snapshot → restore, nuovi PV/PVC)"]
    SCOPE -->|"zonale"| FAST{"--strategy=convert?"}
    FAST -->|"no (default)"| CMZ["Copy-Migrate<br/>→ hyperdisk-balanced<br/>(snapshot → nuovo disco, nuovi PV/PVC)"]
    FAST -->|"sì (opt-in)"| CV["Convert in-place<br/>(permanente, solo zonale)"]
```

---

## 2. I quattro flussi di strategia (sintesi a confronto)

```mermaid
flowchart LR
    subgraph CM["Copy-Migrate (default)"]
        direction TB
        cm1["snapshot"] --> cm2["nuovo Hyperdisk"] --> cm3["nuovo PV/PVC"] --> cm4["cutover N4"] --> cm5["verify"] --> cm6["cleanup sorgente"]
    end
    subgraph CV["Convert (opt-in, zonale)"]
        direction TB
        cv1["snapshot"] --> cv2["disks convert<br/>(stesso volumeHandle)"] --> cv3["cutover N4"] --> cv4["verify"] --> cv5["tune VAC"]
    end
    subgraph OP["Operator-managed"]
        direction TB
        op1["add member su<br/>Hyperdisk + N4 (via CR)"] --> op2["re-replica<br/>(operatore)"] --> op3["switchover"] --> op4["rimuovi vecchio membro"]
    end
    subgraph RG["Regionale (sottocaso Copy-Migrate)"]
        direction TB
        rg1["snapshot"] --> rg2["HDBHA<br/>--replica-zones"] --> rg3["nuovi PV/PVC<br/>statici"] --> rg4["cutover N4"]
    end
```

Nota: Convert è l'unico flusso **distruttivo** (il PD sorgente cessa di esistere); negli altri tre il sorgente resta vivo fino alla validazione.

---

## 3. State machine non distruttiva (Copy-Migrate / Convert)

I nodi ⛔ sono **gate** bloccanti. Tutto idempotente e riprendibile.

```mermaid
flowchart TD
    n1["1. PRE-CHECK<br/>quota, zone, node pool N4, IAM"] --> g1{"⛔ APP-CONSISTENCY<br/>hook pre-detach (checkpoint/flush)"}
    g1 -->|"fallisce"| stop1["ABORT<br/>nessuna mutazione"]
    g1 -->|"ok"| n2["2. scale-down → attendi detach (users: [])"]
    n2 -->|"timeout detach"| stop2["ABORT<br/>sorgente intatto"]
    n2 --> n3["3. SNAPSHOT → READY"]
    n3 -->|"fallisce"| stop3["ABORT prima di toccare il disco"]
    n3 --> n4["4. NUOVO Hyperdisk<br/>(da snapshot, iops/throughput del tier)"]
    n4 --> n5["5. nuovo PV statico + PVC + VAC"]
    n5 --> n6["6. CUTOVER<br/>patch claimName + nodeSelector=n4-pool<br/>rimuovi guard solo per questo workload"]
    n6 --> n7["7. scale-up → Running + SuccessfulAttachVolume"]
    n7 --> g2{"⛔ VERIFY<br/>health hook applicativo"}
    g2 -->|"fallisce"| rb["ROLLBACK<br/>ripunta al PVC sorgente (ancora vivo)"]
    g2 -->|"ok"| done["MIGRATED<br/>sorgente intatto fino a cleanup"]
    done --> cl["CLEANUP<br/>elimina sorgente+snapshot<br/>(solo dopo verify + conferma)"]

    note["Variante Convert (solo zonale):<br/>step 4-5 sostituiti da disks convert in-place;<br/>snapshot step 3 resta obbligatorio,<br/>rollback torna a dipendere dallo snapshot"]
    n4 -.-> note
```

---

## 4. Operator-managed cutover (rolling member replacement)

Mai disk-surgery: il tool pilota il **Custom Resource**, l'operatore esegue.

```mermaid
flowchart TD
    d0["assess: ownerReferences → CRD nota"] --> d1["patch CR:<br/>add member, storageClass Hyperdisk + VAC, node pool N4"]
    d1 --> d2["operatore replica i dati<br/>(streaming / SST / shard rebalance)"]
    d2 --> d3{"status operatore<br/>= in sync?"}
    d3 -->|"no"| d2
    d3 -->|"sì"| d4["switchover / promote sul nuovo membro"]
    d4 --> d5["rimuovi il vecchio membro (PD)"]
    d5 --> d6{"altri membri / ordinali?"}
    d6 -->|"sì"| d1
    d6 -->|"no"| d7["DONE: cluster su Hyperdisk + N4"]

    fb["Fallback: se l'operatore non supporta<br/>la sostituzione online dei membri<br/>→ backup/restore nativo in nuovo cluster<br/>→ cutover traffico (Service/DNS)"]
    d1 -.-> fb
```

---

## 5. Modalità GitOps — `suspend` vs `pr`

Le operazioni Compute Engine sono sempre dirette; quelle Kubernetes passano da Git.

```mermaid
flowchart TB
    subgraph SUS["--gitops=suspend"]
        direction TB
        s1["sospendi riconciliazione<br/>(flux suspend / selfHeal off /<br/>managed: disabled)"] --> s2["esegui passi imperativi + cloud"] --> s3["committa stato finale in Git"] --> s4["resume → ri-convergenza"]
    end

    subgraph PR["--gitops=pr (raccomandata per i critici)"]
        direction TB
        p1["PR-1: scale-to-0 in Git"] --> p2{"merge &<br/>reconciled?"}
        p2 -->|"no"| p2
        p2 -->|"sì"| p3["[cloud] snapshot + nuovo Hyperdisk<br/>(fuori da Git)"]
        p3 --> p4["PR-2: PV+PVC+VAC, claimName,<br/>nodeSelector=n4-pool, scale-to-1"]
        p4 --> p5{"merge &<br/>reconciled?"}
        p5 -->|"no"| p5
        p5 -->|"sì"| p6["verify → (rollback = revert commit)"]
    end
```

### Detection del controller (`assess`)

```mermaid
flowchart LR
    obj["PVC / workload"] --> det{"label / annotation"}
    det -->|"app.kubernetes.io/instance"| argo["ArgoCD<br/>selfHeal off + ignoreDifferences<br/>(RespectIgnoreDifferences=true)"]
    det -->|"kustomize.toolkit.fluxcd.io/name"| flux["Flux<br/>flux suspend / reconcile: disabled"]
    det -->|"configsync.gke.io/resource-id"| cs["Config Sync<br/>managed: disabled / pausa RootSync"]
    det -->|"nessuna"| none["non-GitOps<br/>esecuzione diretta"]
```
