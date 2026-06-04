// SPDX-License-Identifier: Apache-2.0
package plan

import (
	"fmt"
	"time"

	"github.com/miticojo/gke-hyperdisk-migrator/internal/classify"
	"github.com/miticojo/gke-hyperdisk-migrator/internal/inventory"
	"github.com/miticojo/gke-hyperdisk-migrator/internal/sizing"
)

// GenerateOptions controls plan generation.
type GenerateOptions struct {
	TargetNodePool string
	HeadroomPct    int
	PreferConvert  bool
	Tiers          []sizing.Tier
	Rollout        Rollout
	Gates          Gates
	// GitOpsMode is the coordination mode (suspend|pr) written onto GitOps-managed
	// items; empty leaves it unset.
	GitOpsMode string
	// Now is injectable for deterministic tests; defaults to time.Now().
	Now func() time.Time
}

func (o GenerateOptions) now() time.Time {
	if o.Now != nil {
		return o.Now()
	}
	return time.Now().UTC()
}

// Generate turns an inventory into a reviewable plan. It classifies each volume,
// quantizes its sizing recommendation into a tier, and emits one item per PVC.
// Volumes the classifier refuses (stop/manual review) become items with
// StatusManualReview and never carry an actionable strategy.
func Generate(inv inventory.Inventory, opts GenerateOptions) Plan {
	tiers := opts.Tiers
	if len(tiers) == 0 {
		tiers = sizing.DefaultTiers()
	}
	if opts.HeadroomPct == 0 {
		opts.HeadroomPct = 30
	}

	p := Plan{
		APIVersion:  CurrentAPIVersion,
		Cluster:     inv.Cluster,
		Project:     inv.Project,
		Location:    inv.Location,
		GeneratedAt: opts.now(),
		Defaults: Defaults{
			Strategy:       string(classify.CopyMigrate),
			TargetNodePool: opts.TargetNodePool,
			HeadroomPct:    opts.HeadroomPct,
		},
		Rollout:          opts.Rollout,
		PerformanceTiers: toPerfTiers(tiers),
	}

	for _, v := range inv.Volumes {
		p.Items = append(p.Items, buildItem(v, opts, tiers))
	}
	return p
}

func buildItem(v inventory.Volume, opts GenerateOptions, tiers []sizing.Tier) Item {
	dec := classify.Classify(v, classify.Options{PreferConvert: opts.PreferConvert})

	item := Item{
		Namespace:          v.Namespace,
		Workload:           v.Workload,
		WorkloadKind:       v.WorkloadKind,
		StatefulSetOrdinal: v.StatefulSetOrdinal,
		PVC:                v.PVC,
		PV:                 v.PV,
		SourceNodePool:     v.NodePool,
		SourceDisk: SourceDisk{
			Name:         v.Source.Name,
			Type:         v.Source.Type,
			Scope:        string(v.Source.Scope),
			Zone:         v.Source.Zone,
			Region:       v.Source.Region,
			ReplicaZones: v.Source.ReplicaZones,
			SizeGi:       v.Source.SizeGi,
			FSType:       v.Source.FSType,
		},
		Strategy: string(dec.Strategy),
		Reason:   dec.Reason,
		Gates:    opts.Gates,
	}

	if v.Operator != nil {
		item.OperatorGVK = v.Operator.GVK
		item.OperatorName = v.Operator.Name
	}

	if v.GitOps != nil && v.GitOps.Controller != "" && v.GitOps.Controller != "none" {
		item.GitOps = &GitOps{
			Controller: v.GitOps.Controller,
			Owner:      v.GitOps.Owner,
			Repo:       v.GitOps.Repo,
			Path:       v.GitOps.Path,
			Mode:       opts.GitOpsMode,
		}
	}

	// Stop / manual-review and no-op items carry no actionable target.
	if dec.Strategy == classify.Stop {
		item.Status = StatusManualReview
		return item
	}
	if dec.Strategy == classify.NoOp {
		item.Status = StatusVerified // already on Hyperdisk, nothing to do
		return item
	}

	// Quantize sizing into a tier.
	rec := sizing.Recommendation{
		IOPS:            v.Sizing.RecommendedIOPS,
		ThroughputMiBps: v.Sizing.RecommendedMiBps,
		Confidence:      v.Sizing.Confidence,
	}
	tier, ok := sizing.QuantizeTier(rec, tiers)
	tierName := tier.Name

	item.Target = Target{
		DiskType: dec.TargetDiskType,
		Tier:     tierName,
		NodePool: opts.TargetNodePool,
		OverCap:  !ok,
	}
	item.Sizing = Sizing{
		ObservedP99IOPS:   v.Sizing.ObservedP99IOPS,
		ObservedPeakMiBps: v.Sizing.ObservedPeakMiBps,
		RecommendedTier:   tierName,
		Confidence:        v.Sizing.Confidence,
	}
	item.SnapshotName = fmt.Sprintf("%s-before-hyperdisk", v.Source.Name)
	item.Status = StatusPlanned
	return item
}

func toPerfTiers(tiers []sizing.Tier) []PerfTier {
	out := make([]PerfTier, 0, len(tiers))
	for _, t := range tiers {
		out = append(out, PerfTier{Name: t.Name, IOPS: t.IOPS, ThroughputMiBps: t.ThroughputMiBps})
	}
	return out
}
