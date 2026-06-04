# GKE Persistent Disk to Hyperdisk Migration Test: N2 to N4

Date: 2026-06-03  
Project: `giorgioc-cloud-apps`  
Organization context: `giorgioc.altostrat.com`  
Cluster: `gke-pd-to-hyperdisk-test`  
Zone: `europe-west1-b`

## 1. Problem Statement

The goal was to validate how to migrate GKE workloads from older Compute Engine machine families using classic Persistent Disk volumes to newer N4 nodes that require Hyperdisk-backed storage.

The specific scenario tested was:

- Start with a GKE Standard cluster running on `n2-standard-2`.
- Run a Kubernetes workload with a `PersistentVolumeClaim` provisioned as `pd-balanced`.
- Convert the underlying Compute Engine Persistent Disk in place to `hyperdisk-balanced` using `gcloud compute disks convert`.
- Reschedule the same workload, using the same Kubernetes PVC/PV, onto an `n4-standard-2` node pool.
- Verify that the pod starts successfully on N4 and that the existing persistent data remains readable.

The key question was whether a Kubernetes PVC/PV backed by the GKE Persistent Disk CSI driver can survive an in-place Compute Engine disk conversion from Persistent Disk to Hyperdisk and then be mounted on an N4 node.

## 2. Documentation Sources

Official documentation consulted:

- `gcloud compute disks convert`:  
  https://cloud.google.com/sdk/gcloud/reference/compute/disks/convert

- Convert Persistent Disk to Hyperdisk / Hyperdisk migration concepts:  
  https://cloud.google.com/compute/docs/disks/migrate-to-hyperdisk

- Hyperdisk overview and supported capabilities:  
  https://cloud.google.com/compute/docs/disks/hyperdisks

- Hyperdisk with GKE persistent volumes:  
  https://cloud.google.com/kubernetes-engine/docs/how-to/persistent-volumes/hyperdisk

- GKE Hyperdisk concepts:  
  https://cloud.google.com/kubernetes-engine/docs/concepts/hyperdisk

- GKE stateful workload migration example to Hyperdisk:  
  https://cloud.google.com/kubernetes-engine/docs/tutorials/stateful-workloads/migrate-mysql-to-hyperdisk

Relevant interpretation from the docs:

- `gcloud compute disks convert` operates at the Compute Engine disk layer, not at the Kubernetes object layer.
- The Kubernetes `PersistentVolume` continues to point to the disk by `volumeHandle`.
- The Kubernetes `StorageClass` metadata is not rewritten by the conversion.
- N4 node pools should use Hyperdisk-compatible storage.
- For GKE, the Persistent Disk CSI driver `pd.csi.storage.gke.io` is the relevant storage driver for this path.

## 3. Environment Constraints Encountered

The first cluster creation attempt failed because the organization policy blocks external IPs on VM instances:

```text
Constraint constraints/compute.vmExternalIpAccess violated
```

The test was adapted by creating the cluster with private nodes:

```bash
--enable-private-nodes
--master-ipv4-cidr=172.16.10.0/28
```

The project already had a Cloud Router and Cloud NAT configured on `app-net`, covering all subnet ranges:

```text
router: router
nat: nat
source ranges: ALL_SUBNETWORKS_ALL_IP_RANGES
```

The cluster also had master authorized networks enabled. The client public IP was temporarily authorized:

```bash
gcloud container clusters update gke-pd-to-hyperdisk-test \
  --zone=europe-west1-b \
  --enable-master-authorized-networks \
  --master-authorized-networks=81.56.5.190/32
```

## 4. Infrastructure Created

### 4.1 Dedicated Subnet

A dedicated subnet was created in the existing `app-net` VPC:

```bash
gcloud compute networks subnets create gke-hd-test-subnet \
  --network=app-net \
  --region=europe-west1 \
  --range=10.20.0.0/24 \
  --secondary-range=gke-hd-test-pods=10.21.0.0/20,gke-hd-test-services=10.22.0.0/24
```

### 4.2 GKE Cluster on N2

The working cluster was created as a private-node GKE Standard cluster:

```bash
gcloud container clusters create gke-pd-to-hyperdisk-test \
  --zone=europe-west1-b \
  --num-nodes=1 \
  --machine-type=n2-standard-2 \
  --disk-type=pd-balanced \
  --disk-size=50 \
  --enable-ip-alias \
  --network=app-net \
  --subnetwork=gke-hd-test-subnet \
  --cluster-secondary-range-name=gke-hd-test-pods \
  --services-secondary-range-name=gke-hd-test-services \
  --enable-private-nodes \
  --master-ipv4-cidr=172.16.10.0/28 \
  --release-channel=regular
```

