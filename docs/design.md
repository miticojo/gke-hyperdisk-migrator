# GKE PD → Hyperdisk Migrator — Design rivisto (non distruttivo)

*Documento di design per una CLI in Go che automatizza la migrazione di workload GKE da Persistent Disk (N2/N2D) a Hyperdisk (N4/N4D/N4A), partendo da un assessment basato su dati reali.*

Stato: bozza di architettura — Giugno 2026
Contesto: consolida le evidenze del field test (migrazione zonale in-place + regionale snapshot/restore) e gli approfondimenti su sizing da Cloud Monitoring e VolumeAttributesClass.

---

## 1. Principio guida: non distruttivo per default

L'evidenza chiave che riorienta tutto il design è questa: `gcloud compute disks convert` è **permanente**. Una volta convertito un disco in-place, il Persistent Disk originale non esiste più. Per i dischi regionali, peraltro, il comando non è nemmeno supportato.

Quindi, se l'obiettivo dichiarato è gestire la migrazione in modo **non distruttivo**, il modello di riferimento non può essere la conversione in-place. Deve essere quello che per i regionali era l'*unica* strada e che per i zonali è semplicemente la più sicura:

> **snapshot → creazione di un NUOVO disco Hyperdisk → nuovo PV/PVC → cutover del workload → validazione → (solo dopo) cleanup del sorgente**

In questo modello il disco sorgente **resta intatto e attaccabile** fino a validazione superata. Il rollback è banale: riattacchi il vecchio PVC. Lo chiamiamo **Copy-Migrate** ed è il default.

La conversione in-place resta disponibile come **fast-path opt-in** (`--strategy=convert`), per i soli dischi zonali, quando si accetta consapevolmente la permanenza in cambio di non duplicare storage e tempo. Anche in quel caso lo snapshot pre-conversione è obbligatorio e bloccante.

| Strategia | Default | Distruttiva? | Applicabile a | Rollback |
|---|---|---|---|---|
| **Copy-Migrate** (snapshot → nuovo disco → nuovo PV/PVC) | ✅ sì | No (sorgente intatto) | Zonale **e** regionale, **non** operator-managed | Riattacca PVC sorgente |
| **Convert** (in-place `disks convert`) | opt-in | Sì (permanente) | Solo zonale, **non** operator-managed | Solo da snapshot |
| **Operator-managed** (rolling member replacement via CR) | auto se gestito da CRD nota | No (membro sorgente vivo fino a sync) | Workload gestiti da operatore noto | Rimuovi il nuovo membro / switchover indietro |

## 2. Strategie di migrazione

Ci sono **tre dimensioni indipendenti**. Tenerle separate è ciò che rende il tool flessibile senza diventare pericoloso: il tool **espone** le scelte all'utente con default conservativi, non le impone.

### 2.1 Selezione della strategia per-volume

L'assess classifica ogni volume e propone la strategia; l'utente può forzare.

- **Zonale** → default Copy-Migrate; `convert` selezionabile come fast-path.
- **Regionale** (`replication-type: regional-pd`) → solo Copy-Migrate verso `hyperdisk-balanced-high-availability` con `--replica-zones`. Convert non esiste per i regionali.
- **Già Hyperdisk** → nessuna migrazione storage; eventualmente solo spostamento di node pool e re-tuning performance.
- **Gestito da operatore/CRD** (catena `ownerReferences` che risale a una CRD) → strategia **Operator-managed** (§2.3): mai disk-surgery, si delega alla procedura nativa dell'operatore. CRD ignota → stop e revisione SME.
- **RWX / multi-attach, dischi sotto soglia o con vincoli** → marcato per revisione manuale, mai migrato in automatico cieco.

### 2.2 Granularità, scope e sequencing (rollout)

Questa è la dimensione del *blast radius*: cosa includi in un batch e in che ordine lo esegui. È completamente in mano all'utente.

**Unità atomica (fissa, non configurabile): il singolo volume/PVC.** È ciò su cui operano la macchina a stati, lo snapshot e la garanzia non distruttiva. Tutto il resto è solo *come selezioni e raggruppi* questi atomi.

**Scope di selezione (dichiarativo, dal più fine al più grosso):**

