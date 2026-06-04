package execute

import (
	"context"
	"fmt"
	"os/exec"

	"github.com/giorgioc/gke-hyperdisk-migrator/internal/plan"
)

// convertItem runs the in-place conversion state machine. It shares steps 1–3
// with Copy-Migrate but replaces disk creation with ConvertZonalDiskInPlace,
// then does a node-pool cutover and VAC tuning.
func (e *Executor) convertItem(ctx context.Context, item *plan.Item) error {
	// 1. preCheck — only zonal disks can be converted in-place.
	if item.SourceDisk.Scope != "zonal" {
		return fmt.Errorf("convert strategy requires a zonal disk, got %s", item.SourceDisk.Scope)
	}
	if _, err := e.compute.GetZonalDisk(ctx, item.SourceDisk.Zone, item.SourceDisk.Name); err != nil {
		return fmt.Errorf("pre-check: source disk %s/%s: %w", item.SourceDisk.Zone, item.SourceDisk.Name, err)
	}

	// 2. gateAndDetach — same as Copy-Migrate.
	if err := e.gateAndDetach(ctx, item); err != nil {
		return fmt.Errorf("gate-and-detach: %w", err)
	}

	// 3. createSnapshot — mandatory before conversion.
	if err := e.createSnapshot(ctx, item); err != nil {
		return fmt.Errorf("create-snapshot: %w", err)
	}

	// 4. convertDiskInPlace — destructive in-place conversion.
	if err := e.convertDiskInPlace(ctx, item); err != nil {
		return fmt.Errorf("convert-disk-in-place: %w", err)
	}

	// 5. cutoverNodePool — update nodeSelector to target pool (same PVC).
	if err := e.cutoverNodePool(ctx, item); err != nil {
		return fmt.Errorf("cutover-node-pool: %w", err)
	}

	// 6. startAndWait — scale up and verify attach (uses original PVC).
	if err := e.startAndWaitConvert(ctx, item); err != nil {
		return fmt.Errorf("start-and-wait: %w", err)
	}

	// 7. tuneVAC — no-op placeholder for future VAC tuning.
	if err := e.tuneVAC(ctx, item); err != nil {
		return fmt.Errorf("tune-vac: %w", err)
	}

	// 8. verifyGate — health hook; full rollback from snapshot on failure.
	if err := e.verifyGate(ctx, item); err != nil {
		if rbErr := e.rollbackConvert(ctx, item); rbErr != nil {
			return fmt.Errorf("verify gate failed (%w) AND rollback failed: %v — MANUAL RECOVERY REQUIRED from snapshot %s", err, rbErr, item.SnapshotName)
		}
		return fmt.Errorf("verify gate failed, rolled back from snapshot: %w", err)
	}

	item.Status = plan.StatusMigrated
	return nil
}

// convertDiskInPlace shells out to gcloud for the in-place conversion. It is
// idempotent: if the disk is already Hyperdisk type, the step is skipped.
func (e *Executor) convertDiskInPlace(ctx context.Context, item *plan.Item) error {
	info, err := e.compute.GetZonalDisk(ctx, item.SourceDisk.Zone, item.SourceDisk.Name)
	if err != nil {
		return fmt.Errorf("get disk before convert: %w", err)
	}
	if info.AlreadyHyperdisk() {
		return nil
	}
	return e.compute.ConvertZonalDiskInPlace(ctx, item.SourceDisk.Zone, item.SourceDisk.Name, item.Target.DiskType)
}

// cutoverNodePool patches the workload's nodeSelector to point at the target
// node pool. Unlike Copy-Migrate, the PVC name does not change.
func (e *Executor) cutoverNodePool(ctx context.Context, item *plan.Item) error {
	switch item.WorkloadKind {
	case "", "Deployment":
		volName, err := e.k8s.FindPVCVolumeName(ctx, item.Namespace, item.Workload, item.PVC)
		if err != nil {
			return fmt.Errorf("find pvc volume name: %w", err)
		}
		return e.k8s.RepointDeploymentPVC(ctx, item.Namespace, item.Workload, volName, item.PVC, item.Target.NodePool)
	case "StatefulSet":
		return fmt.Errorf("convert strategy not supported for StatefulSet workloads")
	default:
		return fmt.Errorf("unsupported workload kind: %s", item.WorkloadKind)
	}
}

