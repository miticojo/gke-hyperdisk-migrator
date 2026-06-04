// SPDX-License-Identifier: Apache-2.0
package execute

import (
	"context"
	"fmt"
	"os/exec"
	"time"

	"github.com/miticojo/gke-hyperdisk-migrator/internal/gcp"
	"github.com/miticojo/gke-hyperdisk-migrator/internal/plan"
)

const (
	detachTimeout = 5 * time.Minute
	startTimeout  = 10 * time.Minute
)

// migrateItem runs the full Copy-Migrate state machine (§6 steps 1–8) for one
// item. Every step is idempotent: it checks current state before acting.
func (e *Executor) migrateItem(ctx context.Context, item *plan.Item) error {
	// 1. preCheck — source disk exists, target PVC absent.
	if err := e.preCheck(ctx, item); err != nil {
		return fmt.Errorf("pre-check: %w", err)
	}

	// 2. gateAndDetach — app-consistency hook, scale to 0, wait for detach.
	if err := e.gateAndDetach(ctx, item); err != nil {
		return fmt.Errorf("gate-and-detach: %w", err)
	}

	// 3. createSnapshot — idempotent snapshot creation.
	if err := e.createSnapshot(ctx, item); err != nil {
		return fmt.Errorf("create-snapshot: %w", err)
	}

	// 4. createNewDisk — create Hyperdisk from snapshot.
	if err := e.createNewDisk(ctx, item); err != nil {
		return fmt.Errorf("create-new-disk: %w", err)
	}

	// 5. createNewPVPVC — build and create static PV + PVC.
	if err := e.createNewPVPVC(ctx, item); err != nil {
		return fmt.Errorf("create-new-pv-pvc: %w", err)
	}

	// 6. cutover — repoint workload to new claim + node pool.
	if err := e.cutover(ctx, item); err != nil {
		return fmt.Errorf("cutover: %w", err)
	}

	// 7. startAndWait — scale up, wait for attach, verify attach event.
	if err := e.startAndWait(ctx, item); err != nil {
		return fmt.Errorf("start-and-wait: %w", err)
	}

	// 8. verifyGate — health hook; rollback on failure.
	if err := e.verifyGate(ctx, item); err != nil {
		e.rollbackCopyMigrate(ctx, item)
		return fmt.Errorf("verify gate failed, rolled back: %w", err)
	}

	item.Status = plan.StatusMigrated
	return nil
}

// preCheck verifies the source disk exists and the target PVC is absent.
func (e *Executor) preCheck(ctx context.Context, item *plan.Item) error {
	if item.SourceDisk.Scope == "regional" {
		if _, err := e.compute.GetRegionalDisk(ctx, item.SourceDisk.Region, item.SourceDisk.Name); err != nil {
			return fmt.Errorf("source regional disk %s/%s: %w", item.SourceDisk.Region, item.SourceDisk.Name, err)
		}
	} else {
		if _, err := e.compute.GetZonalDisk(ctx, item.SourceDisk.Zone, item.SourceDisk.Name); err != nil {
			return fmt.Errorf("source zonal disk %s/%s: %w", item.SourceDisk.Zone, item.SourceDisk.Name, err)
		}
	}

	if item.WorkloadKind != "StatefulSet" {
		targetPVC := targetPVCName(item.PVC)
		exists, err := e.k8s.PVCExists(ctx, item.Namespace, targetPVC)
		if err != nil {
			return fmt.Errorf("check target PVC %s: %w", targetPVC, err)
		}
		if exists {
			return fmt.Errorf("target PVC %s already exists", targetPVC)
		}
	}
	return nil
}