| Scope | Unità selezionata | Quando |
|---|---|---|
| **PVC singolo** | un disco | Il workload stateful più critico (DB primario): una cosa alla volta |
| **Ordinale di StatefulSet** | una replica/PVC dentro lo STS | DB/quorum in HA: una replica per volta mantenendo il quorum |
| **Workload** (Deployment/STS) | tutti i PVC di un'app | Unità naturale: gate di consistenza e health hook sono per-app |
| **Namespace** | tutti i workload del ns | Confine di team/ownership; spesso = Application ArgoCD / Kustomization / RepoSync |
| **Coorte per label/selector** | slice trasversale ai ns | Wave per rischio: `env=staging`, `tier=stateless`, `criticality=low` |
| **Node pool (drain)** | tutti i workload sul pool N2 | Endgame infra: svuoti il pool N2 verso N4 e poi lo elimini |
| **Cluster intero** | tutto | Mai come singola finestra: somma sequenziata dei batch sopra |
| **Fleet / multi-cluster** | cluster-by-cluster | Cliente enterprise con N cluster |

**Sequencing e concorrenza (ortogonali allo scope):**

- **Wave per rischio** (default): dev/staging → prod non critico → prod critico; ogni wave si valida prima di aprire la successiva.
- **Canary**: un workload a basso rischio per primo, `verify` verde, poi espandi.
- **Drain del node pool**: cordon del pool N2 → migra i workload → drain/delete del pool. È la strategia che *chiude* la migrazione: finché esiste un N2 con dischi non migrati, non hai finito.
- **Concorrenza**: seriale (default, blast radius minimo) o `--max-concurrent=N`, vincolata da quota (snapshot/disk create in corso), cap per-VM e tolleranza al rischio.

**Default conservativo del tool:** atomo = PVC, scope = namespace o label-cohort, sequencing = canary → wave per rischio, concorrenza = seriale.

**Due invarianti che il `plan` impone a prescindere dallo scope scelto:**

- **Dipendenze**: workload che condividono dati o che sono tier della stessa app vanno migrati insieme o in ordine definito — il piano non li spezza tra due wave.
- **Allineamento GitOps**: in modalità GitOps lo scope segue i confini di ownership (Application/Kustomization/RepoSync, spesso = namespace), così ogni batch è un set di PR coerente per quel proprietario.

### 2.3 Risorse gestite da operatore (CRD)

È il caso più pericoloso: un operatore (CloudNativePG, Percona, Strimzi, ECK, MongoDB, Zalando, …) è **un terzo reconciler** oltre a Kubernetes e GitOps. La nostra macchina a stati basata su snapshot+disco è invisibile all'operatore finché agisce a livello Compute Engine, ma appena tocca gli oggetti Kubernetes (scale-down della StatefulSet, patch del `nodeSelector`, ricreazione del PVC) l'operatore reagisce — e non si limita a correggere il drift: può interpretare il pod mancante come un **guasto** e scatenare un failover, o ri-inizializzare il volume considerandolo perso.

**Regola dura: su risorse operator-managed, Copy-Migrate e Convert (disk-surgery) non si applicano mai.** Nessun DB operator supporta il cambio di storage class in-place sul PVC esistente: la fonte di verità è il **Custom Resource**, non il PVC.

**Strategia `operator-managed` — cutover via sostituzione rotante dei membri.** È non distruttiva e application-consistent per costruzione, perché la replica e la consistenza le garantisce il database stesso:

```
1. Aggiungi un NUOVO membro (replica) con storageClass Hyperdisk + VAC
   del tier dimensionato, su node pool N4   → via edit del CR, non del PVC
2. L'operatore replica i dati nel nuovo membro (streaming / SST / shard rebalance)
3. Attendi "in sync" leggendo lo STATUS dell'operatore (non gli eventi K8s)
4. Switchover / promote sul nuovo membro
5. Rimuovi il vecchio membro su PD   → ripeti per ogni replica/ordinale
```

Il vecchio membro resta vivo finché il nuovo non è in sync → rollback banale (rimuovi il nuovo membro o switchover indietro).

**Ruolo del tool: orchestratore/advisor, non chirurgo.**

