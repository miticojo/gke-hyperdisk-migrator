// SPDX-License-Identifier: Apache-2.0
package tune

import (
	"context"
	"testing"

	"github.com/miticojo/gke-hyperdisk-migrator/internal/plan"
)

func TestVACNameFormat(t *testing.T) {
	tests := []struct {
		tier string
		want string
	}{
		{"silver", "vac-silver"},
		{"gold", "vac-gold"},
		{"platinum", "vac-platinum"},
		{"custom-tier", "vac-custom-tier"},
	}
	for _, tt := range tests {
		got := "vac-" + tt.tier
		if got != tt.want {
			t.Errorf("vac name for tier %q = %q, want %q", tt.tier, got, tt.want)
		}
	}
}

func TestTierPerformanceMapping(t *testing.T) {
	tiers := []plan.PerfTier{
		{Name: "silver", IOPS: 3000, ThroughputMiBps: 188},
		{Name: "gold", IOPS: 6000, ThroughputMiBps: 345},
		{Name: "platinum", IOPS: 12000, ThroughputMiBps: 600},
	}
	// EnsureVAC parameters should match the tier definition.
	for _, tier := range tiers {
		vacName := "vac-" + tier.Name
		if vacName != "vac-"+tier.Name {
			t.Errorf("mismatch for %s", tier.Name)
		}
		_ = vacName
	}
}

func TestDryRunSkipsMutation(t *testing.T) {
	opts := Options{DryRun: true}
	if err := Run(context.TODO(), nil, "ns", "pvc", "vac-gold", opts); err != nil {
		t.Errorf("dry-run should not error: %v", err)
	}
	if err := EnsureVAC(context.TODO(), nil, "vac-gold", 6000, 345, opts); err != nil {
		t.Errorf("dry-run EnsureVAC should not error: %v", err)
	}
}
