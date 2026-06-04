// SPDX-License-Identifier: Apache-2.0
package sizing

import (
	"reflect"
	"slices"
	"testing"
)

func TestRecommend_NoData_BaselineLowConfidence(t *testing.T) {
	got := Recommend(Observed{HasData: false}, 30, VMCap{IOPS: 100000, ThroughputMiBps: 2000})
	if got.IOPS != BaselineIOPS || got.ThroughputMiBps != BaselineThroughputMiBps {
		t.Fatalf("expected baseline, got %+v", got)
	}
	if got.Confidence != ConfidenceLow {
		t.Fatalf("expected low confidence with no data, got %q", got.Confidence)
	}
}

func TestRecommend_AppliesHeadroom(t *testing.T) {
	o := Observed{HasData: true, PeakIOPS: 4000, PeakThroughputMiBps: 200}
	got := Recommend(o, 30, VMCap{IOPS: 100000, ThroughputMiBps: 2000})
	// 4000 + 30% = 5200 ; 200 + 30% = 260
	if got.IOPS != 5200 {
		t.Errorf("iops: want 5200, got %d", got.IOPS)
	}
	if got.ThroughputMiBps != 260 {
		t.Errorf("throughput: want 260, got %d", got.ThroughputMiBps)
	}
	if got.Confidence != ConfidenceHigh {
		t.Errorf("want high confidence, got %q", got.Confidence)
	}
}

func TestRecommend_FloorsToBaseline(t *testing.T) {
	o := Observed{HasData: true, PeakIOPS: 100, PeakThroughputMiBps: 10}
	got := Recommend(o, 30, VMCap{})
	if got.IOPS != BaselineIOPS || got.ThroughputMiBps != BaselineThroughputMiBps {
		t.Fatalf("want baseline floor, got %+v", got)
	}
	if !contains(got.ClampedBy, "baseline-iops") || !contains(got.ClampedBy, "baseline-throughput") {
		t.Errorf("want baseline clamp recorded, got %v", got.ClampedBy)
	}
}

func TestRecommend_ClampsToVMCap(t *testing.T) {
	o := Observed{HasData: true, PeakIOPS: 50000, PeakThroughputMiBps: 1000}
	got := Recommend(o, 0, VMCap{IOPS: 20000, ThroughputMiBps: 500})
	if got.IOPS != 20000 {
		t.Errorf("want vm-cap 20000, got %d", got.IOPS)
	}
	if got.ThroughputMiBps != 500 {
		t.Errorf("want vm-cap 500, got %d", got.ThroughputMiBps)
	}
	if !contains(got.ClampedBy, "vm-cap-iops") {
		t.Errorf("want vm-cap clamp recorded, got %v", got.ClampedBy)
	}
}

func TestRecommend_ClampsToMaxVolume(t *testing.T) {
	o := Observed{HasData: true, PeakIOPS: 500000, PeakThroughputMiBps: 9000}
	got := Recommend(o, 0, VMCap{}) // no vm cap
	if got.IOPS != MaxVolumeIOPS {
		t.Errorf("want max-volume iops, got %d", got.IOPS)
	}
	if got.ThroughputMiBps != MaxVolumeThroughputMiBps {
		t.Errorf("want max-volume throughput, got %d", got.ThroughputMiBps)
	}
}

func TestRecommend_BurstyIsLowConfidence(t *testing.T) {
	o := Observed{HasData: true, Bursty: true, PeakIOPS: 4000, PeakThroughputMiBps: 200}
	got := Recommend(o, 30, VMCap{})
	if got.Confidence != ConfidenceLow {
		t.Errorf("bursty pattern should be low confidence, got %q", got.Confidence)
	}
}

func TestQuantizeTier_PicksSmallestCovering(t *testing.T) {
	tiers := DefaultTiers()
	// recommendation 5200/260 → covered by gold (6000/345), not silver
	got, ok := QuantizeTier(Recommendation{IOPS: 5200, ThroughputMiBps: 260}, tiers)
	if !ok {
		t.Fatal("expected a covering tier")
	}
	if got.Name != "gold" {
		t.Errorf("want gold, got %q", got.Name)
	}
}

func TestQuantizeTier_ExactlyBaselineUsesSilver(t *testing.T) {
	got, ok := QuantizeTier(Recommendation{IOPS: 3000, ThroughputMiBps: 140}, DefaultTiers())
	if !ok || got.Name != "silver" {
		t.Errorf("want silver, got %q ok=%v", got.Name, ok)
	}
}

func TestQuantizeTier_AboveTopReturnsHighestNotOK(t *testing.T) {
	got, ok := QuantizeTier(Recommendation{IOPS: 99999, ThroughputMiBps: 9999}, DefaultTiers())
	if ok {
		t.Error("recommendation above top tier must report ok=false")
	}
	if got.Name != "platinum" {
		t.Errorf("want highest tier platinum returned, got %q", got.Name)
	}
}

func TestQuantizeTier_UnsortedInput(t *testing.T) {
	tiers := []Tier{
		{Name: "platinum", IOPS: 12000, ThroughputMiBps: 600},
		{Name: "silver", IOPS: 3000, ThroughputMiBps: 188},
		{Name: "gold", IOPS: 6000, ThroughputMiBps: 345},
	}
	got, ok := QuantizeTier(Recommendation{IOPS: 3001, ThroughputMiBps: 100}, tiers)
	if !ok || got.Name != "gold" {
		t.Errorf("want gold for 3001 iops, got %q ok=%v", got.Name, ok)
	}
}

func contains(s []string, v string) bool {
	return slices.Contains(s, v)
}

func TestDefaultTiersSorted(t *testing.T) {
	// guard: default tiers must be monotonic so quantization is intuitive
	tiers := DefaultTiers()
	want := []string{"silver", "gold", "platinum"}
	var got []string
	for _, tt := range tiers {
		got = append(got, tt.Name)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("want %v, got %v", want, got)
	}
}