- **Detection (`assess`)**: risali la catena `ownerReferences` da Pod → StatefulSet → CR radice. Se la radice è una CRD, marca il workload come operator-managed e registra il GVK (es. `Cluster.postgresql.cnpg.io`, `PerconaXtraDBCluster`, `Kafka.kafka.strimzi.io`, `Elasticsearch.elasticsearch.k8s.elastic.co`).
- **Operator registry**: tabella di operatori noti → procedura di migrazione raccomandata, campo del CR per storageClass/risorse, e condizioni di status da osservare per il "sync". Estensibile per cliente.
- **Esecuzione (per operatori noti)**: il tool patcha il **CR** (aggiunge il membro su nuova storageClass/VAC + pool N4), osserva le **status conditions dell'operatore**, innesca lo switchover, rimuove il vecchio membro. Il sizing/VAC del resto del design alimenta la storageClass dei nuovi membri.
- **Interazione GitOps (doppia)**: il CR è spesso in Git → la modifica passa per una **PR sul CR** → GitOps applica → l'operatore esegue. Due reconciler in catena, entrambi rispettati, zero scrittura diretta.
- **Fallback**: se l'operatore non supporta la sostituzione online dei membri, si usa il suo **backup/restore nativo** verso un nuovo cluster su Hyperdisk, poi cutover del traffico (Service/DNS).
- **CRD ignota → stop**: GVK non nel registry → workload marcato "operator-managed: ignoto, richiede SME review", mai toccato in automatico. Regola di sicurezza non negoziabile.

## 3. Architettura a fasi

Sette sottocomandi, separati per rischio. Le prime due fasi sono **read-only** e rilasciabili subito.

```
migrator assess   → inventario + classificazione + sizing performance   [READ-ONLY]
migrator plan     → piano dichiarativo, versionabile, con tiering VAC     [READ-ONLY]
migrator execute  → esegue il piano, un workload alla volta, idempotente  [WRITE, gated]
migrator verify   → controllo post-stato (pod/attach/dati/health hook)    [READ-ONLY]
migrator tune     → ritara performance via VolumeAttributesClass (day-2)  [WRITE, online]
migrator rollback → ripristina da snapshot o riattacca sorgente           [WRITE, gated]
migrator cleanup  → elimina sorgenti/snapshot SOLO dopo validazione       [WRITE, gated]
```

### 3.1 `assess` (read-only)

Per ogni PVC/PV del cluster raccoglie e correla:

- StorageClass, provisioner, `volumeBindingMode`, access mode;
- disco Compute Engine sottostante via `volumeHandle` (nome, tipo, zona/regione, dimensione, `replica-zones`);
- node pool e machine family attuale (N2/N2D → da migrare; N4/N4D → già a posto);
- appartenenza a StatefulSet / `volumeClaimTemplates`.

E soprattutto il **sizing delle performance** (vedi §4), che produce per ogni disco una raccomandazione `iops` / `throughput` con un **livello di confidenza**.

Output: un file inventario JSON/YAML che è sia report leggibile sia input della fase `plan`. Nessuna scrittura su cluster o cloud.

### 3.2 `plan` (read-only)

Trasforma l'inventario in un **piano dichiarativo e versionabile** (vedi schema §7): per ogni workload la strategia scelta, ordine delle operazioni, mapping disco→node pool target, nomi degli snapshot, e il **tier di performance** in cui il sizing è stato quantizzato (vedi §5). Il piano è l'artefatto che una persona rivede e approva in PR prima di qualsiasi esecuzione.

### 3.3 `execute` (write, con gate)

Esegue il piano **un workload alla volta**, `--dry-run` di default, **idempotente e riprendibile**: ogni step verifica lo stato corrente prima di agire (snapshot già presente? disco già staccato? PVC nuovo già bound?). Implementa la macchina a stati non distruttiva descritta in §6, con gate manuali espliciti dove serve consistenza applicativa.

### 3.4 `verify` (read-only)

Pod `Running` sul node pool target, evento `SuccessfulAttachVolume`, tipo disco atteso, performance applicata, e un **health hook applicativo** pluggabile (la generalizzazione dell'heartbeat del field test: un comando/probe fornito dall'utente che ritorna 0 se i dati sono integri).

### 3.5 `tune` (write, online)

