// SPDX-License-Identifier: Apache-2.0
// Package rollback reverses a migration (docs/design.md §3.6):
//   - Copy-Migrate: repoint workload back to the original PVC (still alive).
//   - Convert: restore the disk from the mandatory pre-conversion snapshot.
//   - Operator-managed: switchover back to the old member (delegated to operator).
//
// The non-destructive model guarantees the source disk is intact, making rollback
// safe and fast for Copy-Migrate.
package rollback

import (
	"context"
	"fmt"
	"time"

	"github.com/miticojo/gke-hyperdisk-migrator/internal/classify"
	"github.com/miticojo/gke-hyperdisk-migrator/internal/gcp"
	"github.com/miticojo/gke-hyperdisk-migrator/internal/k8s"
	"github.com/miticojo/gke-hyperdisk-migrator/internal/plan"
)

// Options configures rollback behavior.
type Options struct {
	DryRun  bool
	Timeout time.Duration
}

const detachTimeout = 5 * time.Minute

// Run performs rollback for all items in the plan that are in StatusMigrated
// or StatusInProgress. Returns the updated plan.
func Run(ctx context.Context, kc *k8s.Client, compute *gcp.Compute, p plan.Plan, opts Options) (plan.Plan, error) {
	if opts.Timeout == 0 {
		opts.Timeout = detachTimeout
	}
	for i, item := range p.Items {
		if item.Status != plan.StatusMigrated && item.Status != plan.StatusInProgress {
			continue
		}
		if item.Status == plan.StatusRolledBack {
			continue
		}
		if opts.DryRun {
			continue
		}
		switch classify.Strategy(item.Strategy) {
		case classify.CopyMigrate:
			if err := rollbackCopyMigrate(ctx, kc, &p.Items[i]); err != nil {
				return p, fmt.Errorf("rollback copy-migrate %s/%s: %w", item.Namespace, item.PVC, err)
			}
		case classify.Convert:
			if err := rollbackConvert(ctx, kc, compute, &p.Items[i]); err != nil {
				return p, fmt.Errorf("rollback convert %s/%s: %w", item.Namespace, item.PVC, err)
			}
		case classify.OperatorManaged:
			return p, fmt.Errorf("operator-managed rollback not yet implemented for %s/%s", item.Namespace, item.PVC)
		}
	}
	return p, nil
}

// rollbackCopyMigrate repoints the workload back to the original PVC and
// deletes the new Hyperdisk PV/PVC.
func rollbackCopyMigrate(ctx context.Context, kc *k8s.Client, item *plan.Item) error {
	// Delete the new (target) PVC and PV.
	newPVC := item.PVC + "-hd"
	newDiskName := item.PV + "-hd"
	newPVName := newDiskName + "-pv"

	_ = kc.ScaleDeployment(ctx, item.Namespace, item.Workload, 0)
	if err := kc.WaitNoPodsForPVC(ctx, item.Namespace, newPVC, detachTimeout); err != nil {
		return fmt.Errorf("wait detach new pvc: %w", err)
	}
	_ = kc.DeletePVC(ctx, item.Namespace, newPVC)
	_ = kc.DeletePV(ctx, newPVName)

	// Repoint to original PVC.
	volName, err := kc.FindPVCVolumeName(ctx, item.Namespace, item.Workload, newPVC)
	if err != nil {
		return fmt.Errorf("find volume: %w", err)
	}
	if err := kc.RepointDeploymentPVC(ctx, item.Namespace, item.Workload, volName, item.PVC, item.SourceNodePool); err != nil {
		return fmt.Errorf("repoint to source: %w", err)
	}

	if err := kc.ScaleDeployment(ctx, item.Namespace, item.Workload, 1); err != nil {
		return fmt.Errorf("scale up: %w", err)
	}
	item.Status = plan.StatusRolledBack
	return nil
}

// rollbackConvert restores the disk from the pre-conversion snapshot.
func rollbackConvert(ctx context.Context, kc *k8s.Client, compute *gcp.Compute, item *plan.Item) error {
	_ = kc.ScaleDeployment(ctx, item.Namespace, item.Workload, 0)
	_ = kc.WaitNoPodsForPVC(ctx, item.Namespace, item.PVC, detachTimeout)
	_ = compute.DeleteZonalDisk(ctx, item.SourceDisk.Zone, item.SourceDisk.Name)
	if err := compute.CreateZonalDiskFromSnapshot(ctx,
		item.SourceDisk.Zone,
		item.SourceDisk.Name,
		item.SourceDisk.Type,
		item.SnapshotName,
		item.SourceDisk.SizeGi,
		0, 0,
	); err != nil {
		return fmt.Errorf("restore disk from snapshot: %w", err)
	}
	// Remove nodeSelector constraint.
	volName, err := kc.FindPVCVolumeName(ctx, item.Namespace, item.Workload, item.PVC)
	if err == nil {
		_ = kc.RepointDeploymentPVC(ctx, item.Namespace, item.Workload, volName, item.PVC, item.SourceNodePool)
	}
	_ = kc.ScaleDeployment(ctx, item.Namespace, item.Workload, 1)
	item.Status = plan.StatusRolledBack
	return nil
}