Result:

```text
Cluster: gke-pd-to-hyperdisk-test
Location: europe-west1-b
Version: 1.35.3-gke.1389002
Initial node pool: default-pool
Initial machine type: n2-standard-2
Status: RUNNING
```

## 5. Test Workload and Initial Persistent Disk

The test workload used:

- StorageClass: `pd-balanced-test`
- PVC: `data-pd`
- Deployment: `pv-writer`
- Image: `busybox:1.36`
- Mount path: `/data`
- Test file: `/data/heartbeat.log`

The workload wrote timestamps and pod hostnames to the persistent volume every five seconds.

StorageClass:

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

PVC:

```yaml
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: data-pd
spec:
  storageClassName: pd-balanced-test
  accessModes:
    - ReadWriteOnce
  resources:
    requests:
      storage: 20Gi
```

Deployment:

```yaml
apiVersion: apps/v1
kind: Deployment
metadata:
  name: pv-writer
spec:
  replicas: 1
  selector:
    matchLabels:
      app: pv-writer
  template:
    metadata:
      labels:
        app: pv-writer
    spec:
      nodeSelector:
        cloud.google.com/gke-nodepool: default-pool
      containers:
        - name: writer
          image: busybox:1.36
          command:
            - sh
            - -c
            - |
              while true; do
                date -Iseconds >> /data/heartbeat.log
                hostname >> /data/heartbeat.log
                sleep 5
              done
          volumeMounts:
            - name: data
              mountPath: /data
      volumes:
        - name: data
          persistentVolumeClaim:
            claimName: data-pd
```

The PVC bound successfully:

```text
PVC: data-pd
PV: pvc-13843ff8-1153-4e19-9baf-6a32261edaf2
Capacity: 20Gi
StorageClass: pd-balanced-test
Access mode: RWO
```

The underlying Compute Engine disk was:

```text
name: pvc-13843ff8-1153-4e19-9baf-6a32261edaf2
type: pd-balanced
size: 20Gi
attached to: N2 default-pool node
```

The pod was initially running on N2:

```text
pod: pv-writer-9dbbb975f-ks7q4
node: gke-gke-pd-to-hyperdisk--default-pool-dad8f754-bhrs
node pool: default-pool
machine type: n2-standard-2
```

## 6. N4 Node Pool Creation

An N4 node pool was created with Hyperdisk Balanced as the node boot disk type:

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

The temporary taint prevented accidental scheduling before the workload volume was converted:

```text
migration-test=true:NoSchedule
```

The N4 node came up successfully:

```text
node pool: n4-pool
machine type: n4-standard-2
status: Ready
```

## 7. Disk Migration Progression

### 7.1 Stop the Workload

The deployment was scaled down to stop writes and allow the disk to detach:

```bash
kubectl scale deploy pv-writer --replicas=0
kubectl wait --for=delete pod -l app=pv-writer --timeout=180s
```

### 7.2 Wait for Disk Detach

The disk was polled until the Compute Engine `users` field became empty:

```bash
gcloud compute disks describe pvc-13843ff8-1153-4e19-9baf-6a32261edaf2 \
  --zone=europe-west1-b \
  --format='yaml(name,type,status,users)'
```

Before detach:

```text
users:
- .../instances/gke-gke-pd-to-hyperdisk--default-pool-dad8f754-bhrs
```

After detach:

```text
users: []
type: pd-balanced
status: READY
```

### 7.3 Create a Safety Snapshot

A safety snapshot was created before conversion:

```bash
gcloud compute disks snapshot pvc-13843ff8-1153-4e19-9baf-6a32261edaf2 \
  --zone=europe-west1-b \
  --snapshot-names=pvc-13843ff8-1153-4e19-9baf-6a32261edaf2-before-hyperdisk
```

Snapshot start:

```text
2026-06-03T15:09:35Z
```

### 7.4 Convert the Disk In Place

The Persistent Disk was converted to Hyperdisk Balanced:

```bash
gcloud compute disks convert pvc-13843ff8-1153-4e19-9baf-6a32261edaf2 \
  --zone=europe-west1-b \
  --target-disk-type=hyperdisk-balanced
```

Conversion start:

```text
2026-06-03T15:10:05Z
```

Conversion end:

```text
2026-06-03T15:11:01Z
```

Post-conversion disk state:

```text
name: pvc-13843ff8-1153-4e19-9baf-6a32261edaf2
type: hyperdisk-balanced
sizeGb: 20
status: READY
provisionedIops: 3120
provisionedThroughput: 170
users: []
```

## 8. Rescheduling the Pod on N4

The temporary taint was removed from the N4 node:

```bash
kubectl taint nodes -l cloud.google.com/gke-nodepool=n4-pool \
  migration-test=true:NoSchedule-
```

The deployment was patched to target the N4 node pool:

```bash
kubectl patch deploy pv-writer \
  --type='json' \
  -p='[
    {
      "op": "replace",
      "path": "/spec/template/spec/nodeSelector/cloud.google.com~1gke-nodepool",
      "value": "n4-pool"
    }
  ]'
```

The deployment was scaled back up:

```bash
kubectl scale deploy pv-writer --replicas=1
kubectl rollout status deploy/pv-writer --timeout=180s
```

The pod started successfully on N4:

```text
pod: pv-writer-959b587f4-mrh75
status: Running
node: gke-gke-pd-to-hyperdisk-test-n4-pool-d5091bb9-2rxk
node pool: n4-pool
machine type: n4-standard-2
```

Kubernetes events confirmed successful volume attachment:

```text
Normal  Scheduled               Successfully assigned default/pv-writer-959b587f4-mrh75 to gke-gke-pd-to-hyperdisk-test-n4-pool-d5091bb9-2rxk
Normal  SuccessfulAttachVolume  AttachVolume.Attach succeeded for volume "pvc-13843ff8-1153-4e19-9baf-6a32261edaf2"
Normal  Started                 Container started
```

The Compute Engine disk was attached to the N4 instance:

```text
type: hyperdisk-balanced
users:
- .../instances/gke-gke-pd-to-hyperdisk-test-n4-pool-d5091bb9-2rxk
```

The persistent file contained both pre-migration and post-migration lines:

```text
2026-06-03T15:08:33+00:00
pv-writer-9dbbb975f-ks7q4
...
2026-06-03T15:11:20+00:00
pv-writer-959b587f4-mrh75
```

This confirmed that the same PVC/PV remained usable after the disk conversion and after the pod was rescheduled onto N4.

## 9. Kubernetes Object State After Conversion

The Kubernetes PV retained its original metadata:

```yaml
spec:
  storageClassName: pd-balanced-test
  csi:
    driver: pd.csi.storage.gke.io
    fsType: ext4
    volumeHandle: projects/giorgioc-cloud-apps/zones/europe-west1-b/disks/pvc-13843ff8-1153-4e19-9baf-6a32261edaf2
```

Important observation:

- The underlying disk became `hyperdisk-balanced`.
- The Kubernetes `PV` and `PVC` continued to work because the `volumeHandle` still pointed to the same Compute Engine disk name.
- The Kubernetes `StorageClass` name remained `pd-balanced-test`.
- Kubernetes did not rewrite the PVC/PV metadata to a Hyperdisk StorageClass.

This is acceptable for existing converted volumes, but it is operationally important. Future PVC creation must use a proper Hyperdisk StorageClass if the workload is intended to run on N4/N4D.

## 10. Test Outcome

The test succeeded.

Validated behavior:

- A GKE CSI-provisioned `pd-balanced` PVC can be converted in place at the Compute Engine disk layer using `gcloud compute disks convert`.
- After conversion to `hyperdisk-balanced`, the same PV/PVC can be mounted by a pod scheduled on an N4 node.
- Existing filesystem data remained intact.
- The disk had to be detached before conversion.
- Kubernetes `StorageClass` metadata did not change after conversion.
- The migration required workload downtime for the tested simple RWO volume.

The practical migration sequence was:

```text
N2 pod + pd-balanced PVC
-> stop pod
-> wait for disk detach
-> safety snapshot
-> gcloud compute disks convert to hyperdisk-balanced
-> remove N4 scheduling guard
-> patch workload nodeSelector to N4
-> restart pod
-> verify data and volume attachment
```

## 11. Recommendations for Critical Applications

### 11.1 Do Not Treat This as a Zero-Downtime Storage Migration

For RWO volumes, the disk must be detached before conversion. For most applications this means stopping the pod or otherwise ensuring the volume is no longer mounted.