Cambia il `volumeAttributesClassName` su un PVC già bound per ritarare IOPS/throughput **senza downtime** (ModifyVolume). Usato sia per riconciliare i dischi convertiti che escono con default, sia per il re-sizing day-2 se il Monitoring mostra drift.

### 3.6 `rollback` / `cleanup` (write, con gate)

`rollback`: nel modello Copy-Migrate è ripuntare il workload al PVC sorgente (ancora vivo); nel modello Convert è il restore da snapshot. `cleanup`: elimina dischi sorgente e snapshot **solo** dopo che `verify` ha dato esito positivo e con conferma esplicita.

## 4. Sizing delle performance da dati reali

Il PD classico non espone IOPS provisionati da copiare: la performance è derivata da tipo + dimensione e limitata dalla VM. Quindi l'assess incrocia:

1. **Capacità teorica del sorgente** (tipo + size + cap della famiglia N2).
2. **Consumo reale osservato** da Cloud Monitoring (`instance/disk/read_ops_count`, `write_ops_count`, throughput), guardando **p95/p99 e picchi** su finestra lunga (settimane) per intercettare batch, backup, picchi periodici.

La raccomandazione è `max(picco osservato + headroom, soglia minima)`, **clampata** da:

- baseline gratuita Hyperdisk Balanced (3.000 IOPS / 140 MiB/s): sotto non ha senso;
- massimo per volume (160.000 IOPS / 2.400 MiB/s);
- **limite per-VM del target N4** (scala con le vCPU): si prende il minimo tra "ciò che serve" e "ciò che la VM target eroga davvero" — provisionare oltre è spreco.

Note: `pd-standard` è throughput-oriented (driver = MiB/s, non IOPS); se la migrazione cambia la taglia di vCPU, i cap si ricalcolano sul **target**. Se la storia metrica è corta o il pattern è molto burst-y → confidenza **bassa**, flag per revisione manuale invece di un numero secco.

## 5. Applicazione performance: una SC per tipo + VolumeAttributesClass

Decisione di design derivante dall'evidenza su VolumeAttributesClass (GA in Kubernetes 1.34, supportata da `pd.csi.storage.gke.io`, disponibile su GKE 1.35):

- **Una sola StorageClass per tipo di disco** (`hyperdisk-balanced`, `hyperdisk-balanced-high-availability`), **senza** IOPS/throughput dentro.
- La performance vive in un piccolo insieme di **VolumeAttributesClass** che fanno da profili (tier).
- Il PVC referenzia il profilo con `volumeAttributesClassName`.

Il tool **non genera un profilo per disco**: quantizza le raccomandazioni del sizing in **5–6 tier** (es. silver/gold/platinum…) e assegna a ciascun PVC il tier giusto. Poiché la VAC è **mutabile e online**, `tune` può promuovere/declassare un volume cambiando solo il riferimento — niente ricreazione, niente downtime. È anche il modo pulito per riconciliare i dischi usciti dal `convert` con i default.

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
# il PVC sceglie tipo (SC) e performance (VAC) separatamente
spec:
  storageClassName: hyperdisk-balanced
  volumeAttributesClassName: gold
```

## 6. Macchina a stati non distruttiva (Copy-Migrate)

Sequenza eseguita da `execute` per workload, con i gate evidenziati. Tutto idempotente.

```
[1] PRE-CHECK        verifica piano, quota, zone target, esistenza node pool N4
[2] APP-CONSISTENCY  ⛔ GATE: hook pre-detach (checkpoint DB / flush / quiesce)
                     scale-down workload → attesa detach (users: [])
[3] SNAPSHOT         crea snapshot del sorgente → attende READY → registra nome
[4] NEW DISK         crea NUOVO Hyperdisk da snapshot
                     (zonale: hyperdisk-balanced; regionale: -high-availability
                      con --replica-zones), con iops/throughput del tier
[5] NEW PV/PVC       crea PV statico + PVC che puntano al nuovo disco + VAC
[6] CUTOVER          patch workload: nuovo claimName + nodeSelector = n4-pool
                     rimuove guard di scheduling solo per QUESTO workload
