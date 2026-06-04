# Architecture Diagrams — GKE PD → Hyperdisk Migrator

High-level diagrams of the development spec. Rendered natively by GitHub (Mermaid). Source of truth: [`design.md`](./design.md).

---

## 0. Overview (pipeline + strategies + GitOps)

How the phases, the 4-strategy classification and the GitOps wrapper fit together.

```mermaid
flowchart TB
    subgraph PIPE["Pipeline (phases)"]
        direction LR
        A["assess<br/>READ-ONLY"] --> P["plan<br/>READ-ONLY"] --> E["execute<br/>WRITE gated"] --> V["verify<br/>READ-ONLY"]
        V --> T["tune<br/>online"]
        V --> R["rollback"]
        V --> C["cleanup"]
    end

    P --> CLS{"Per-volume<br/>classification"}
    CLS -->|"zonal"| S1["Copy-Migrate<br/>(default, non-destructive)"]
    CLS -->|"zonal + --strategy=convert"| S2["Convert in-place<br/>(opt-in, permanent)"]
    CLS -->|"regional"| S1
    CLS -->|"managed by known CRD"| S3["Operator-managed<br/>(rolling member)"]
    CLS -->|"unknown CRD / RWX / constraints"| STOP["STOP<br/>SME review"]

    S1 --> SM["State machine<br/>(sec. 3)"]
    S2 --> SM
    S3 --> OP["Operator cutover<br/>(sec. 4)"]

    subgraph GO["GitOps wrapper (if managed by Config Sync / Flux / ArgoCD)"]
        direction LR
        G1["suspend<br/>(suspend + commit + resume)"]
        G2["pr<br/>(PR on Git, gate = merge & reconcile)"]
    end

    E -.through.-> GO
    OP -.CR via PR.-> GO
```

---

## 1. Classification: strategy choice (`assess`)

The decision tree that assigns one of the four strategies to every PV/PVC.

```mermaid
flowchart TD
    START(["PV / PVC"]) --> OWN{"ownerReferences<br/>chain to a CRD?"}
    OWN -->|"yes"| KNOWN{"operator in the<br/>registry?"}
    KNOWN -->|"yes"| OPM["Strategy: Operator-managed"]
    KNOWN -->|"no"| SME["STOP: unknown operator-managed<br/>→ SME review"]

    OWN -->|"no"| HD{"already Hyperdisk?"}
    HD -->|"yes"| NOOP["No storage migration<br/>(maybe pool move + tune)"]
    HD -->|"no"| ACC{"access mode / constraints"}
    ACC -->|"RWX / multi-attach / below threshold"| MAN["STOP: manual review"]
    ACC -->|"RWO ok"| SCOPE{"disk scope?"}

    SCOPE -->|"regional"| CMR["Copy-Migrate<br/>→ hyperdisk-balanced-high-availability<br/>(snapshot → restore, new PV/PVC)"]
    SCOPE -->|"zonal"| FAST{"--strategy=convert?"}
    FAST -->|"no (default)"| CMZ["Copy-Migrate<br/>→ hyperdisk-balanced<br/>(snapshot → new disk, new PV/PVC)"]
    FAST -->|"yes (opt-in)"| CV["Convert in-place<br/>(permanent, zonal only)"]
```

---

## 2. The four strategy flows (side by side)

```mermaid
flowchart LR
    subgraph CM["Copy-Migrate (default)"]
        direction TB
        cm1["snapshot"] --> cm2["new Hyperdisk"] --> cm3["new PV/PVC"] --> cm4["cutover N4"] --> cm5["verify"] --> cm6["cleanup source"]
    end
    subgraph CV["Convert (opt-in, zonal)"]
        direction TB
        cv1["snapshot"] --> cv2["disks convert<br/>(same volumeHandle)"] --> cv3["cutover N4"] --> cv4["verify"] --> cv5["tune VAC"]
    end
    subgraph OP["Operator-managed"]
        direction TB
        op1["add member on<br/>Hyperdisk + N4 (via CR)"] --> op2["re-replicate<br/>(operator)"] --> op3["switchover"] --> op4["remove old member"]
    end
    subgraph RG["Regional (Copy-Migrate sub-case)"]
        direction TB
        rg1["snapshot"] --> rg2["HDBHA<br/>--replica-zones"] --> rg3["new static<br/>PV/PVC"] --> rg4["cutover N4"]
    end
```

Note: Convert is the only **destructive** flow (the source PD ceases to exist); in the other three the source stays alive until validation.

---

## 3. Non-destructive state machine (Copy-Migrate / Convert)

