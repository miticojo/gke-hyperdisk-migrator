# GitOps e2e — Config Sync suspend

Validated end-to-end on real GKE (`giorgioc-cloud-apps`, cluster
`gke-pd-to-hyperdisk-test`) on 2026-06-04. This documents the one-time
environment setup and the suspend flow the migrator implements.

## What suspend does (docs/design.md §9.2)

```
pause Config Sync  →  imperative Copy-Migrate  →  commit final state to Git  →  resume
```

Key correctness points learned during validation:

- **The object-level opt-out annotation `configmanagement.gke.io/managed: disabled`
  cannot be set live** — Config Sync treats the live annotation as drift and
  reverts it, then keeps managing the object (so a `scale-to-0` is undone and the
  disk never detaches). The migrator instead **scales the Config Sync reconciler
  to zero** for the migration window (`reconciler-manager` first, since it owns
  `root-reconciler`), then restores it.
- **No-drift requires committing the final state to Git before resuming.** On
  resume the reconciler syncs the migrator's commit, which already matches the
  cluster, so it does not revert the cutover. Without the commit, resume would
  roll the workload back to the old PVC — the classic GitOps gotcha.

The migrator commits: the patched workload manifest (`claimName` → `*-hd`,
nodeSelector → target pool) plus clean manifests for the new static PV/PVC so
Config Sync adopts (never prunes) them.

## One-time setup

```bash
# 1. Install OSS Config Sync
gh release download v1.24.0 --repo GoogleContainerTools/kpt-config-sync \
  --pattern config-sync-manifest.yaml --output /tmp/config-sync.yaml
kubectl apply -f /tmp/config-sync.yaml
kubectl -n config-management-system rollout status deploy/reconciler-manager

# 2. A Git repo holding the workload manifests under config/:
#    storageclass.yaml, namespace.yaml, pvc.yaml (pd-balanced, RWO),
#    deployment.yaml (nodeSelector → N2 pool, mounts the PVC, writes a heartbeat).
gh repo create <org>/<repo> --private --source=. --push

# 3. Git creds secret + RootSync
kubectl -n config-management-system create secret generic cs-e2e-git-creds \
  --from-literal=username=<gh-user> --from-literal=token="$(gh auth token)"
kubectl apply -f - <<EOF
apiVersion: configsync.gke.io/v1beta1
kind: RootSync
metadata: {name: root-sync, namespace: config-management-system}
spec:
  sourceFormat: unstructured
  git:
    repo: https://github.com/<org>/<repo>
    branch: main
    dir: config
    auth: token
    secretRef: {name: cs-e2e-git-creds}
EOF
```

Wait until the workload is Running on the N2 pool, then the migrator's git push
needs credentials — `gh auth setup-git` configures git to use the gh helper.

## Run the migration (CLI)

```bash
export MIGRATOR_ACCESS_TOKEN=$(gcloud auth print-access-token)
export MIGRATOR_PROJECT=giorgioc-cloud-apps
export MIGRATOR_CLUSTER=gke-pd-to-hyperdisk-test
export MIGRATOR_LOCATION=europe-west1-b

migrator assess -n cs-demo -o inv.yaml
migrator plan   -n cs-demo -i inv.yaml --target-pool n4-pool -o plan.yaml
migrator execute -p plan.yaml --gitops=suspend --apply
```

## Run the gated e2e test

```bash
MIGRATOR_E2E_CS=1 \
MIGRATOR_E2E_PROJECT=giorgioc-cloud-apps \
MIGRATOR_E2E_CLUSTER=gke-pd-to-hyperdisk-test \
MIGRATOR_E2E_LOCATION=europe-west1-b \
MIGRATOR_E2E_SOURCE_NODE_POOL=default-pool \
MIGRATOR_E2E_TARGET_NODE_POOL=n4-pool \
MIGRATOR_E2E_KUBE_CONTEXT=gke_giorgioc-cloud-apps_europe-west1-b_gke-pd-to-hyperdisk-test \
MIGRATOR_ACCESS_TOKEN=$(gcloud auth print-access-token) \
go test -v -tags e2e -run TestConfigSyncSuspend ./test/e2e/
```

## Validated result

```
assess: configsync repo=… path=config
1 migrated, git pushed (820c75b..c0e8b13)
✓ pod on n4-pool with claim data-cs-hd
✓ non-destructive: source disk still pd-balanced
✓ no drift: RootSync resynced to the migrator commit; claim stayed data-cs-hd,
  pool stayed n4-pool (Config Sync did not revert)
✓ data integrity: pre-migration heartbeat anchor preserved
```

## Teardown

```bash
kubectl delete rootsync -n config-management-system root-sync
kubectl delete ns cs-demo
gh repo delete <org>/<repo> --yes
gcloud compute disks delete <pv>-hd --zone=<zone>
# optional: kubectl delete -f /tmp/config-sync.yaml
```