[7] START            scale-up → attende Running + SuccessfulAttachVolume
[8] VERIFY           ⛔ GATE: health hook applicativo deve passare
[9] (manuale/cleanup) il SORGENTE resta intatto → rollback = ripunta al vecchio PVC
                     cleanup sorgente+snapshot SOLO dopo verify OK + conferma
```

Punti non distruttivi: il disco sorgente non viene mai mutato; fino allo step [9] esistono *contemporaneamente* sorgente e destinazione; il rollback non dipende dallo snapshot ma dal volume originale ancora vivo.

Per la fast-path `convert` (solo zonale), gli step [4]–[5] sono sostituiti dalla conversione in-place sullo stesso `volumeHandle`, ma [3] snapshot resta obbligatorio e il rollback torna a dipendere dallo snapshot.

## 7. Schema del piano (artefatto versionabile)

```yaml
plan:
  cluster: gke-pd-to-hyperdisk-test
  generatedAt: 2026-06-04T10:00:00Z
  defaults:
    strategy: copy-migrate          # non distruttivo
    targetNodePool: n4-pool
    headroomPct: 30
  rollout:                          # §2.2 — scelto dall'utente, default conservativo
    scope:                          # selettore: pvc|workload|namespace|label|nodepool|cluster
      type: label
      selector: "criticality=low"
    waves: [staging, prod-noncritical, prod-critical]
    sequencing: canary              # canary|risk-waves|nodepool-drain
    maxConcurrent: 1                # seriale per default
    drainNodePools: [n2-pool]       # endgame: svuota e poi elimina
  performanceTiers:                  # quantizzazione del sizing → VAC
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

Lo stato per-item rende `execute` riprendibile: alla ripartenza legge il piano + lo stato reale del cluster/cloud e salta ciò che è già fatto.

## 8. Guardrail trasversali (riepilogo)

