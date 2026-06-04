// SPDX-License-Identifier: Apache-2.0
package plan

import (
	"testing"
	"time"

	"github.com/miticojo/gke-hyperdisk-migrator/internal/inventory"
)

func fixedNow() time.Time { return time.Date(2026, 6, 4, 10, 0, 0, 0, time.UTC) }

func baseInventory() inventory.Inventory {
	return inventory.Inventory{
		Cluster:  "example-cluster",
		Project:  "example-project",
		Location: "europe-west1-b",
		Volumes: []inventory.Volume{
			{
				Namespace: "default", Workload: "pv-writer", WorkloadKind: "Deployment",
				PVC: "data-pd", PV: "pvc-13843ff8", AccessMode: inventory.AccessRWO,
				Source: inventory.SourceDisk{
					Name: "pvc-13843ff8", Type: "pd-balanced", Scope: inventory.ScopeZonal,
					Zone: "europe-west1-b", SizeGi: 20,
				},
				Sizing: inventory.SizingInfo{
					RecommendedIOPS: 5200, RecommendedMiBps: 260, Confidence: "high",
					ObservedP99IOPS: 4100, ObservedPeakMiBps: 210,
				},
			},
		},
	}
}

func TestGenerate_ZonalProducesCopyMigrateGoldSnapshot(t *testing.T) {
	p := Generate(baseInventory(), GenerateOptions{TargetNodePool: "n4-pool", Now: fixedNow})
	if len(p.Items) != 1 {
		t.Fatalf("want 1 item, got %d", len(p.Items))
	}
	it := p.Items[0]
	if it.Strategy != "copy-migrate" {
		t.Errorf("strategy: want copy-migrate, got %s", it.Strategy)
	}
	if it.Target.DiskType != "hyperdisk-balanced" {
		t.Errorf("target disk: got %s", it.Target.DiskType)
	}
	if it.Target.Tier != "gold" {
		t.Errorf("tier: want gold, got %s", it.Target.Tier)
	}
	if it.SnapshotName != "pvc-13843ff8-before-hyperdisk" {
		t.Errorf("snapshot name: got %s", it.SnapshotName)
	}
	if it.Status != StatusPlanned {
		t.Errorf("status: want planned, got %s", it.Status)
	}
	if p.APIVersion != CurrentAPIVersion {
		t.Errorf("apiVersion: got %s", p.APIVersion)
	}
}

func TestGenerate_DefaultsHeadroom30(t *testing.T) {
	p := Generate(baseInventory(), GenerateOptions{Now: fixedNow})
	if p.Defaults.HeadroomPct != 30 {
		t.Errorf("default headroom should be 30, got %d", p.Defaults.HeadroomPct)
	}
}

func TestGenerate_RWXBecomesManualReview(t *testing.T) {
	inv := baseInventory()
	inv.Volumes[0].AccessMode = inventory.AccessRWX
	p := Generate(inv, GenerateOptions{Now: fixedNow})
	if p.Items[0].Status != StatusManualReview {
		t.Fatalf("RWX must be manual-review, got %s", p.Items[0].Status)
	}
	if p.Items[0].Target.DiskType != "" {
		t.Errorf("manual-review item must not carry a target, got %+v", p.Items[0].Target)
	}
}

func TestGenerate_AlreadyHyperdiskVerifiedNoTarget(t *testing.T) {
	inv := baseInventory()
	inv.Volumes[0].Source.AlreadyHyperdisk = true
	inv.Volumes[0].Source.Type = "hyperdisk-balanced"
	p := Generate(inv, GenerateOptions{Now: fixedNow})
	if p.Items[0].Status != StatusVerified {
		t.Fatalf("already-hyperdisk must be verified/noop, got %s", p.Items[0].Status)
	}
}

func TestGenerate_RegionalTargetsHA(t *testing.T) {
	inv := baseInventory()
	inv.Volumes[0].Source.Scope = inventory.ScopeRegional
	inv.Volumes[0].Source.Region = "europe-west1"
	inv.Volumes[0].Source.ReplicaZones = []string{"europe-west1-b", "europe-west1-c"}
	p := Generate(inv, GenerateOptions{TargetNodePool: "n4-pool", Now: fixedNow})
	if p.Items[0].Target.DiskType != "hyperdisk-balanced-high-availability" {
		t.Errorf("regional target: got %s", p.Items[0].Target.DiskType)
	}
}
