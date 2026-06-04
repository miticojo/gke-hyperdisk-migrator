// SPDX-License-Identifier: Apache-2.0
package operator

import (
	"context"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/miticojo/gke-hyperdisk-migrator/internal/plan"
)

func TestParseGVK(t *testing.T) {
	tests := []struct {
		gvk       string
		wantKind  string
		wantGroup string
	}{
		{"Cluster.postgresql.cnpg.io", "Cluster", "postgresql.cnpg.io"},
		{"PerconaXtraDBCluster.pxc.percona.com", "PerconaXtraDBCluster", "pxc.percona.com"},
		{"Kafka.kafka.strimzi.io", "Kafka", "kafka.strimzi.io"},
		{"Elasticsearch.elasticsearch.k8s.elastic.co", "Elasticsearch", "elasticsearch.k8s.elastic.co"},
		{"NoDot", "NoDot", ""},
	}
	for _, tt := range tests {
		kind, group := ParseGVK(tt.gvk)
		if kind != tt.wantKind || group != tt.wantGroup {
			t.Errorf("ParseGVK(%q) = (%q, %q), want (%q, %q)", tt.gvk, kind, group, tt.wantKind, tt.wantGroup)
		}
	}
}

func TestGVKToGVR(t *testing.T) {
	tests := []struct {
		gvk        string
		apiVersion string
		wantGroup  string
		wantRes    string
	}{
		{"Cluster.postgresql.cnpg.io", "v1", "postgresql.cnpg.io", "clusters"},
		{"PerconaXtraDBCluster.pxc.percona.com", "v1", "pxc.percona.com", "perconaxtradbclusters"},
	}
	for _, tt := range tests {
		gvr := gvkToGVR(tt.gvk, tt.apiVersion)
		if gvr.Group != tt.wantGroup {
			t.Errorf("Group = %q, want %q", gvr.Group, tt.wantGroup)
		}
		if gvr.Resource != tt.wantRes {
			t.Errorf("Resource = %q, want %q", gvr.Resource, tt.wantRes)
		}
	}
}

func TestLookup_ReturnsKnownOperators(t *testing.T) {
	known := []string{
		"cluster.postgresql.cnpg.io",
		"perconaxtradbcluster.pxc.percona.com",
		"kafka.kafka.strimzi.io",
		"elasticsearch.elasticsearch.k8s.elastic.co",
	}
	for _, gvk := range known {
		if !Known(gvk) {
			t.Errorf("expected %s to be known", gvk)
		}
		proc, ok := Lookup(gvk)
		if !ok {
			t.Errorf("Lookup(%s) returned not ok", gvk)
		}
		if proc.APIVersion == "" {
			t.Errorf("%s has empty APIVersion", gvk)
		}
		if proc.StorageClassPath == "" {
			t.Errorf("%s has empty StorageClassPath", gvk)
		}
		if proc.InSyncCondition == "" {
			t.Errorf("%s has empty InSyncCondition", gvk)
		}
	}
}

func TestLookup_CaseInsensitive(t *testing.T) {
	if !Known("Cluster.postgresql.cnpg.io") {
		t.Error("case-insensitive lookup failed")
	}
}

func TestLookup_Unknown(t *testing.T) {
	if Known("mongodb.com") {
		t.Error("unknown operator should not be known")
	}
	_, ok := Lookup("mongodb.com")
	if ok {
		t.Error("lookup of unknown should return false")
	}
}

func TestAll_ReturnsAll(t *testing.T) {
	all := All()
	if len(all) != 4 {
		t.Errorf("expected 4 operators, got %d", len(all))
	}
}

func TestBuildNestedPatch_SimplePath(t *testing.T) {
	result := buildNestedPatch([]string{"spec", "storage", "storageClass"}, "hyperdisk-balanced")
	spec, _ := result["spec"].(map[string]any)
	storage, _ := spec["storage"].(map[string]any)
	val, _ := storage["storageClass"].(string)
	if val != "hyperdisk-balanced" {
		t.Errorf("expected hyperdisk-balanced, got %s", val)
	}
}

func TestBuildNestedPatch_SinglePart(t *testing.T) {
	result := buildNestedPatch([]string{"storageClass"}, "hyperdisk-ssd")
	val, _ := result["storageClass"].(string)
	if val != "hyperdisk-ssd" {
		t.Errorf("expected hyperdisk-ssd, got %s", val)
	}
}