// startAndWaitConvert scales the workload back to 1 and verifies it is Running
// on the target pool. Uses the original PVC name.
func (e *Executor) startAndWaitConvert(ctx context.Context, item *plan.Item) error {
	switch item.WorkloadKind {
	case "", "Deployment":
		if err := e.k8s.ScaleDeployment(ctx, item.Namespace, item.Workload, 1); err != nil {
			return fmt.Errorf("scale deployment to 1: %w", err)
		}
	default:
		return fmt.Errorf("unsupported workload kind: %s", item.WorkloadKind)
	}

	if err := e.k8s.WaitDeploymentRunningOnPool(ctx, item.Namespace, item.Workload, item.PVC, item.Target.NodePool, startTimeout); err != nil {
		return fmt.Errorf("wait running on pool: %w", err)
	}

	attached, err := e.k8s.HasSuccessfulAttach(ctx, item.Namespace, item.PVC)
	if err != nil {
		return fmt.Errorf("check attach: %w", err)
	}
	if !attached {
		return fmt.Errorf("no SuccessfulAttachVolume event for claim %s/%s", item.Namespace, item.PVC)
	}
	return nil
}

// tuneVAC is a no-op placeholder. In a future iteration it will update the
// PVC's volumeAttributesClassName to the plan's recommended tier.
func (e *Executor) tuneVAC(ctx context.Context, item *plan.Item) error {
	return nil
}

// rollbackConvert reverses a failed conversion:
//  1. Scale down and detach.
//  2. Delete the converted (Hyperdisk) disk.
//  3. Restore the original PD disk from the snapshot taken before conversion.
//  4. Scale back up. The existing PV/PVC picks up the restored disk because
//     the volumeHandle (disk name) is unchanged.
func (e *Executor) rollbackConvert(ctx context.Context, item *plan.Item) error {
	_ = e.k8s.ScaleDeployment(ctx, item.Namespace, item.Workload, 0)
	_ = e.k8s.WaitNoPodsForPVC(ctx, item.Namespace, item.PVC, detachTimeout)

	// Confirm the safety snapshot exists before deleting the converted disk,
	// otherwise the source would be lost with no way back.
	snapOK, err := e.compute.SnapshotExists(ctx, item.SnapshotName)
	if err != nil {
		return fmt.Errorf("check snapshot %s before rollback: %w", item.SnapshotName, err)
	}
	if !snapOK {
		return fmt.Errorf("snapshot %s missing; refusing destructive rollback", item.SnapshotName)
	}
	if err := e.compute.DeleteZonalDisk(ctx, item.SourceDisk.Zone, item.SourceDisk.Name); err != nil {
		return fmt.Errorf("delete converted disk: %w", err)
	}
	if err := e.compute.CreateZonalDiskFromSnapshot(ctx,
		item.SourceDisk.Zone,
		item.SourceDisk.Name,
		item.SourceDisk.Type,
		item.SnapshotName,
		item.SourceDisk.SizeGi,
		0, 0,
	); err != nil {
		return fmt.Errorf("restore disk %s from snapshot %s: %w", item.SourceDisk.Name, item.SnapshotName, err)
	}

	// Revert nodeSelector to the original source node pool.
	volName, err := e.k8s.FindPVCVolumeName(ctx, item.Namespace, item.Workload, item.PVC)
	if err == nil {
		_ = e.k8s.RepointDeploymentPVC(ctx, item.Namespace, item.Workload, volName, item.PVC, item.SourceNodePool)
	}

	_ = e.k8s.ScaleDeployment(ctx, item.Namespace, item.Workload, 1)
	if item.SourceNodePool != "" {
		_ = e.k8s.WaitDeploymentRunningOnPool(ctx, item.Namespace, item.Workload, item.PVC, item.SourceNodePool, startTimeout)
	}
	item.Status = plan.StatusRolledBack
	return nil
}

// runHook is a shared helper for executing user-provided shell hooks.
func (e *Executor) runHook(ctx context.Context, hook string) error {
	if hook == "" {
		return nil
	}
	cmd := exec.CommandContext(ctx, hook)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("hook %q: %w: %s", hook, err, string(out))
	}
	return nil
}
