// SPDX-License-Identifier: Apache-2.0
package execute

import (
	"context"
	"fmt"

	"github.com/miticojo/gke-hyperdisk-migrator/internal/plan"
	"github.com/miticojo/gke-hyperdisk-migrator/internal/tune"
)

// ensureTierVAC creates the VolumeAttributesClass for the item's performance
// tier if it does not already exist, so the static PV/PVC reference resolves.
func (e *Executor) ensureTierVAC(ctx context.Context, item *plan.Item) error {
	if item.Target.Tier == "" {
		return nil
	}
	iops, throughput := lookupTierPerformance(e.plan.PerformanceTiers, item.Target.Tier)
	if iops == 0 && throughput == 0 {
		return nil // unknown tier: nothing to provision
	}
	return tune.EnsureVAC(ctx, e.k8s, "vac-"+item.Target.Tier, iops, throughput, tune.Options{})
}

func targetDiskName(pvName, diskName string) string {
	if pvName != "" {
		return pvName + "-hd"
	}
	return diskName + "-hd"
}

func targetPVCName(pvcName string) string {
	return pvcName + "-hd"
}

// TargetNames returns the post-migration claim, disk and PV names for an item,
// so callers (e.g. the GitOps commit step) can reference the new objects
// without duplicating the naming convention.
func TargetNames(item *plan.Item) (claim, disk, pv string) {
	claim = targetPVCName(item.PVC)
	if item.WorkloadKind == "StatefulSet" {
		claim = item.PVC
	}
	disk = targetDiskName(item.PV, item.SourceDisk.Name)
	pv = disk + "-pv"
	return claim, disk, pv
}

func lookupTierPerformance(tiers []plan.PerfTier, tierName string) (int64, int64) {
	for _, t := range tiers {
		if t.Name == tierName {
			return t.IOPS, t.ThroughputMiBps
		}
	}
	return 0, 0
}

func diskURI(project, zone, region, disk string) string {
	if region != "" {
		return fmt.Sprintf("projects/%s/regions/%s/disks/%s", project, region, disk)
	}
	return fmt.Sprintf("projects/%s/zones/%s/disks/%s", project, zone, disk)
}