func TestBuildNestedPatch_ArrayPath(t *testing.T) {
	// Path like spec.nodeSets[].volumeClaimTemplates
	result := buildNestedPatch([]string{"spec", "nodeSets[]", "volumeClaimTemplates"}, "hyperdisk")
	val, _ := result["spec"].(map[string]any)["nodeSets"].([]any)[0].(map[string]any)["volumeClaimTemplates"].(string)
	if val != "hyperdisk" {
		t.Errorf("expected hyperdisk, got %s", val)
	}
}

func TestIsConditionTrue_Found(t *testing.T) {
	cr := &unstructured.Unstructured{}
	cr.Object = map[string]any{
		"status": map[string]any{
			"conditions": []any{
				map[string]any{"type": "Ready", "status": "True", "lastTransitionTime": "2026-01-01"},
				map[string]any{"type": "Scheduled", "status": "False"},
			},
		},
	}
	if !isConditionTrue(cr, "Ready") {
		t.Error("expected Ready condition to be True")
	}
}

func TestIsConditionTrue_NotFound(t *testing.T) {
	cr := &unstructured.Unstructured{}
	cr.Object = map[string]any{
		"status": map[string]any{
			"conditions": []any{
				map[string]any{"type": "NotReady", "status": "True"},
			},
		},
	}
	if isConditionTrue(cr, "Ready") {
		t.Error("expected Ready to be false")
	}
}

func TestIsConditionTrue_NoConditions(t *testing.T) {
	cr := &unstructured.Unstructured{}
	cr.Object = map[string]any{
		"status": map[string]any{},
	}
	if isConditionTrue(cr, "Ready") {
		t.Error("expected false for no conditions")
	}
}

func TestDryRunSkipsMutations(t *testing.T) {
	item := &plan.Item{
		Namespace:    "ns",
		Workload:     "app",
		OperatorGVK:  "Cluster.postgresql.cnpg.io",
		OperatorName: "my-cluster",
		Strategy:     "operator-managed",
		Target:       plan.Target{DiskType: "hyperdisk-balanced", Tier: "gold"},
	}
	err := Run(context.Background(), nil, nil, item, nil, MigrateOptions{DryRun: true})
	if err != nil {
		t.Errorf("dry-run should not error: %v", err)
	}
}

func TestLookupTierPerformance(t *testing.T) {
	tiers := []plan.PerfTier{
		{Name: "silver", IOPS: 3000, ThroughputMiBps: 188},
		{Name: "gold", IOPS: 6000, ThroughputMiBps: 345},
	}
	iops, tput := lookupTierPerformance(tiers, "gold")
	if iops != 6000 || tput != 345 {
		t.Errorf("lookup gold = (%d, %d), want (6000, 345)", iops, tput)
	}
	iops, tput = lookupTierPerformance(tiers, "unknown")
	if iops != 0 || tput != 0 {
		t.Errorf("lookup unknown = (%d, %d), want (0, 0)", iops, tput)
	}
}

func TestMigrate_FailsForUnknownOperator(t *testing.T) {
	item := &plan.Item{
		OperatorGVK:  "mongodb.com/v1",
		OperatorName: "my-mongo",
		Target:       plan.Target{DiskType: "hyperdisk-balanced"},
	}
	err := Run(context.Background(), nil, nil, item, nil, MigrateOptions{})
	if err == nil {
		t.Fatal("expected error for unknown operator")
	}
	if !strings.Contains(err.Error(), "not in registry") {
		t.Errorf("unexpected error: %v", err)
	}
}

func TestIsConditionTrue_StatusNotTrue(t *testing.T) {
	cr := &unstructured.Unstructured{}
	cr.Object = map[string]any{
		"status": map[string]any{
			"conditions": []any{
				map[string]any{"type": "Ready", "status": "False"},
			},
		},
	}
	if isConditionTrue(cr, "Ready") {
		t.Error("expected false when status is False")
	}
}

func TestIsConditionTrue_NoStatusField(t *testing.T) {
	cr := &unstructured.Unstructured{}
	cr.Object = map[string]any{}
	if isConditionTrue(cr, "Ready") {
		t.Error("expected false with no status field")
	}
}

func TestBuildNestedPatch_EmptyParts(t *testing.T) {
	result := buildNestedPatch(nil, "test")
	if result != nil {
		t.Error("expected nil for empty parts")
	}
}
