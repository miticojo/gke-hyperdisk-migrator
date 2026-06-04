// SPDX-License-Identifier: Apache-2.0
// Package cleanup removes source disks and snapshots after a successful
// migration (docs/design.md §3.6). It is an explicit, gated step: only items
// in StatusVerified are eligible, and deletion requires explicit confirmation.
package cleanup

import (
	"context"
	"fmt"

	"github.com/miticojo/gke-hyperdisk-migrator/internal/gcp"
	"github.com/miticojo/gke-hyperdisk-migrator/internal/k8s"
	"github.com/miticojo/gke-hyperdisk-migrator/internal/plan"
)

// Options configures cleanup behaviour.
type Options struct {
	DryRun bool
	Force  bool
}

// Result records what was cleaned for one item.
type Result struct {
	Item            plan.Item
	DiskDeleted     bool
	SnapshotDeleted bool
	PVCDeleted      bool
	PVDeleted       bool
	Skipped         bool
	Error           string
}

// Run cleans up all items in the plan that are StatusVerified.
// Returns the updated plan and per-item results.
func Run(ctx context.Context, kc *k8s.Client, compute *gcp.Compute, p plan.Plan, opts Options) (plan.Plan, []Result, error) {
	results := make([]Result, 0, len(p.Items))
	for i, item := range p.Items {
		r := Result{Item: item}

		if item.Status != plan.StatusVerified {
			r.Skipped = true
			results = append(results, r)
			continue
		}
		if item.Status == plan.StatusCleaned {
			r.Skipped = true
			results = append(results, r)
			continue
		}

		if err := cleanupItem(ctx, kc, compute, &p.Items[i], &r, opts); err != nil {
			r.Error = err.Error()
			results = append(results, r)
			return p, results, fmt.Errorf("cleanup %s/%s: %w", item.Namespace, item.PVC, err)
		}

		if !opts.DryRun {
			p.Items[i].Status = plan.StatusCleaned
		}
		results = append(results, r)
	}
	return p, results, nil
}

func cleanupItem(ctx context.Context, kc *k8s.Client, compute *gcp.Compute, item *plan.Item, r *Result, opts Options) error {
	diskName := item.SourceDisk.Name
	snapName := item.SnapshotName

	if opts.DryRun {
		return nil
	}

	// For Convert the source disk no longer exists (converted in place); only
	// the snapshot is a separate resource to remove. For Copy-Migrate the source
	// PD is still alive and is what we delete here — never the new Hyperdisk,
	// which is the live volume the workload now runs on.
	if item.Strategy == "copy-migrate" {
		switch item.SourceDisk.Scope {
		case "regional":
			if err := compute.DeleteRegionalDisk(ctx, item.SourceDisk.Region, diskName); err != nil {
				return fmt.Errorf("delete regional source disk: %w", err)
			}
		default:
			if err := compute.DeleteZonalDisk(ctx, item.SourceDisk.Zone, diskName); err != nil {
				return fmt.Errorf("delete zonal source disk: %w", err)
			}
		}
		r.DiskDeleted = true

		// Delete the source PV/PVC (the new Hyperdisk PV/PVC stay in place).
		_ = kc.DeletePVC(ctx, item.Namespace, item.PVC)
		r.PVCDeleted = true
		_ = kc.DeletePV(ctx, item.PV)
		r.PVDeleted = true
	}

	// Delete the pre-migration safety snapshot.
	if snapName != "" {
		if err := compute.DeleteSnapshot(ctx, snapName); err != nil {
			return fmt.Errorf("delete snapshot: %w", err)
		}
		r.SnapshotDeleted = true
	}

	return nil
}