- **Read-only first**: `assess`/`plan`/`verify` non scrivono mai. Rilasciabili e usabili in produzione da subito.
- **Dry-run di default** su tutto ciò che scrive; esecuzione reale solo con `--apply`.
- **Snapshot obbligatorio e bloccante** prima di qualsiasi mutazione, in entrambe le strategie.
- **Gate applicativi non aggirabili** per default (consistenza pre-detach, health post-attach); hook forniti dall'utente, perché il tool non può sapere come si fa il checkpoint di Postgres.
- **Scheduling guards** (taint/nodeSelector): unconverted resta su N2, migrato va su N4, niente atterra su famiglie incompatibili durante la finestra.
- **Idempotenza + stato persistito**: riprendibile dopo interruzione, niente azioni doppie.
- **Un workload alla volta** (e per gli StatefulSet, un ordinale alla volta con verifica tra uno e l'altro).
- **Inventario come fonte di verità**: colma il gap tra layer Compute (il disco diventa Hyperdisk) e layer Kubernetes (lo StorageClass non si riscrive).
- **Cleanup separato ed esplicito**: i sorgenti si eliminano solo dopo `verify` OK.

## 9. GitOps mode (Config Sync, Flux, ArgoCD)

In un cliente GitOps la **fonte di verità è Git** e il controller riconcilia in continuo: un `kubectl scale`/`patch` diretto viene visto come *drift* e annullato. Il caso che rompe il flusso: il tool scala a 0 per far staccare il disco → il reconciler riporta `replicas` al valore in Git → il pod riparte → il disco non si stacca mai → snapshot/convert bloccati. Il tool **non deve mai scrivere sul cluster live**.

### 9.1 Principio: separare le operazioni per proprietario

- **Layer Compute Engine** (snapshot, creazione nuovo Hyperdisk, convert, set IOPS/throughput): **non è in Git**. Il tool le esegue **sempre direttamente**.
- **Layer Kubernetes** (`replicas`, `nodeSelector`, `claimName`, PV/PVC, StorageClass, VolumeAttributesClass): **è in Git**. Il tool ci arriva via Git o sospendendo la riconciliazione, mai con scrittura diretta.

### 9.2 Due modalità di coordinamento

**`--gitops=suspend` (finestra orchestrata).** Sospende la riconciliazione del workload, esegue i passi imperativi + cloud, **committa lo stato finale in Git**, riprende. Più semplice, ma per la durata della finestra cluster ≠ Git: il tool deve ri-convergere pulito alla fine.

**`--gitops=pr` (Git-native, raccomandata per i critici).** Le modifiche K8s sono **commit/PR**; il reconciler le applica; il tool fa solo le operazioni cloud e orchestra i tempi osservando la riconciliazione. I gate diventano "PR mergiata & riconciliata". Sequenza tipica:

```
PR-1: scale-to-0 in Git  → attendi reconcile → attendi detach (users: [])
[cloud] snapshot + crea nuovo Hyperdisk da snapshot        (fuori da Git)
PR-2: PV statico + nuovo PVC + VAC, ripunta claimName,
      nodeSelector=n4-pool, scale-to-1  → attendi reconcile + attach
[verify] health hook → (rollback = revert del commit)
```

### 9.3 Matrice di detection e sospensione

| Controller | Detection (label/annotation) | Sospensione / ignore-drift |
|---|---|---|
| **ArgoCD** | `app.kubernetes.io/instance`, Application owner | disattiva `automated.selfHeal` o sync manuale; per singoli campi `ignoreDifferences` **+** `RespectIgnoreDifferences=true` nei `syncOptions` |
| **Flux** | `kustomize.toolkit.fluxcd.io/name`, `/namespace` | `flux suspend kustomization\|helmrelease`, o annotazione `kustomize.toolkit.fluxcd.io/reconcile: disabled`; `flux resume` alla fine |
| **Config Sync** | `configsync.gke.io/resource-id`, `app.kubernetes.io/managed-by: configmanagement.gke.io` | annotazione object-level `configmanagement.gke.io/managed: disabled` (dopo un primo sync pulito), o pausa di `RootSync`/`RepoSync` |

> Nota `RespectIgnoreDifferences`: senza di esso, `ignoreDifferences` in ArgoCD vale solo per la UI e **non** per il sync — il self-heal continuerebbe a sovrascrivere `replicas`/`nodeSelector`.

### 9.4 Impatti sulle fasi

- **`assess`** rileva il controller e **chi possiede ogni workload** (senza owner non sa dove committare); l'owner finisce nell'inventario.
- **`plan`** emette **due artefatti**: piano di operazioni cloud + set di patch Git (i diff da aprire come PR), reviewabili nello stesso flusso GitOps del cliente.
- **`execute`** gira in `suspend` o `pr`; in `pr` mode apre le PR e si ferma in attesa di merge+reconcile tra le fasi.
- **`rollback`** = revert del commit/PR; il modello non distruttivo paga perché il disco sorgente è ancora vivo.

### 9.5 Avvertenze specifiche

- **StatefulSet**: `volumeClaimTemplates` immutabili → il cambio storage passa per Git e spesso impone di ricreare lo STS (o `orphan` + ricrea), ordinale-per-ordinale via PR con verifica tra uno e l'altro.
- **Ordine in suspend-mode**: la sospensione/commit dello `scale-to-0` deve precedere il tentativo di detach, altrimenti il self-heal combatte col tool e il disco non si stacca. È il gotcha numero uno.

### 9.6 Schema del piano esteso (GitOps)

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
      patches:                       # diff K8s da committare, in ordine
        - id: pr-1-scale-down
          change: {replicas: 0}
        - id: pr-2-cutover
          change: {claimName: data-hd, nodeSelector: n4-pool, replicas: 1,
                   add: [pv-static.yaml, pvc-hd.yaml, vac-gold.yaml]}
      reconcileTimeoutSec: 600
```

## 10. Test end-to-end (copertura completa)

Obiettivo: coprire **ogni step** della macchina a stati e **ogni configurazione** possibile, con verifica esplicita delle garanzie di non distruttività e di integrità dati. La piramide è a tre livelli; gli e2e veri girano su **GKE reale** (PD CSI, Hyperdisk e `disks convert` non sono mockabili in modo fedele) in un progetto di test usa-e-getta con teardown garantito.

### 10.1 Livelli di test

- **Unit** (logica pura, niente cloud): matematica del sizing (capacità teorica, p95/p99, headroom, clamping su baseline/max-volume/cap per-VM), quantizzazione in tier VAC, classificazione zonale/regionale, parsing inventario, generazione del piano e dei diff Git, idempotenza della macchina a stati (decisione "skip vs act" data uno stato).
- **Integration** (mock/fake): client GCP fakeati e Kubernetes via `envtest` (apiserver+etcd senza nodi) per PVC/PV/SC/VAC, patch, watch eventi; mock dei controller GitOps per validare la generazione di PR/suspend.
- **E2E** (GKE reale): l'intero flusso, con i due node pool N2/N4, su cluster effimero.

### 10.2 Copertura per step (macchina a stati)

| Step | Caso felice | Casi di errore / negativi da coprire |
|---|---|---|
| `assess` | inventario corretto, classificazione e sizing | nessun dato Monitoring → confidenza *low*; PVC orfano; StorageClass che rigenererebbe PD; disco già Hyperdisk |
| `plan` | piano + diff Git coerenti | tier non rappresentabile; zona target senza node pool; quota insufficiente rilevata |
| pre-check | quota/zone/node pool OK | node pool N4 assente; zona del disco ≠ zona pool; permessi IAM mancanti |
| app-consistency gate | hook ritorna 0, scale-down, detach | hook fallisce → **stop, niente mutazione**; detach timeout (`users` non si svuota) |
| snapshot | snapshot READY, nome registrato | snapshot fallito → abort prima di toccare il disco; snapshot già esistente → idempotente |
| new disk | Hyperdisk creato con iops/throughput del tier | dimensione minima (`pd-standard` 200Gi); regionale con `--replica-zones`; iops oltre cap per-VM → clamp |
| new PV/PVC | bound al nuovo disco + VAC | `volumeHandle` errato; binding non riuscito; VAC inesistente |
| cutover | patch claimName/nodeSelector, guard rimossa | guard non rimossa → pod Pending; in GitOps senza PR mergiata → nessun effetto |
| start | Running + `SuccessfulAttachVolume` | attach fallito su N4; pod CrashLoop; zona errata |
| verify | health hook passa, tipo disco atteso | hook fallisce → trigger rollback; performance non applicata |
| `tune` | cambio VAC online, ModifyVolume OK | downgrade/upgrade; driver non supporta ModifyVolume; valore oltre cap |
| `rollback` | ripunta a PVC sorgente / restore snapshot | sorgente già eliminato (deve fallire se cleanup precoce); revert PR |
| `cleanup` | elimina sorgente+snapshot dopo verify | blocca se `verify` non OK; conferma esplicita richiesta |

### 10.3 Matrice di configurazione (combinatoria)

Ogni riga va testata e2e almeno una volta; le combinazioni ad alto rischio in CI per-release.

- **Scope disco**: zonale × regionale
- **Tipo sorgente**: `pd-balanced`, `pd-ssd`, `pd-standard`
- **Strategia**: `copy-migrate` (default) × `convert` (solo zonale)
- **Target**: `hyperdisk-balanced` (zonale) × `hyperdisk-balanced-high-availability` (regionale, replica-zones)
- **Workload**: Deployment RWO 1 replica × StatefulSet multi-ordinale × **operator-managed** (CRD nota, es. CloudNativePG)
- **Performance**: tier VAC esplicito × default post-convert × `tune` day-2
- **Sizing confidence**: high (auto) × low (flag manuale)
- **GitOps**: none × ArgoCD × Flux × Config Sync, ciascuno in `suspend` × `pr`
- **Esecuzione**: `--dry-run` × `--apply` × **ripresa dopo interruzione** a ogni step
- **Scope & sequencing** (§2.2): PVC singolo × workload × namespace × label-cohort × **node-pool drain**; canary × wave per rischio; concorrenza seriale × `--max-concurrent=N`

Casi esplicitamente **non supportati** da verificare che vengano *rifiutati con chiarezza*: regionale + `convert`; RWX/multi-attach; convert su disco ancora attaccato; **disk-surgery su risorsa operator-managed**; **CRD ignota** (operatore non nel registry) → stop con messaggio SME-review.

### 10.4 Test di iniezione guasti (resilienza & idempotenza)

- **Kill del tool a ogni step** → riavvio: deve riprendere senza azioni doppie (nessun secondo snapshot, nessun disco duplicato) e senza corrompere lo stato.
- **Timeout di detach** (workload che non scende) → niente conversione, errore chiaro, sorgente intatto.
- **Fallimento conversione/creazione disco** → rollback automatico allo stato pre-mutazione.
- **Conflitto self-heal GitOps**: con reconciler attivo e senza suspend/PR, il tool deve **rilevare il drift e fermarsi**, non entrare in loop.
- **Fallimento health hook post-attach** → rollback al PVC sorgente (Copy-Migrate) o a snapshot (Convert).

### 10.5 Garanzie da asserire esplicitamente

- **Non distruttività**: in Copy-Migrate, per tutta la durata fino a `cleanup`, il disco sorgente **esiste ed è riattaccabile** (assert su Compute Engine).
- **Integrità dati**: il file di test (heartbeat generalizzato) contiene **righe pre- e post-migrazione** nello stesso volume; checksum del dataset identico prima/dopo.
- **Idempotenza**: due esecuzioni consecutive del piano producono lo stesso stato finale (seconda è no-op).
- **Performance applicata**: il disco target espone gli `provisionedIops`/`provisionedThroughput` del tier; dopo `tune`, i valori aggiornati online senza riavvio del pod.
- **GitOps convergenza**: a fine migrazione cluster == Git (nessun drift residuo); il revert del commit ripristina lo stato precedente.
- **Rollout corretto** (§2.2): le dipendenze non vengono spezzate tra wave; dopo un `nodepool-drain` il pool N2 risulta **vuoto e eliminabile**; `--max-concurrent` non supera mai N migrazioni attive in parallelo.
- **Operator-managed** (§2.3): il tool **non tocca mai** PVC/StatefulSet direttamente su risorse gestite da CRD (assert: nessuna patch a oggetti con `ownerReference` a una CRD); pilota solo il CR; durante il cutover il membro sorgente resta in sync prima dello switchover; **CRD ignota → esecuzione rifiutata** senza alcuna mutazione.

### 10.6 Harness e criteri di uscita

- Cluster e2e provisionati on-demand (Terraform/`gcloud`) in progetto isolato, **teardown garantito** anche su fallimento (trap/defer), budget/quota dedicati.
- Dati sintetici riproducibili; finestra Monitoring simulata per i test di sizing (o backfill controllato).
- **Exit gate della release**: 100% degli step in §10.2 verdi sulla matrice core (zonale+regionale, copy-migrate, none+un controller GitOps), tutti i casi "non supportati" rifiutati correttamente, e i cinque assert di §10.5 superati.

## 11. Stack tecnico (Go)

- **CLI**: `spf13/cobra` + `viper` per config/flag.
- **GCP**: `cloud.google.com/go/compute/apiv1` (dischi, snapshot, node pool), `cloud.google.com/go/container` (GKE), `cloud.google.com/go/monitoring` (sizing).
- **Kubernetes**: `k8s.io/client-go` (PVC/PV/StorageClass/VolumeAttributesClass, patch deployment, watch eventi attach).
- **Stato/piano**: file YAML versionabile (no DB); opzionale lock su GCS per esecuzioni concorrenti.
- Distribuzione: singolo binario statico.

## 12. Roadmap consigliata

1. **MVP read-only**: `assess` + `plan`, incluso il sizing da Monitoring, la classificazione zonale/regionale e la detection GitOps. Valore immediato, rischio zero, sbloccabile in produzione subito.
2. **`execute` Copy-Migrate** (default non distruttivo) con dry-run, snapshot, gate e idempotenza, prima per volumi zonali singoli (Deployment RWO), modalità non-GitOps.
3. **`verify` + `tune`** (VolumeAttributesClass) e supporto regionale (HA).
4. **GitOps mode** (`suspend` poi `pr`) per i tre controller, e gestione StatefulSet ordinale-per-ordinale.
5. **Strategia `operator-managed`** (§2.3): detection via `ownerReferences`, operator registry, cutover via CR per il primo operatore noto (es. CloudNativePG), e rifiuto pulito delle CRD ignote.
6. **`rollback`/`cleanup`** completi e suite e2e sulla matrice core (§10).

---

*Tutta la logica di scrittura va validata in cluster non di produzione prima di girarla su dati critici. Il default del tool è e resta non distruttivo: il sorgente sopravvive fino a validazione superata.*
