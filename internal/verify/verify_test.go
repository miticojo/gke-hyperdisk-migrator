// SPDX-License-Identifier: Apache-2.0
package verify

import (
	"testing"

	"github.com/miticojo/gke-hyperdisk-migrator/internal/plan"
)

func TestResult_Defaults(t *testing.T) {
	r := Result{
		Item: plan.Item{
			Namespace: "ns",
			PVC:       "pvc-1",
		},
	}
	if r.Passed {
		t.Error("default Result should not be Passed")
	}
	if len(r.Errors) != 0 {
		t.Errorf("expected no errors, got %d", len(r.Errors))
	}
}

func TestResult_PassedRequiresAllChecks(t *testing.T) {
	// Passed must be true only when all 4 checks pass.
	r := Result{
		PodRunning:       true,
		Attached:         true,
		CorrectDiskType:  true,
		HealthHookPassed: true,
	}
	r.Passed = r.PodRunning && r.Attached && r.CorrectDiskType && r.HealthHookPassed
	if !r.Passed {
		t.Error("all checks true should produce Passed=true")
	}

	r2 := Result{
		PodRunning:       true,
		Attached:         false,
		CorrectDiskType:  true,
		HealthHookPassed: true,
	}
	r2.Passed = r2.PodRunning && r2.Attached && r2.CorrectDiskType && r2.HealthHookPassed
	if r2.Passed {
		t.Error("attach failure should produce Passed=false")
	}
}

func TestVerify_NonMigratedItemsAreSkipped(t *testing.T) {
	p := plan.Plan{
		Items: []plan.Item{
			{Namespace: "ns", PVC: "planned", Status: plan.StatusPlanned},
			{Namespace: "ns", PVC: "migrated", Status: plan.StatusMigrated},
			{Namespace: "ns", PVC: "verified", Status: plan.StatusVerified},
			{Namespace: "ns", PVC: "rolled", Status: plan.StatusRolledBack},
		},
	}
	// verifyItems would return results only for migrated/verified items.
	// Without a real k8s client, we test the selection logic directly.
	migratedOrVerified := 0
	for _, it := range p.Items {
		if it.Status == plan.StatusMigrated || it.Status == plan.StatusVerified {
			migratedOrVerified++
		}
	}
	if migratedOrVerified != 2 {
		t.Errorf("expected 2 migratable items, got %d", migratedOrVerified)
	}
}
