// SPDX-License-Identifier: Apache-2.0
package execute

import (
	"context"
	"testing"

	"github.com/miticojo/gke-hyperdisk-migrator/internal/plan"
)

func TestTargetDiskName(t *testing.T) {
	tests := []struct {
		pvName, diskName, want string
	}{
		{"pvc-abc123", "pvc-abc123", "pvc-abc123-hd"},
		{"", "my-disk", "my-disk-hd"},
		{"pv-name", "", "pv-name-hd"},
	}
	for _, tt := range tests {
		got := targetDiskName(tt.pvName, tt.diskName)
		if got != tt.want {
			t.Errorf("targetDiskName(%q, %q) = %q, want %q", tt.pvName, tt.diskName, got, tt.want)
		}
	}
}

func TestTargetPVCName(t *testing.T) {
	if got := targetPVCName("data-pd"); got != "data-pd-hd" {
		t.Errorf("targetPVCName(data-pd) = %q, want data-pd-hd", got)
	}
}

func TestLookupTierPerformance(t *testing.T) {
	tiers := []plan.PerfTier{
		{Name: "silver", IOPS: 3000, ThroughputMiBps: 188},
		{Name: "gold", IOPS: 6000, ThroughputMiBps: 345},
		{Name: "platinum", IOPS: 12000, ThroughputMiBps: 600},
	}
	tests := []struct {
		tierName       string
		wantIOPS       int64
		wantThroughput int64
	}{
		{"silver", 3000, 188},
		{"gold", 6000, 345},
		{"platinum", 12000, 600},
		{"unknown", 0, 0},
	}
	for _, tt := range tests {
		iops, tput := lookupTierPerformance(tiers, tt.tierName)
		if iops != tt.wantIOPS || tput != tt.wantThroughput {
			t.Errorf("lookupTierPerformance(%q) = (%d, %d), want (%d, %d)",
				tt.tierName, iops, tput, tt.wantIOPS, tt.wantThroughput)
		}
	}
}

func TestDiskURI(t *testing.T) {
	tests := []struct {
		project, zone, region, disk, want string
	}{
		{"my-proj", "us-central1-a", "", "my-disk",
			"projects/my-proj/zones/us-central1-a/disks/my-disk"},
		{"my-proj", "", "us-central1", "my-disk",
			"projects/my-proj/regions/us-central1/disks/my-disk"},
		{"my-proj", "us-central1-a", "us-central1", "my-disk",
			"projects/my-proj/regions/us-central1/disks/my-disk"},
	}
	for _, tt := range tests {
		got := diskURI(tt.project, tt.zone, tt.region, tt.disk)
		if got != tt.want {
			t.Errorf("diskURI(%q, %q, %q, %q) = %q, want %q",
				tt.project, tt.zone, tt.region, tt.disk, got, tt.want)
		}
	}
}

func TestBuildStaticPVPVC(t *testing.T) {
	item := &plan.Item{
		Namespace:    "default",
		Workload:     "pv-writer",
		WorkloadKind: "Deployment",
		PVC:          "data-pd",
		PV:           "pvc-13843ff8",
		SourceDisk: plan.SourceDisk{
			Name: "pvc-13843ff8", Type: "pd-balanced",
			Scope: "zonal", Zone: "europe-west1-b", SizeGi: 20,
		},
		Target: plan.Target{
			DiskType: "hyperdisk-balanced",
			Tier:     "gold",
			NodePool: "n4-pool",
		},
		Strategy: "copy-migrate",
	}
	tiers := []plan.PerfTier{
		{Name: "silver", IOPS: 3000, ThroughputMiBps: 188},
		{Name: "gold", IOPS: 6000, ThroughputMiBps: 345},
		{Name: "platinum", IOPS: 12000, ThroughputMiBps: 600},
	}

	pv, pvc := buildStaticPVPVC(item, tiers, "my-project")

	if pv == nil || pvc == nil {
		t.Fatal("buildStaticPVPVC returned nil")
	}

	// PV checks.
	if pv.Name != "pvc-13843ff8-hd-pv" {
		t.Errorf("pv.Name = %q, want pvc-13843ff8-hd-pv", pv.Name)
	}
	if pv.Spec.StorageClassName != "hyperdisk-balanced" {
		t.Errorf("pv StorageClassName = %q, want hyperdisk-balanced", pv.Spec.StorageClassName)
	}
	if *pv.Spec.VolumeAttributesClassName != "vac-gold" {
		t.Errorf("pv VolumeAttributesClassName = %q, want vac-gold", *pv.Spec.VolumeAttributesClassName)
	}
	if pv.Spec.CSI == nil {
		t.Fatal("pv.Spec.CSI is nil")
	}
	if pv.Spec.CSI.Driver != "pd.csi.storage.gke.io" {
		t.Errorf("CSI driver = %q", pv.Spec.CSI.Driver)
	}
	if pv.Spec.CSI.VolumeHandle != "projects/my-project/zones/europe-west1-b/disks/pvc-13843ff8-hd" {
		t.Errorf("VolumeHandle = %q", pv.Spec.CSI.VolumeHandle)
	}

	// PVC checks.
	if pvc.Name != "data-pd-hd" {
		t.Errorf("pvc.Name = %q, want data-pd-hd", pvc.Name)
	}
	if pvc.Namespace != "default" {
		t.Errorf("pvc.Namespace = %q", pvc.Namespace)
	}
	if *pvc.Spec.StorageClassName != "hyperdisk-balanced" {
		t.Errorf("pvc StorageClassName = %q", *pvc.Spec.StorageClassName)
	}
	if *pvc.Spec.VolumeAttributesClassName != "vac-gold" {
		t.Errorf("pvc VolumeAttributesClassName = %q", *pvc.Spec.VolumeAttributesClassName)
	}
	if pvc.Spec.VolumeName != "pvc-13843ff8-hd-pv" {
		t.Errorf("pvc VolumeName = %q, want pvc-13843ff8-hd-pv", pvc.Spec.VolumeName)
	}
}

