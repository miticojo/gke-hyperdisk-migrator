// SPDX-License-Identifier: Apache-2.0
// Package sizing implements the performance sizing logic described in
// docs/design.md §4–§5: derive an IOPS/throughput recommendation for a target
// Hyperdisk from observed usage, clamp it against hard limits, and quantize the
// result into a small set of VolumeAttributesClass tiers.
package sizing

import "sort"

// Hyperdisk Balanced hard limits (docs/design.md §4).
const (
	// BaselineIOPS is the free baseline of Hyperdisk Balanced; provisioning
	// below it is pointless.
	BaselineIOPS int64 = 3000
	// BaselineThroughputMiBps is the free baseline throughput in MiB/s.
	BaselineThroughputMiBps int64 = 140
	// MaxVolumeIOPS is the per-volume ceiling for Hyperdisk Balanced.
	MaxVolumeIOPS int64 = 160000
	// MaxVolumeThroughputMiBps is the per-volume throughput ceiling in MiB/s.
	MaxVolumeThroughputMiBps int64 = 2400
)

// Confidence levels for a recommendation.
const (
	ConfidenceHigh = "high"
	ConfidenceLow  = "low"
)

// Observed captures the real usage pulled from Cloud Monitoring for a disk.
// When HasData is false the source had no usable metric history and the
// recommendation falls back to the baseline with low confidence.
type Observed struct {
	PeakIOPS            int64
	P99IOPS             int64
	PeakThroughputMiBps int64
	P99ThroughputMiBps  int64
	// HasData is false when no Monitoring history was available.
	HasData bool
	// Bursty marks a pattern too spiky for a confident single number.
	Bursty bool
}

// VMCap is the per-VM performance ceiling of the target N4 machine. The
// effective recommendation never exceeds what the VM can actually deliver
// (docs/design.md §4: provisioning beyond the VM cap is waste).
type VMCap struct {
	IOPS            int64
	ThroughputMiBps int64
}

// Recommendation is the sized performance plus provenance for review.
type Recommendation struct {
	IOPS            int64
	ThroughputMiBps int64
	Confidence      string
	// ClampedBy lists which limits actively reduced the raw target, in
	// application order. Empty means the observed+headroom value stood.
	ClampedBy []string
}

// Recommend derives a performance recommendation from observed usage.
//
// The rule (docs/design.md §4) is:
//
//	max(peak_observed + headroom, baseline)
//
// clamped by the per-volume ceiling and the per-VM cap of the target N4
// machine. With no Monitoring data, or a very bursty pattern, it returns the
// baseline flagged low-confidence for manual review.
func Recommend(o Observed, headroomPct int, vmCap VMCap) Recommendation {
	if !o.HasData {
		return Recommendation{
			IOPS:            BaselineIOPS,
			ThroughputMiBps: BaselineThroughputMiBps,
			Confidence:      ConfidenceLow,
			ClampedBy:       []string{"baseline-no-data"},
		}
	}

	iops, iopsClamps := sizeDimension(o.PeakIOPS, headroomPct, BaselineIOPS, MaxVolumeIOPS, vmCap.IOPS, "iops")
	tput, tputClamps := sizeDimension(o.PeakThroughputMiBps, headroomPct, BaselineThroughputMiBps, MaxVolumeThroughputMiBps, vmCap.ThroughputMiBps, "throughput")

	conf := ConfidenceHigh
	if o.Bursty {
		conf = ConfidenceLow
	}

	clamps := append(iopsClamps, tputClamps...)
	return Recommendation{
		IOPS:            iops,
		ThroughputMiBps: tput,
		Confidence:      conf,
		ClampedBy:       clamps,
	}
}

// sizeDimension applies headroom, baseline floor, volume ceiling and VM cap to
// a single dimension (iops or throughput), recording which limits bound it.
func sizeDimension(peak int64, headroomPct int, baseline, maxVolume, vmCap int64, label string) (int64, []string) {
	var clamps []string

	target := peak + peak*int64(headroomPct)/100

	if target < baseline {
		target = baseline
		clamps = append(clamps, "baseline-"+label)
	}
	if target > maxVolume {
		target = maxVolume
		clamps = append(clamps, "max-volume-"+label)
	}
	// Per-VM cap is applied last and wins: never provision beyond what the
	// target VM can serve. A non-positive cap means "unknown / unconstrained".
	if vmCap > 0 && target > vmCap {
		target = vmCap
		clamps = append(clamps, "vm-cap-"+label)
	}
	return target, clamps
}

// Tier is a named VolumeAttributesClass profile (docs/design.md §5). Instead of
// one profile per disk, the tool quantizes recommendations into a handful of
// tiers and assigns each PVC the smallest tier that covers its recommendation.
type Tier struct {
	Name            string
	IOPS            int64
	ThroughputMiBps int64
}

// QuantizeTier returns the smallest tier whose IOPS and throughput both cover
// the recommendation. If none covers it (recommendation above the top tier),
// the highest tier is returned with ok=false so the caller can flag it.
//
// Tiers need not be pre-sorted; ordering is handled internally.
func QuantizeTier(r Recommendation, tiers []Tier) (Tier, bool) {
	if len(tiers) == 0 {
		return Tier{}, false
	}
	sorted := make([]Tier, len(tiers))
	copy(sorted, tiers)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].IOPS != sorted[j].IOPS {
			return sorted[i].IOPS < sorted[j].IOPS
		}
		return sorted[i].ThroughputMiBps < sorted[j].ThroughputMiBps
	})

	for _, t := range sorted {
		if t.IOPS >= r.IOPS && t.ThroughputMiBps >= r.ThroughputMiBps {
			return t, true
		}
	}
	return sorted[len(sorted)-1], false
}

// DefaultTiers is the reference tier set from docs/design.md §7.
func DefaultTiers() []Tier {
	return []Tier{
		{Name: "silver", IOPS: 3000, ThroughputMiBps: 188},
		{Name: "gold", IOPS: 6000, ThroughputMiBps: 345},
		{Name: "platinum", IOPS: 12000, ThroughputMiBps: 600},
	}
}
