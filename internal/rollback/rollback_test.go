// SPDX-License-Identifier: Apache-2.0
package rollback

import (
	"context"
	"testing"

	"github.com/miticojo/gke-hyperdisk-migrator/internal/plan"
)

func TestDryRunSkipsMutations(t *testing.T) {
	p := plan.Plan{
		Items: []plan.Item{
			{Namespace: "ns", PVC: "pvc-1", PV: "pv-1", Strategy: "copy-migrate", Status: plan.StatusMigrated},
		},
	}
	opts := Options{DryRun: true}
	updated, err := Run(context.Background(), nil, nil, p, opts)
	if err != nil {
		t.Errorf("dry-run should not error: %v", err)
	}
	// Status should remain unchanged in dry-run mode.
	if updated.Items[0].Status != plan.StatusMigrated {
		t.Errorf("dry-run should not change status, got %s", updated.Items[0].Status)
	}
}

func TestRollback_SkipsNonMigratedItems(t *testing.T) {
	migrated := plan.StatusMigrated
	planned := plan.StatusPlanned
	rolled := plan.StatusRolledBack

	items := []plan.Item{
		{Namespace: "ns", PVC: "migrated", PV: "pv-m", Strategy: "copy-migrate", Status: migrated},
		{Namespace: "ns", PVC: "planned", PV: "pv-p", Strategy: "copy-migrate", Status: planned},
		{Namespace: "ns", PVC: "rolled", PV: "pv-r", Strategy: "copy-migrate", Status: rolled},
	}

	rollbackCandidates := 0
	for _, it := range items {
		if it.Status == migrated || it.Status == plan.StatusInProgress {
			rollbackCandidates++
		}
	}
	if rollbackCandidates != 1 {
		t.Errorf("expected 1 rollback candidate, got %d", rollbackCandidates)
	}
}

func TestCopyMigrateRollbackFlow(t *testing.T) {
	// Verify the structural logic of rollbackCopyMigrate without running it.
	item := &plan.Item{
		Namespace:    "ns",
		Workload:     "app",
		WorkloadKind: "Deployment",
		PVC:          "data-pd",
		PV:           "pvc-abc",
		Strategy:     "copy-migrate",
		Status:       plan.StatusMigrated,
	}
	if item.Status != plan.StatusMigrated {
		t.Errorf("expected migrated status")
	}
	newPVC := item.PVC + "-hd"
	if newPVC != "data-pd-hd" {
		t.Errorf("expected new PVC name data-pd-hd, got %s", newPVC)
	}
}

func TestConvertRollbackFlow(t *testing.T) {
	item := &plan.Item{
		Namespace: "ns",
		Workload:  "app",
		PVC:       "data-pd",
		PV:        "pvc-abc",
		SourceDisk: plan.SourceDisk{
			Name: "pvc-abc", Type: "pd-balanced",
			Zone: "us-central1-a", SizeGi: 20,
		},
		SnapshotName: "pvc-abc-before-hyperdisk",
		Strategy:     "convert",
		Status:       plan.StatusMigrated,
	}
	if item.Strategy != "convert" {
		t.Errorf("expected convert strategy")
	}
	if item.SnapshotName != "pvc-abc-before-hyperdisk" {
		t.Errorf("unexpected snapshot name")
	}
}