For critical applications, plan an explicit maintenance window unless the application supports replication-based cutover.

### 11.2 Ensure Application-Level Consistency Before Detach

Before scaling down the workload:

- Stop writes cleanly.
- Flush application buffers.
- Ensure database checkpoints are complete.
- Prefer application-native backup or replication where available.
- Avoid converting a disk after an unclean shutdown.

For databases, do not rely only on filesystem-level consistency unless that is already part of the database recovery design.

### 11.3 Always Create a Safety Snapshot

Take a snapshot immediately before conversion:

```bash
gcloud compute disks snapshot DISK_NAME \
  --zone=ZONE \
  --snapshot-names=DISK_NAME-before-hyperdisk
```

Keep the snapshot until the workload has passed functional validation on N4/N4D.

### 11.4 Gate Scheduling During Migration

Use taints, node selectors, affinities, or controlled rollout sequencing so that:

- Workloads with unconverted Persistent Disks remain on N2/N2D.
- Workloads with converted Hyperdisks can move to N4/N4D.
- No pod accidentally lands on an incompatible node family during the migration window.

A safe pattern is:

```text
Create N4 pool with NoSchedule taint
Convert selected disk
Patch selected workload
Remove or tolerate taint only for migrated workload
Verify
Repeat
```

### 11.5 Treat Kubernetes StorageClass Metadata Carefully

After conversion, the existing PVC/PV may still show the old StorageClass.

This means:

- Inventory systems may incorrectly classify the volume as Persistent Disk.
- Future PVCs from the old StorageClass will still create Persistent Disk volumes.
- StatefulSet `volumeClaimTemplates` may still refer to the old StorageClass.

For production, maintain an explicit migration inventory mapping:

```text
namespace
workload
pvc
pv
disk name
old disk type
new disk type
node pool target
conversion timestamp
snapshot name
validation status
```

### 11.6 Create a New Hyperdisk StorageClass for New Volumes

For newly provisioned volumes intended for N4/N4D, use a Hyperdisk StorageClass, for example:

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

Adjust IOPS and throughput based on actual workload needs and Google Cloud limits.

### 11.7 Validate Hyperdisk Performance Settings

The test disk ended up with:

```text
provisionedIops: 3120
provisionedThroughput: 170
```

For production, explicitly review and set performance if needed:

```bash
gcloud compute disks update DISK_NAME \
  --zone=ZONE \
  --provisioned-iops=IOPS \
  --provisioned-throughput=THROUGHPUT
```

The effective workload performance is also constrained by:

- Machine type limits.
- Number of attached disks per node.
- Hyperdisk per-volume configuration.
- Filesystem and application I/O behavior.

### 11.8 Validate Zone and Topology Constraints

The tested PV remained zonal:

```yaml
nodeAffinity:
  required:
    nodeSelectorTerms:
    - matchExpressions:
      - key: topology.gke.io/zone
        operator: In
        values:
        - europe-west1-b
```

For zonal disks, ensure the N4/N4D target pool has nodes in the same zone as the disk.

For regional Persistent Disks, evaluate whether the appropriate target is `hyperdisk-balanced-high-availability` rather than zonal `hyperdisk-balanced`.

### 11.9 StatefulSets Need Extra Care

Existing StatefulSet PVCs are independent objects once created. Converting existing disks can work, but the `volumeClaimTemplates` may still point to the old StorageClass.

For StatefulSets, recommended approaches are:

- Convert one ordinal at a time.
- Maintain strict pod disruption controls.
- Verify each PVC/disk pair before moving to the next ordinal.
- Update manifests/templates for future scale-out behavior.
- Consider creating a new StatefulSet with Hyperdisk PVCs when a cleaner long-term state is required.

### 11.10 Have a Rollback Plan

Because `gcloud compute disks convert` is a permanent conversion operation, rollback should be based on the safety snapshot or application-native restore.

Minimum rollback assets:

- Snapshot taken before conversion.
- Previous workload manifest.
- Previous node scheduling constraints.
- Documented restore procedure.
- Application-level backup where appropriate.

## 12. Cleanup Commands

The test resources were intentionally left running for inspection at the end of the test.

Cleanup cluster:

```bash
gcloud container clusters delete gke-pd-to-hyperdisk-test \
  --zone=europe-west1-b
```

Delete safety snapshot:

```bash
gcloud compute snapshots delete \
  pvc-13843ff8-1153-4e19-9baf-6a32261edaf2-before-hyperdisk
```

