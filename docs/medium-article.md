# Migrating GKE Workloads from Persistent Disk to Hyperdisk: A Safe Path from N2 to N4

*A hands-on field test of moving stateful GKE workloads onto fourth-generation compute, and the storage migration playbook I wish I'd had before I started.*

---

If you run stateful workloads on Google Kubernetes Engine, you will eventually want to move them onto fourth-generation machines like N4. The performance and price-performance gains are real. But there's a catch that trips up a lot of teams the first time they try it: **N4, N4D, and N4A don't support Persistent Disk at all.** They support Hyperdisk only.

That single fact turns what looks like a routine node-pool swap into a storage migration. Your `pd-balanced` and `pd-ssd` volumes can't simply follow your pods onto N4. The disk underneath has to become a Hyperdisk first.

I wanted to know exactly how that works in practice — not in theory, not in a slide — so I built a GKE cluster, ran a continuously-writing stateful workload on it, and migrated it end to end from N2 with Persistent Disk to N4 with Hyperdisk. Then I did it again with regional disks, where the story changes in an important way.

This article walks through what I tested, what worked, what failed, and the operational playbook that came out of it. If you're planning this migration for anything that matters, the second half is the part to read twice.

## The core question

The mechanism that makes this migration possible is a Compute Engine command: `gcloud compute disks convert`. It converts a Persistent Disk volume into a Hyperdisk volume *in place*, at the Compute Engine layer.

But GKE volumes aren't raw Compute Engine disks. They're Kubernetes objects — a `PersistentVolumeClaim` bound to a `PersistentVolume`, provisioned by the Persistent Disk CSI driver (`pd.csi.storage.gke.io`). The PV points at the underlying disk through a `volumeHandle`. So the real question was:

> Can a Kubernetes PVC/PV backed by the GKE CSI driver survive an in-place Compute Engine disk conversion from Persistent Disk to Hyperdisk, and then mount cleanly on an N4 node — with the data intact?

Short answer: **yes, for zonal disks.** And there's a separate, supported path for regional disks. Let me show you both.

## The test setup

