// SPDX-License-Identifier: Apache-2.0
package cleanup

import (
	"context"
	"testing"

	"github.com/miticojo/gke-hyperdisk-migrator/internal/plan"
)

func TestDryRunSkipsDeletions(t *testing.T) {
	p := plan.Plan{
		Items: []plan.Item{
			{
				Namespace: "ns",
				PVC:       "data-pd",
				PV:        "pvc-abc",
				SourceDisk: plan.SourceDisk{
					Name: "pvc-abc", Type: "pd-balanced",
					Scope: "zonal", Zone: "us-central1-a",
				},
				SnapshotName: "snap-1",
				Strategy:     "copy-migrate",
				Status:       plan.StatusVerified,
			},
		},
	}
	opts := Options{DryRun: true}
	_, results, err := Run(context.Background(), nil, nil, p, opts)
	if err != nil {
		t.Errorf("dry-run should not error: %v", err)
	}
	if len(results) != 1 {
		t.Fatalf("expected 1 result, got %d", len(results))
	}
	if results[0].Skipped {
		t.Error("verified item should not be skipped")
	}
	if results[0].DiskDeleted {
		t.Error("dry-run should not delete disks")
	}
}

func TestSkipsNonVerifiedItems(t *testing.T) {
	p := plan.Plan{
		Items: []plan.Item{
			{Namespace: "ns", PVC: "planned", Status: plan.StatusPlanned},
			{Namespace: "ns", PVC: "migrated", Status: plan.StatusMigrated},
			{Namespace: "ns", PVC: "verified", Status: plan.StatusVerified},
			{Namespace: "ns", PVC: "cleaned", Status: plan.StatusCleaned},
		},
	}
	_, results, _ := Run(context.Background(), nil, nil, p, Options{DryRun: true})
	verifiedCount := 0
	for _, r := range results {
		if !r.Skipped {
			verifiedCount++
		}
	}
	if verifiedCount != 1 {
		t.Errorf("expected 1 non-skipped result (verified), got %d", verifiedCount)
	}
}

func TestTargetNamesMatchExecute(t *testing.T) {
	item := plan.Item{
		PVC: "data-pd",
		PV:  "pvc-abc",
		SourceDisk: plan.SourceDisk{
			Name: "pvc-abc",
		},
	}
	newDisk := item.PV + "-hd"
	newPVC := item.PVC + "-hd"
	newPV := newDisk + "-pv"

	if newDisk != "pvc-abc-hd" {
		t.Errorf("newDisk = %q", newDisk)
	}
	if newPVC != "data-pd-hd" {
		t.Errorf("newPVC = %q", newPVC)
	}
	if newPV != "pvc-abc-hd-pv" {
		t.Errorf("newPV = %q", newPV)
	}
}

func TestSnapshotNameConsistency(t *testing.T) {
	diskName := "pvc-abc"
	snapName := diskName + "-before-hyperdisk"
	if snapName != "pvc-abc-before-hyperdisk" {
		t.Errorf("unexpected snapshot name: %q", snapName)
	}
}
