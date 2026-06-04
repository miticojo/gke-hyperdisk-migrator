// SPDX-License-Identifier: Apache-2.0
package assess

import (
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/miticojo/gke-hyperdisk-migrator/internal/inventory"
)

func ptrBool(b bool) *bool { return &b }

func TestParseVolumeHandle_Zonal(t *testing.T) {
	var s inventory.SourceDisk
	parseVolumeHandle("projects/example-project/zones/europe-west1-b/disks/pvc-abc", &s)
	if s.Scope != inventory.ScopeZonal || s.Zone != "europe-west1-b" || s.Name != "pvc-abc" {
		t.Fatalf("got %+v", s)
	}
}

func TestParseVolumeHandle_Regional(t *testing.T) {
	var s inventory.SourceDisk
	parseVolumeHandle("projects/p/regions/europe-west1/disks/pvc-xyz", &s)
	if s.Scope != inventory.ScopeRegional || s.Region != "europe-west1" || s.Name != "pvc-xyz" {
		t.Fatalf("got %+v", s)
	}
}

func TestMachineFamily(t *testing.T) {
	cases := map[string]string{
		"n2-standard-2": "n2",
		"n4-standard-8": "n4",
		"n2d-highmem-4": "n2d",
		"e2-medium":     "e2",
		"weird":         "weird",
	}
	for in, want := range cases {
		if got := machineFamily(in); got != want {
			t.Errorf("machineFamily(%q)=%q want %q", in, got, want)
		}
	}
}

func TestTopWorkload_ReplicaSetBecomesDeployment(t *testing.T) {
	refs := []metav1.OwnerReference{
		{Kind: "ReplicaSet", Name: "pv-writer-9dbbb975f", Controller: ptrBool(true)},
	}
	k, n := topWorkload(refs)
	if k != "Deployment" || n != "pv-writer" {
		t.Errorf("got kind=%q name=%q", k, n)
	}
}

func TestTopWorkload_StatefulSet(t *testing.T) {
	refs := []metav1.OwnerReference{
		{Kind: "StatefulSet", Name: "pg", Controller: ptrBool(true)},
	}
	k, n := topWorkload(refs)
	if k != "StatefulSet" || n != "pg" {
		t.Errorf("got kind=%q name=%q", k, n)
	}
}

func TestInferStatefulSetFromPVCName(t *testing.T) {
	var v inventory.Volume
	inferStatefulSetFromPVCName("data-pg-2", &v)
	if v.StatefulSetOrdinal == nil || *v.StatefulSetOrdinal != 2 {
		t.Fatalf("want ordinal 2, got %v", v.StatefulSetOrdinal)
	}
	if v.WorkloadKind != "StatefulSet" {
		t.Errorf("want StatefulSet kind, got %q", v.WorkloadKind)
	}
}

func TestInferStatefulSetFromPVCName_NonNumericIgnored(t *testing.T) {
	var v inventory.Volume
	inferStatefulSetFromPVCName("data-pd", &v)
	if v.StatefulSetOrdinal != nil {
		t.Errorf("non-ordinal suffix must not set ordinal, got %v", *v.StatefulSetOrdinal)
	}
}