// gateAndDetach runs the app-consistency hook, scales the workload to 0, and
// waits for the PVC to have no attached pods.
func (e *Executor) gateAndDetach(ctx context.Context, item *plan.Item) error {
	if item.Gates.AppConsistencyHook != "" {
		cmd := exec.CommandContext(ctx, item.Gates.AppConsistencyHook) // #nosec G204 -- fixed tool/user-supplied hook, positional args, no shell
		out, err := cmd.CombinedOutput()
		if err != nil {
			return fmt.Errorf("app-consistency hook %q failed: %w: %s", item.Gates.AppConsistencyHook, err, string(out))
		}
	}

	alreadyZero := false
	switch item.WorkloadKind {
	case "", "Deployment":
		d, err := e.k8s.GetDeployment(ctx, item.Namespace, item.Workload)
		if err != nil {
			return fmt.Errorf("get deployment: %w", err)
		}
		if d.Spec.Replicas != nil && *d.Spec.Replicas == 0 {
			alreadyZero = true
		}
		if !alreadyZero {
			if err := e.k8s.ScaleDeployment(ctx, item.Namespace, item.Workload, 0); err != nil {
				return fmt.Errorf("scale deployment to 0: %w", err)
			}
		}
	case "StatefulSet":
		s, err := e.k8s.GetStatefulSet(ctx, item.Namespace, item.Workload)
		if err != nil {
			return fmt.Errorf("get statefulset: %w", err)
		}
		if s.Spec.Replicas != nil && *s.Spec.Replicas == 0 {
			alreadyZero = true
		}
		if !alreadyZero {
			if err := e.k8s.ScaleStatefulSet(ctx, item.Namespace, item.Workload, 0); err != nil {
				return fmt.Errorf("scale statefulset to 0: %w", err)
			}
		}
	default:
		return fmt.Errorf("unsupported workload kind: %s", item.WorkloadKind)
	}

	return e.k8s.WaitNoPodsForPVC(ctx, item.Namespace, item.PVC, detachTimeout)
}

// createSnapshot takes a snapshot of the source disk if one does not already
// exist (idempotent). It polls the Compute Engine disk.users until the disk is
// fully detached before snapshotting — Kubernetes pod termination does not
// guarantee immediate GCE-level detach, and snapshotting an attaching/detaching
// disk fails with INVALID_USAGE (docs/validation-report §7.2).
func (e *Executor) createSnapshot(ctx context.Context, item *plan.Item) error {
	exists, err := e.compute.SnapshotExists(ctx, item.SnapshotName)
	if err != nil {
		return fmt.Errorf("check snapshot %s: %w", item.SnapshotName, err)
	}
	if exists {
		return nil
	}

	if err := e.waitDiskDetached(ctx, item, 3*time.Minute); err != nil {
		return fmt.Errorf("wait disk detached before snapshot: %w", err)
	}

	if item.SourceDisk.Scope == "regional" {
		return e.compute.SnapshotRegionalDisk(ctx, item.SourceDisk.Region, item.SourceDisk.Name, item.SnapshotName)
	}
	return e.compute.SnapshotZonalDisk(ctx, item.SourceDisk.Zone, item.SourceDisk.Name, item.SnapshotName)
}

// waitDiskDetached polls the Compute Engine disk until disk.users is empty,
// meaning the OS-level detach is complete and the disk is safe to snapshot or
// convert (docs/validation-report §7.2).
func (e *Executor) waitDiskDetached(ctx context.Context, item *plan.Item, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		var di gcp.DiskInfo
		var err error
		if item.SourceDisk.Scope == "regional" {
			di, err = e.compute.GetRegionalDisk(ctx, item.SourceDisk.Region, item.SourceDisk.Name)
		} else {
			di, err = e.compute.GetZonalDisk(ctx, item.SourceDisk.Zone, item.SourceDisk.Name)
		}
		if err != nil {
			return fmt.Errorf("get disk status: %w", err)
		}
		if di.Detached() {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("timeout: disk %s still attached to %v", item.SourceDisk.Name, di.Users)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(5 * time.Second):
		}
	}
}