func TestBuildStaticPVPVC_Regional(t *testing.T) {
	item := &plan.Item{
		Namespace:    "default",
		Workload:     "regional-app",
		WorkloadKind: "Deployment",
		PVC:          "data-regional",
		PV:           "pvc-regional-001",
		SourceDisk: plan.SourceDisk{
			Name: "pvc-regional-001", Type: "pd-balanced",
			Scope: "regional", Region: "europe-west1",
			ReplicaZones: []string{"europe-west1-b", "europe-west1-c"},
			SizeGi:       100,
		},
		Target: plan.Target{
			DiskType: "hyperdisk-balanced-high-availability",
			Tier:     "platinum",
			NodePool: "n4-pool",
		},
		Strategy: "copy-migrate",
	}
	tiers := []plan.PerfTier{
		{Name: "platinum", IOPS: 12000, ThroughputMiBps: 600},
	}

	pv, pvc := buildStaticPVPVC(item, tiers, "my-project")

	if pv.Spec.StorageClassName != "hyperdisk-balanced-high-availability" {
		t.Errorf("regional StorageClassName = %q", pv.Spec.StorageClassName)
	}
	if *pv.Spec.VolumeAttributesClassName != "vac-platinum" {
		t.Errorf("regional VAC = %q, want vac-platinum", *pv.Spec.VolumeAttributesClassName)
	}
	expectedHandle := "projects/my-project/regions/europe-west1/disks/pvc-regional-001-hd"
	if pv.Spec.CSI.VolumeHandle != expectedHandle {
		t.Errorf("regional VolumeHandle = %q, want %q", pv.Spec.CSI.VolumeHandle, expectedHandle)
	}
	if pvc.Spec.VolumeName != "pvc-regional-001-hd-pv" {
		t.Errorf("regional pvc VolumeName = %q", pvc.Spec.VolumeName)
	}
}

func TestBuildStaticPVPVC_StatefulSet(t *testing.T) {
	item := &plan.Item{
		Namespace:    "db",
		Workload:     "postgres",
		WorkloadKind: "StatefulSet",
		PVC:          "data-postgres-0",
		PV:           "pvc-postgres-0",
		SourceDisk: plan.SourceDisk{
			Name: "pvc-postgres-0", Type: "pd-ssd",
			Scope: "zonal", Zone: "us-central1-a", SizeGi: 50,
		},
		Target: plan.Target{
			DiskType: "hyperdisk-balanced",
			Tier:     "gold",
			NodePool: "n4-pool",
		},
		Strategy: "copy-migrate",
	}
	tiers := []plan.PerfTier{
		{Name: "gold", IOPS: 6000, ThroughputMiBps: 345},
	}

	_, pvc := buildStaticPVPVC(item, tiers, "my-project")

	// StatefulSet PVC keeps the original name (not + "-hd").
	if pvc.Name != "data-postgres-0" {
		t.Errorf("statefulset pvc.Name = %q, want data-postgres-0", pvc.Name)
	}
}