The ⛔ nodes are blocking **gates**. Everything is idempotent and resumable.

```mermaid
flowchart TD
    n1["1. PRE-CHECK<br/>quota, zones, N4 node pool, IAM"] --> g1{"⛔ APP-CONSISTENCY<br/>pre-detach hook (checkpoint/flush)"}
    g1 -->|"fails"| stop1["ABORT<br/>no mutation"]
    g1 -->|"ok"| n2["2. scale-down → wait for detach (users: [])"]
    n2 -->|"detach timeout"| stop2["ABORT<br/>source intact"]
    n2 --> n3["3. SNAPSHOT → READY"]
    n3 -->|"fails"| stop3["ABORT before touching the disk"]
    n3 --> n4["4. NEW Hyperdisk<br/>(from snapshot, tier iops/throughput)"]
    n4 --> n5["5. new static PV + PVC + VAC"]
    n5 --> n6["6. CUTOVER<br/>patch claimName + nodeSelector=n4-pool<br/>remove guard for this workload only"]
    n6 --> n7["7. scale-up → Running + SuccessfulAttachVolume"]
    n7 --> g2{"⛔ VERIFY<br/>application health hook"}
    g2 -->|"fails"| rb["ROLLBACK<br/>repoint to source PVC (still alive)"]
    g2 -->|"ok"| done["MIGRATED<br/>source intact until cleanup"]
    done --> cl["CLEANUP<br/>delete source+snapshot<br/>(only after verify + confirmation)"]

    note["Convert variant (zonal only):<br/>steps 4-5 replaced by in-place disks convert;<br/>snapshot step 3 stays mandatory,<br/>rollback goes back to depending on the snapshot"]
    n4 -.-> note
```

---

## 4. Operator-managed cutover (rolling member replacement)

Never disk surgery: the tool drives the **Custom Resource**, the operator executes.

```mermaid
flowchart TD
    d0["assess: ownerReferences → known CRD"] --> d1["patch CR:<br/>add member, Hyperdisk storageClass + VAC, N4 node pool"]
    d1 --> d2["operator replicates the data<br/>(streaming / SST / shard rebalance)"]
    d2 --> d3{"operator status<br/>= in sync?"}
    d3 -->|"no"| d2
    d3 -->|"yes"| d4["switchover / promote to the new member"]
    d4 --> d5["remove the old member (PD)"]
    d5 --> d6{"more members / ordinals?"}
    d6 -->|"yes"| d1
    d6 -->|"no"| d7["DONE: cluster on Hyperdisk + N4"]

    fb["Fallback: if the operator does not support<br/>online member replacement<br/>→ native backup/restore into a new cluster<br/>→ traffic cutover (Service/DNS)"]
    d1 -.-> fb
```

---

## 5. GitOps modes — `suspend` vs `pr`

Compute Engine operations are always direct; Kubernetes ones go through Git.

```mermaid
flowchart TB
    subgraph SUS["--gitops=suspend"]
        direction TB
        s1["suspend reconciliation<br/>(flux suspend / selfHeal off /<br/>managed: disabled)"] --> s2["run imperative + cloud steps"] --> s3["commit final state to Git"] --> s4["resume → re-converge"]
    end

    subgraph PR["--gitops=pr (recommended for critical workloads)"]
        direction TB
        p1["PR-1: scale-to-0 in Git"] --> p2{"merged &<br/>reconciled?"}
        p2 -->|"no"| p2
        p2 -->|"yes"| p3["[cloud] snapshot + new Hyperdisk<br/>(outside Git)"]
        p3 --> p4["PR-2: PV+PVC+VAC, claimName,<br/>nodeSelector=n4-pool, scale-to-1"]
        p4 --> p5{"merged &<br/>reconciled?"}
        p5 -->|"no"| p5
        p5 -->|"yes"| p6["verify → (rollback = revert commit)"]
    end
```

### Controller detection (`assess`)

```mermaid
flowchart LR
    obj["PVC / workload"] --> det{"label / annotation"}
    det -->|"app.kubernetes.io/instance"| argo["ArgoCD<br/>selfHeal off + ignoreDifferences<br/>(RespectIgnoreDifferences=true)"]
    det -->|"kustomize.toolkit.fluxcd.io/name"| flux["Flux<br/>flux suspend / reconcile: disabled"]
    det -->|"configsync.gke.io/resource-id"| cs["Config Sync<br/>managed: disabled / pause RootSync"]
    det -->|"none"| none["non-GitOps<br/>direct execution"]
```