// createNewDisk creates a Hyperdisk from the snapshot if it does not already
// exist. IOPS/throughput are taken from the plan's performance tier.
func (e *Executor) createNewDisk(ctx context.Context, item *plan.Item) error {
	diskName := targetDiskName(item.PV, item.SourceDisk.Name)
	iops, throughput := lookupTierPerformance(e.plan.PerformanceTiers, item.Target.Tier)

	if item.SourceDisk.Scope == "regional" {
		exists, err := e.compute.DiskExistsRegional(ctx, item.SourceDisk.Region, diskName)
		if err != nil {
			return fmt.Errorf("check regional disk %s: %w", diskName, err)
		}
		if exists {
			return nil
		}
		return e.compute.CreateRegionalHDBHAFromSnapshot(ctx, gcp.RegionalDiskSpec{
			Name:                  diskName,
			Region:                item.SourceDisk.Region,
			ReplicaZones:          item.SourceDisk.ReplicaZones,
			SizeGb:                item.SourceDisk.SizeGi,
			SourceSnapshot:        item.SnapshotName,
			ProvisionedIops:       iops,
			ProvisionedThroughput: throughput,
		})
	}

	exists, err := e.compute.DiskExistsZonal(ctx, item.SourceDisk.Zone, diskName)
	if err != nil {
		return fmt.Errorf("check zonal disk %s: %w", diskName, err)
	}
	if exists {
		return nil
	}
	return e.compute.CreateZonalHyperdiskFromSnapshot(ctx, gcp.ZonalDiskSpec{
		Name:                  diskName,
		Zone:                  item.SourceDisk.Zone,
		Type:                  item.Target.DiskType,
		SizeGb:                item.SourceDisk.SizeGi,
		SourceSnapshot:        item.SnapshotName,
		ProvisionedIops:       iops,
		ProvisionedThroughput: throughput,
	})
}

// createNewPVPVC builds and creates the static PV and PVC for the new disk. It
// first ensures the VolumeAttributesClass referenced by the PV/PVC exists, so
// the claim is not blocked waiting on a missing VAC.
func (e *Executor) createNewPVPVC(ctx context.Context, item *plan.Item) error {
	if err := e.ensureTierVAC(ctx, item); err != nil {
		return fmt.Errorf("ensure vac: %w", err)
	}
	pv, pvc := buildStaticPVPVC(item, e.plan.PerformanceTiers, e.plan.Project)
	if err := e.k8s.CreatePV(ctx, pv); err != nil {
		return fmt.Errorf("create pv: %w", err)
	}
	if err := e.k8s.CreatePVC(ctx, pvc); err != nil {
		return fmt.Errorf("create pvc: %w", err)
	}
	return nil
}

// cutover redirects the workload to the new PVC and target node pool.
func (e *Executor) cutover(ctx context.Context, item *plan.Item) error {
	newClaim := targetPVCName(item.PVC)
	nodePool := item.Target.NodePool

	switch item.WorkloadKind {
	case "", "Deployment":
		volName, err := e.k8s.FindPVCVolumeName(ctx, item.Namespace, item.Workload, item.PVC)
		if err != nil {
			return fmt.Errorf("find pvc volume name: %w", err)
		}
		return e.k8s.RepointDeploymentPVC(ctx, item.Namespace, item.Workload, volName, newClaim, nodePool)
	case "StatefulSet":
		return e.cutoverStatefulSet(ctx, item)
	default:
		return fmt.Errorf("unsupported workload kind: %s", item.WorkloadKind)
	}
}

// cutoverStatefulSet handles cutover for StatefulSet workloads:
// delete the old STS-managed PVC and create a new PVC with the same name
// statically bound to the new Hyperdisk PV. The STS was scaled to 0 in the
// gateAndDetach step and will be scaled back in startAndWait.
func (e *Executor) cutoverStatefulSet(ctx context.Context, item *plan.Item) error {
	// Preserve the non-destructive guarantee: retain the source PV first so
	// deleting the STS-managed PVC does not cascade-delete the source disk
	// (GKE dynamic PVs default to reclaimPolicy=Delete).
	if item.PV != "" {
		if err := e.k8s.RetainPV(ctx, item.PV); err != nil {
			return fmt.Errorf("retain source pv before pvc delete: %w", err)
		}
	}
	if err := e.k8s.DeletePVC(ctx, item.Namespace, item.PVC); err != nil {
		return fmt.Errorf("delete statefulset pvc %s: %w", item.PVC, err)
	}
	// Wait for the pvc-protection finalizer to clear before recreating with the
	// same name. Without this, CreatePVC silently no-ops on the Terminating
	// object and the old (now unbound) PVC survives, leaving the pod Pending.
	if err := e.k8s.WaitPVCGone(ctx, item.Namespace, item.PVC, 2*time.Minute); err != nil {
		return fmt.Errorf("wait source pvc gone: %w", err)
	}

	_, pvc := buildStaticPVPVC(item, e.plan.PerformanceTiers, e.plan.Project)
	if err := e.k8s.CreatePVC(ctx, pvc); err != nil {
		return err
	}

	// Patch the StatefulSet pod-template nodeSelector to the target node pool
	// so the pod restarts on N4 after scale-up (unlike Deployments, STS does not
	// get a RepointDeploymentPVC patch; the nodeSelector must be set separately).
	if item.Target.NodePool != "" {
		if err := e.k8s.PatchStatefulSetNodeSelector(ctx, item.Namespace, item.Workload, item.Target.NodePool); err != nil {
			return fmt.Errorf("patch statefulset nodeSelector: %w", err)
		}
	}
	return nil
}