I created a GKE Standard cluster on `n2-standard-2` nodes with `pd-balanced` boot disks, in `europe-west1-b`. (An org policy blocked external IPs, so the cluster used private nodes behind an existing Cloud NAT — a detail worth flagging because it's the kind of environment most production clusters actually live in.)

The workload was deliberately simple: a `busybox` deployment writing a timestamp and its pod hostname to a file on a mounted volume every five seconds.

```yaml
command:
  - sh
  - -c
  - |
    while true; do
      date -Iseconds >> /data/heartbeat.log
      hostname >> /data/heartbeat.log
      sleep 5
    done
```

That heartbeat file is the whole point. If data survives the migration, I'll see pre-migration lines (written by the N2 pod) and post-migration lines (written by the N4 pod) in the *same file*. No ambiguity.

The volume was a standard CSI-provisioned `pd-balanced` PVC:

```yaml
apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata:
  name: pd-balanced-test
provisioner: pd.csi.storage.gke.io
volumeBindingMode: WaitForFirstConsumer
allowVolumeExpansion: true
parameters:
  type: pd-balanced
```

Once the PVC bound, GKE created a Compute Engine disk named after the PV (`pvc-13843ff8-...`), `pd-balanced`, attached to the N2 node. The pod was running and writing. Time to migrate.

## The zonal path: in-place conversion

First I added an N4 node pool to the same cluster, with Hyperdisk Balanced as the node boot disk — and a temporary taint so nothing would schedule there before I was ready:

```bash
gcloud container node-pools create n4-pool \
  --cluster=gke-pd-to-hyperdisk-test \
  --zone=europe-west1-b \
  --machine-type=n4-standard-2 \
  --num-nodes=1 \
  --disk-type=hyperdisk-balanced \
  --disk-size=50 \
  --node-taints=migration-test=true:NoSchedule
```

That taint is the first piece of the safety story. During a migration window you do *not* want a pod with an unconverted disk accidentally landing on an N4 node it can't mount, or a converted workload drifting back to N2. Scheduling guards make the migration deterministic.

The conversion itself is where the discipline matters. The sequence was:

**1. Stop writes and detach the disk.** A `ReadWriteOnce` volume can't be converted while it's attached, so I scaled the deployment to zero and waited for the disk to fully detach:

```bash
kubectl scale deploy pv-writer --replicas=0
kubectl wait --for=delete pod -l app=pv-writer --timeout=180s
```

Then I polled the Compute Engine disk until its `users` field went empty — that's the signal it's truly detached, not just that the pod is gone:

```text
users: []
type: pd-balanced
status: READY
```

**2. Take a safety snapshot.** Before touching the disk, I snapshotted it. `gcloud compute disks convert` is a permanent operation; the snapshot is your rollback.

```bash
gcloud compute disks snapshot pvc-13843ff8-... \
  --zone=europe-west1-b \
  --snapshot-names=pvc-13843ff8-...-before-hyperdisk
```

**3. Convert.** With the disk detached and snapshotted:

```bash
gcloud compute disks convert pvc-13843ff8-... \
  --zone=europe-west1-b \
  --target-disk-type=hyperdisk-balanced
```

The conversion took under a minute on a 20 GiB disk. Afterward:

```text
type: hyperdisk-balanced
sizeGb: 20
status: READY
provisionedIops: 3120
provisionedThroughput: 170
users: []
```

**4. Move the workload to N4.** I removed the taint, patched the deployment's `nodeSelector` to target `n4-pool`, and scaled back up:

```bash
kubectl patch deploy pv-writer --type='json' -p='[
  {"op":"replace",
   "path":"/spec/template/spec/nodeSelector/cloud.google.com~1gke-nodepool",
   "value":"n4-pool"}
]'
kubectl scale deploy pv-writer --replicas=1
```

The pod came up on N4, and Kubernetes confirmed the attach:

```text
Normal  SuccessfulAttachVolume  AttachVolume.Attach succeeded for
  volume "pvc-13843ff8-..."
Normal  Started                 Container started
```

And the heartbeat file? Both eras, same file:

```text
2026-06-03T15:08:33+00:00   <- written on N2, pd-balanced
pv-writer-9dbbb975f-ks7q4
...
2026-06-03T15:11:20+00:00   <- written on N4, hyperdisk-balanced
pv-writer-959b587f4-mrh75
```

The same PVC/PV survived an in-place disk-type change and a move to a completely different machine family, with zero data loss.

## The one thing that surprised me: Kubernetes doesn't notice

Here's the subtlety that has real operational consequences. After the conversion, the underlying Compute Engine disk was `hyperdisk-balanced`. But the Kubernetes objects hadn't changed at all:

```yaml
spec:
  storageClassName: pd-balanced-test     # still says "pd-balanced"
  csi:
    driver: pd.csi.storage.gke.io
    volumeHandle: projects/.../disks/pvc-13843ff8-...
```

The PV and PVC kept working only because the `volumeHandle` still points to the same disk *name*. The conversion happened a layer below Kubernetes' awareness. The `StorageClass` still says `pd-balanced`. Kubernetes never rewrites that metadata.

This is fine for the converted volume itself — it works. But it creates three traps for the unwary:

- **Inventory drift.** Tooling that classifies volumes by their StorageClass will report this disk as Persistent Disk forever, even though it's now Hyperdisk.
- **New volumes regress.** Any *new* PVC created from `pd-balanced-test` will provision a fresh Persistent Disk — which won't work on N4.
- **StatefulSet scale-out.** A `volumeClaimTemplate` still referencing the old StorageClass will hand out Persistent Disks to new ordinals.

So the conversion fixes the disk in front of you, but not your future. You need a separate Hyperdisk StorageClass for anything new:

```yaml
apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata:
  name: hyperdisk-balanced
provisioner: pd.csi.storage.gke.io
volumeBindingMode: WaitForFirstConsumer
allowVolumeExpansion: true
parameters:
  type: hyperdisk-balanced
  provisioned-iops-on-create: "3000"
  provisioned-throughput-on-create: "140Mi"
```

## The regional path: where in-place stops working

Plenty of production workloads use regional Persistent Disks for cross-zone durability. So I ran the whole test again with regional `pd-balanced`, `pd-ssd`, and `pd-standard` disks, replicated across `europe-west1-b` and `europe-west1-c`.

The in-place conversion command failed immediately — for all three:

```text
ERROR: (gcloud.compute.disks.convert) Invalid value for [--region]:
Regional disks are not supported for this command.
```

`gcloud compute disks convert` is a zonal-only operation. There's no in-place path for regional disks. This is the single biggest gotcha in the whole migration, because the technique that works perfectly for zonal disks simply doesn't exist for regional ones.

The supported path is **snapshot and restore** into a new Hyperdisk Balanced High Availability disk (the multi-zone Hyperdisk type that replaces a regional PD):

```bash
gcloud compute disks create hdbha-from-rpd-balanced \
  --region=europe-west1 \
  --replica-zones=europe-west1-b,europe-west1-c \
  --type=hyperdisk-balanced-high-availability \
  --size=20GiB \
  --source-snapshot=pvc-1d025f5e-...-before-hdbha \
  --provisioned-iops=3000 \
  --provisioned-throughput=140
```

Then you create *new* static PV/PVC objects pointing at the new disk, repoint the workload, and move it to N4. I did this for all three regional source types. All three pods came up on N4, all three Hyperdisk Balanced HA volumes attached, and every heartbeat file again showed both pre- and post-migration lines.

The crucial difference: with regional disks, **the Kubernetes objects change.** You're not keeping the same PV — you're creating a new disk, a new PV, and a new PVC, then cutting the workload over to them. Existing regional PD PVCs will not become Hyperdisk HA PVCs in place. Plan for the object churn.

## Two paths, side by side

| Source disk | Migration method | Same K8s PV/PVC? | Pod on N4 verified |
|---|---|---|---|
| Zonal `pd-balanced` | In-place `disks convert` | Yes | ✅ |
| Regional `pd-balanced` | Snapshot → new HDBHA disk | No (new objects) | ✅ |
| Regional `pd-ssd` | Snapshot → new HDBHA disk | No (new objects) | ✅ |
| Regional `pd-standard` | Snapshot → new HDBHA disk | No (new objects) | ✅ |

## The safe-migration playbook

Both paths work, but neither is zero-downtime for `ReadWriteOnce` volumes — the disk has to detach, which means the pod has to stop. Here's how to do this safely for workloads that matter.

**Plan a maintenance window.** For RWO volumes, conversion requires detach, and detach requires stopping the pod. Don't pretend otherwise. If you need true continuity, that has to come from application-level replication and cutover, not from the disk migration.

**Get application consistency before you detach.** Stop writes cleanly, flush buffers, complete database checkpoints. For databases, prefer application-native backup or replication over filesystem-level consistency, and never convert a disk after an unclean shutdown.

**Always snapshot first.** Take the snapshot immediately before conversion and keep it until the workload has passed functional validation on N4. Since `convert` is permanent, this snapshot — plus your previous manifest and scheduling constraints — *is* your rollback plan.

**Gate scheduling throughout.** Use taints and node selectors so unconverted workloads stay on N2/N2D and converted ones move to N4/N4D, with nothing landing on an incompatible node mid-window. The repeatable loop is: create the N4 pool with a `NoSchedule` taint, convert one disk, patch that one workload, remove the guard for it only, verify, repeat.

**Keep a migration inventory.** Because Kubernetes won't update StorageClass metadata, track it yourself — namespace, workload, PVC, PV, disk name, old and new disk type, target node pool, conversion timestamp, snapshot name, and validation status. This is the only reliable source of truth during a fleet-wide migration.

**Create Hyperdisk StorageClasses for new volumes**, and tune IOPS and throughput deliberately. The test disk landed on 3,120 IOPS / 170 MBps by default; real workloads should be sized against actual needs and the limits of the machine type and disk count, not left to defaults.

**Mind zonal vs. regional topology.** Zonal disks stay pinned to their zone, so the N4 target pool must have nodes in that same zone. For anything regional, the target is `hyperdisk-balanced-high-availability`, and you're on the snapshot-restore path with new Kubernetes objects.

**Treat StatefulSets with extra care.** Convert one ordinal at a time, hold strict pod-disruption controls, verify each PVC/disk pair before advancing, and update `volumeClaimTemplates` for future scale-out. When you want a genuinely clean end state, it's often better to stand up a new StatefulSet on Hyperdisk PVCs and migrate data into it.

## The takeaway

Moving GKE workloads to N4 is, underneath, a storage migration — because N4 speaks Hyperdisk and nothing else. The good news from the field is that the path is solid and the data survives, on both routes:

- **Zonal Persistent Disks** can be converted in place with `gcloud compute disks convert` once detached. The same PV/PVC keeps working.
- **Regional Persistent Disks** can't be converted in place. Snapshot them and restore into a new Hyperdisk Balanced HA disk, then cut the workload over to new Kubernetes objects.

The trap to internalize is that the Compute Engine layer and the Kubernetes layer don't converge on their own. The disk becomes Hyperdisk; the StorageClass metadata doesn't. Bridge that gap with inventory, scheduling guards, fresh Hyperdisk StorageClasses, and application-aware consistency — and an N2-to-N4 migration becomes a controlled, repeatable operation instead of a leap of faith.

---

*Test environment: GKE Standard 1.35, `europe-west1-b`, N2 and N4 node pools, validated June 2026. Always test the full sequence in a non-production cluster before running it against critical data.*

### Further reading

- [Change the disk type / Migrate to Hyperdisk](https://cloud.google.com/compute/docs/disks/migrate-to-hyperdisk)
- [`gcloud compute disks convert`](https://cloud.google.com/sdk/gcloud/reference/compute/disks/convert)
- [Google Cloud Hyperdisk overview](https://cloud.google.com/compute/docs/disks/hyperdisks)
- [About Hyperdisk for GKE](https://cloud.google.com/kubernetes-engine/docs/concepts/hyperdisk)
- [Scale your storage performance with Hyperdisk on GKE](https://cloud.google.com/kubernetes-engine/docs/how-to/persistent-volumes/hyperdisk)
- [Migrate MySQL from Persistent Disk to Hyperdisk in GKE](https://cloud.google.com/kubernetes-engine/docs/tutorials/stateful-workloads/migrate-mysql-to-hyperdisk)