Delete the dedicated subnet:

```bash
gcloud compute networks subnets delete gke-hd-test-subnet \
  --region=europe-west1
```

If the cluster was already deleted, the dynamically provisioned disk should be deleted with the PVC/PV depending on reclaim behavior. If it remains orphaned, inspect before deleting:

```bash
gcloud compute disks describe pvc-13843ff8-1153-4e19-9baf-6a32261edaf2 \
  --zone=europe-west1-b
```

Then delete only if it is no longer needed:

```bash
gcloud compute disks delete pvc-13843ff8-1153-4e19-9baf-6a32261edaf2 \
  --zone=europe-west1-b
```

## 13. Final Conclusion

The field test confirmed that the N2 to N4 migration path can work with an in-place disk conversion:

```text
GKE pod on N2 + pd-balanced PVC
-> stop workload
-> detach disk
-> snapshot
-> convert disk to hyperdisk-balanced
-> reschedule same PVC/PV on N4
-> pod starts successfully and data remains readable
```

The key operational caveat is that Compute Engine disk type changes and Kubernetes storage metadata do not fully converge. The disk becomes Hyperdisk, but the existing PVC/PV retains its original StorageClass metadata. For production migrations, this must be handled through inventory, scheduling controls, updated manifests, explicit Hyperdisk StorageClasses for new volumes, and application-aware consistency procedures.

## 14. Additional Regional Persistent Disk Test

After the zonal test, the same migration question was tested with regional Persistent Disks.

The regional test covered all three Persistent Disk source types:

| Source PVC | Source disk type | Source size | Replica zones | Target path tested |
|---|---:|---:|---|---|
| `regional-pd-balanced` | `pd-balanced` | 20Gi | `europe-west1-b`, `europe-west1-c` | Snapshot restore to Hyperdisk Balanced HA |
| `regional-pd-ssd` | `pd-ssd` | 20Gi | `europe-west1-b`, `europe-west1-c` | Snapshot restore to Hyperdisk Balanced HA |
| `regional-pd-standard` | `pd-standard` | 200Gi | `europe-west1-b`, `europe-west1-c` | Snapshot restore to Hyperdisk Balanced HA |

The `pd-standard` regional disk used 200Gi because Google Cloud documents 200Gi as the minimum size for regional `pd-standard`.

### 14.1 Regional StorageClasses Used

The regional Persistent Disks were created dynamically through the GKE Persistent Disk CSI driver with:

```yaml
provisioner: pd.csi.storage.gke.io
parameters:
  type: pd-balanced | pd-ssd | pd-standard
  replication-type: regional-pd
allowedTopologies:
- matchLabelExpressions:
  - key: topology.gke.io/zone
    values:
    - europe-west1-b
    - europe-west1-c
```

The resulting PV handles used regional disk paths:

```text
projects/giorgioc-cloud-apps/regions/europe-west1/disks/pvc-...
```

The disks had replicas in:

```text
europe-west1-b
europe-west1-c
```

### 14.2 In-Place Conversion Result

The same `gcloud compute disks convert` approach used for the zonal disk was tested with regional disks:

```bash
gcloud compute disks convert DISK_NAME \
  --region=europe-west1 \
  --target-disk-type=hyperdisk-balanced-high-availability
```

This failed for all three regional Persistent Disk source types with the same error:

```text
ERROR: (gcloud.compute.disks.convert) Invalid value for [--region]: Regional disks are not supported for this command.
```

Result:

| Source disk type | In-place `disks convert` to Hyperdisk Balanced HA |
|---|---|
| Regional `pd-balanced` | Failed: regional disks not supported by command |
| Regional `pd-ssd` | Failed: regional disks not supported by command |
| Regional `pd-standard` | Failed: regional disks not supported by command |

This means the zonal in-place pattern does not apply to regional Persistent Disks.

### 14.3 Supported Regional Migration Path Tested

The supported path tested was:

```text
Regional PD on N2
-> stop workload
-> wait for detach
-> create snapshot
-> create new regional Hyperdisk Balanced HA from snapshot
-> create new static PV/PVC
-> patch workload to new PVC and N4 node pool
-> verify data
```

The safety snapshots were:

```text
pvc-1d025f5e-f606-4123-814a-0afae23890a3-before-hdbha
pvc-af3929ab-fe2c-47ec-80c1-af8781b8f3e9-before-hdbha
pvc-f3cc6f24-a0da-4ba2-a298-db856f6840a4-before-hdbha
```