// startAndWait scales the workload to 1 and waits for it to be running on the
// target node pool with a successful volume attach.
func (e *Executor) startAndWait(ctx context.Context, item *plan.Item) error {
	newClaim := targetPVCName(item.PVC)
	if item.WorkloadKind == "StatefulSet" {
		newClaim = item.PVC
	}

	switch item.WorkloadKind {
	case "", "Deployment":
		if err := e.k8s.ScaleDeployment(ctx, item.Namespace, item.Workload, 1); err != nil {
			return fmt.Errorf("scale deployment to 1: %w", err)
		}
	case "StatefulSet":
		if err := e.k8s.ScaleStatefulSet(ctx, item.Namespace, item.Workload, 1); err != nil {
			return fmt.Errorf("scale statefulset to 1: %w", err)
		}
	}

	if err := e.k8s.WaitDeploymentRunningOnPool(ctx, item.Namespace, item.Workload, newClaim, item.Target.NodePool, startTimeout); err != nil {
		return fmt.Errorf("wait running on pool: %w", err)
	}

	attached, err := e.k8s.HasSuccessfulAttach(ctx, item.Namespace, newClaim)
	if err != nil {
		return fmt.Errorf("check attach: %w", err)
	}
	if !attached {
		return fmt.Errorf("no SuccessfulAttachVolume event for claim %s/%s", item.Namespace, newClaim)
	}
	return nil
}

// verifyGate runs the optional health hook; if it fails the migration is
// rolled back by repointing the workload to the original PVC.
func (e *Executor) verifyGate(ctx context.Context, item *plan.Item) error {
	if item.Gates.HealthHook == "" {
		return nil
	}
	cmd := exec.CommandContext(ctx, item.Gates.HealthHook) // #nosec G204 -- fixed tool/user-supplied hook, positional args, no shell
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("health hook %q failed: %w: %s", item.Gates.HealthHook, err, string(out))
	}
	return nil
}

// rollbackCopyMigrate reverses a Copy-Migrate cutover by repointing the
// deployment back to the original PVC and scaling up.
func (e *Executor) rollbackCopyMigrate(ctx context.Context, item *plan.Item) {
	volName, err := e.k8s.FindPVCVolumeName(ctx, item.Namespace, item.Workload, targetPVCName(item.PVC))
	if err != nil {
		return
	}
	_ = e.k8s.ScaleDeployment(ctx, item.Namespace, item.Workload, 0)
	_ = e.k8s.WaitNoPodsForPVC(ctx, item.Namespace, targetPVCName(item.PVC), detachTimeout)
	_ = e.k8s.RepointDeploymentPVC(ctx, item.Namespace, item.Workload, volName, item.PVC, item.SourceNodePool)
	_ = e.k8s.ScaleDeployment(ctx, item.Namespace, item.Workload, 1)
	if item.SourceNodePool != "" {
		_ = e.k8s.WaitDeploymentRunningOnPool(ctx, item.Namespace, item.Workload, item.PVC, item.SourceNodePool, startTimeout)
	}
	item.Status = plan.StatusRolledBack
}