func TestSelectItems_ScopeFilter(t *testing.T) {
	p := plan.Plan{
		Rollout: plan.Rollout{
			Scope: plan.Scope{Type: "namespace", Selector: "prod"},
		},
		Items: []plan.Item{
			{Namespace: "prod", PVC: "pvc-1", PV: "pv-1", Status: plan.StatusPlanned},
			{Namespace: "staging", PVC: "pvc-2", PV: "pv-2", Status: plan.StatusPlanned},
			{Namespace: "prod", PVC: "pvc-3", PV: "pv-3", Status: plan.StatusManualReview},
		},
	}
	e := &Executor{plan: p}
	indices := e.selectItemIndices(context.Background())
	if len(indices) != 1 {
		t.Fatalf("expected 1 matching item (prod + planned), got %d", len(indices))
	}
	if e.plan.Items[indices[0]].PVC != "pvc-1" {
		t.Errorf("selected PVC = %q, want pvc-1", e.plan.Items[indices[0]].PVC)
	}
}

func TestSelectItems_OrdinalOrder(t *testing.T) {
	ord2 := 2
	ord0 := 0
	ord1 := 1
	p := plan.Plan{
		Items: []plan.Item{
			{Namespace: "db", Workload: "pg", PVC: "data-pg-2", PV: "pv-2", StatefulSetOrdinal: &ord2, Status: plan.StatusPlanned},
			{Namespace: "db", Workload: "pg", PVC: "data-pg-0", PV: "pv-0", StatefulSetOrdinal: &ord0, Status: plan.StatusPlanned},
			{Namespace: "db", Workload: "pg", PVC: "data-pg-1", PV: "pv-1", StatefulSetOrdinal: &ord1, Status: plan.StatusPlanned},
		},
	}
	e := &Executor{plan: p}
	indices := e.selectItemIndices(context.Background())
	if len(indices) != 3 {
		t.Fatalf("expected 3 items, got %d", len(indices))
	}
	// Should be ordered 0, 1, 2.
	ords := make([]int, 3)
	for i, idx := range indices {
		ords[i] = *p.Items[idx].StatefulSetOrdinal
	}
	if ords[0] != 0 || ords[1] != 1 || ords[2] != 2 {
		t.Errorf("ordinal order = %v, want [0 1 2]", ords)
	}
}

func TestSelectItems_SkipsNonPlanned(t *testing.T) {
	p := plan.Plan{
		Items: []plan.Item{
			{Namespace: "ns", PVC: "pvc-1", PV: "pv-1", Status: plan.StatusPlanned},
			{Namespace: "ns", PVC: "pvc-2", PV: "pv-2", Status: plan.StatusMigrated},
			{Namespace: "ns", PVC: "pvc-3", PV: "pv-3", Status: plan.StatusVerified},
			{Namespace: "ns", PVC: "pvc-4", PV: "pv-4", Status: plan.StatusRolledBack},
			{Namespace: "ns", PVC: "pvc-5", PV: "pv-5", Status: plan.StatusCleaned},
			{Namespace: "ns", PVC: "pvc-6", PV: "pv-6", Status: plan.StatusManualReview},
		},
	}
	e := &Executor{plan: p}
	indices := e.selectItemIndices(context.Background())
	if len(indices) != 1 {
		t.Fatalf("expected 1 planned item, got %d", len(indices))
	}
	if e.plan.Items[indices[0]].PVC != "pvc-1" {
		t.Errorf("selected %q, want pvc-1", e.plan.Items[indices[0]].PVC)
	}
}

func TestMatchesScope(t *testing.T) {
	tests := []struct {
		name      string
		scopeType string
		selector  string
		item      plan.Item
		want      bool
	}{
		{"pvc match", "pvc", "my-pvc", plan.Item{PVC: "my-pvc"}, true},
		{"pvc no match", "pvc", "my-pvc", plan.Item{PVC: "other"}, false},
		{"workload match", "workload", "my-app", plan.Item{Workload: "my-app"}, true},
		{"namespace match", "namespace", "prod", plan.Item{Namespace: "prod"}, true},
		{"cluster always", "cluster", "", plan.Item{}, true},
		{"empty scope always", "", "", plan.Item{}, true},
	}
	e := &Executor{plan: plan.Plan{Rollout: plan.Rollout{Scope: plan.Scope{}}}}
	for _, tt := range tests {
		e.plan.Rollout.Scope = plan.Scope{Type: tt.scopeType, Selector: tt.selector}
		got := e.matchesScope(context.Background(), tt.item)
		if got != tt.want {
			t.Errorf("%s: matchesScope(%+v) = %v, want %v", tt.name, tt.item, got, tt.want)
		}
	}
}