The new Hyperdisk Balanced HA disks were created with:

```bash
gcloud compute disks create hdbha-from-rpd-balanced \
  --region=europe-west1 \
  --replica-zones=europe-west1-b,europe-west1-c \
  --type=hyperdisk-balanced-high-availability \
  --size=20GiB \
  --source-snapshot=pvc-1d025f5e-f606-4123-814a-0afae23890a3-before-hdbha \
  --provisioned-iops=3000 \
  --provisioned-throughput=140
```

The same pattern was used for:

```text
hdbha-from-rpd-ssd      size 20GiB
hdbha-from-rpd-standard size 200GiB
```

All three new disks were created successfully as:

```text
type: hyperdisk-balanced-high-availability
accessMode: READ_WRITE_SINGLE
replicaZones: europe-west1-b, europe-west1-c
provisionedIops: 3000
provisionedThroughput: 140
```

### 14.4 N4 Validation Result

Static PV/PVC objects were created for the new Hyperdisk Balanced HA disks:

```text
pv-hdbha-from-rpd-balanced  -> hdbha-from-rpd-balanced
pv-hdbha-from-rpd-ssd       -> hdbha-from-rpd-ssd
pv-hdbha-from-rpd-standard  -> hdbha-from-rpd-standard
```

The deployments were patched to:

- use the new Hyperdisk Balanced HA PVCs;
- run on `n4-pool`.

All three pods started successfully on the N4 node:

```text
rpdbal-writer -> n4-pool
rpdssd-writer -> n4-pool
rpdstd-writer -> n4-pool
```

All three Hyperdisk Balanced HA volumes attached successfully to:

```text
gke-gke-pd-to-hyperdisk-test-n4-pool-d5091bb9-2rxk
```

The `/data/heartbeat.log` files contained both:

- pre-migration lines from the original N2 pod using regional Persistent Disk;
- post-migration lines from the N4 pod using Hyperdisk Balanced HA.

This validated data continuity for all three regional source types when using snapshot restore, not in-place conversion.

### 14.5 Regional Test Conclusion

Regional migration behaves differently from zonal migration:

| Source | In-place conversion with `gcloud compute disks convert` | Snapshot restore to Hyperdisk Balanced HA | Pod on N4 verified |
|---|---|---|---|
| Zonal `pd-balanced` | Succeeded | Not required in test | Yes |
| Regional `pd-balanced` | Not supported | Succeeded | Yes |
| Regional `pd-ssd` | Not supported | Succeeded | Yes |
| Regional `pd-standard` | Not supported | Succeeded | Yes |

Production implication:

- For zonal Persistent Disks, in-place conversion can be used when the disk is detached.
- For regional Persistent Disks, use snapshot/restore into a new `hyperdisk-balanced-high-availability` disk.
- For regional migrations, Kubernetes objects must be updated to point to a new PV/PVC unless the application migration is handled with a different cutover pattern.
- Existing regional PD PVCs should not be expected to become Hyperdisk Balanced HA PVCs in place.

### 14.6 Additional Cleanup Commands for Regional Test

The additional regional test resources were left running for inspection.

Delete test deployments and PVCs:

```bash
kubectl delete deploy rpdbal-writer rpdssd-writer rpdstd-writer
kubectl delete pvc regional-pd-balanced regional-pd-ssd regional-pd-standard
kubectl delete pvc hdbha-from-rpd-balanced hdbha-from-rpd-ssd hdbha-from-rpd-standard
kubectl delete pv pv-hdbha-from-rpd-balanced pv-hdbha-from-rpd-ssd pv-hdbha-from-rpd-standard
```

Delete restored Hyperdisk Balanced HA disks:

```bash
gcloud compute disks delete hdbha-from-rpd-balanced \
  --region=europe-west1

gcloud compute disks delete hdbha-from-rpd-ssd \
  --region=europe-west1

gcloud compute disks delete hdbha-from-rpd-standard \
  --region=europe-west1
```

Delete regional snapshots:

```bash
gcloud compute snapshots delete \
  pvc-1d025f5e-f606-4123-814a-0afae23890a3-before-hdbha \
  pvc-af3929ab-fe2c-47ec-80c1-af8781b8f3e9-before-hdbha \
  pvc-f3cc6f24-a0da-4ba2-a298-db856f6840a4-before-hdbha
```
