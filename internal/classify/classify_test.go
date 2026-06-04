// SPDX-License-Identifier: Apache-2.0
package classify

import (
	"testing"

	"github.com/miticojo/gke-hyperdisk-migrator/internal/inventory"
)

func zonalRWO() inventory.Volume {
	return inventory.Volume{
		AccessMode: inventory.AccessRWO,
		Source:     inventory.SourceDisk{Type: "pd-balanced", Scope: inventory.ScopeZonal},
	}
}

func TestClassify_ZonalDefaultCopyMigrate(t *testing.T) {
	d := Classify(zonalRWO(), Options{})
	if d.Strategy != CopyMigrate {
		t.Fatalf("want copy-migrate, got %s", d.Strategy)
	}
	if d.TargetDiskType != hyperdiskBalanced {
		t.Errorf("want %s, got %s", hyperdiskBalanced, d.TargetDiskType)
	}
}

func TestClassify_ZonalConvertOptIn(t *testing.T) {
	d := Classify(zonalRWO(), Options{PreferConvert: true})
	if d.Strategy != Convert {
		t.Fatalf("want convert, got %s", d.Strategy)
	}
}

func TestClassify_RegionalAlwaysCopyMigrateHA_EvenWithConvertFlag(t *testing.T) {
	v := zonalRWO()
	v.Source.Scope = inventory.ScopeRegional
	d := Classify(v, Options{PreferConvert: true}) // convert must be ignored
	if d.Strategy != CopyMigrate {
		t.Fatalf("regional must be copy-migrate, got %s", d.Strategy)
	}
	if d.TargetDiskType != hyperdiskBalancedHA {
		t.Errorf("regional target must be HDBHA, got %s", d.TargetDiskType)
	}
}

func TestClassify_AlreadyHyperdiskNoOp(t *testing.T) {
	v := zonalRWO()
	v.Source.AlreadyHyperdisk = true
	v.Source.Type = "hyperdisk-balanced"
	if d := Classify(v, Options{}); d.Strategy != NoOp {
		t.Fatalf("want noop, got %s", d.Strategy)
	}
}

func TestClassify_RWXStopsForReview(t *testing.T) {
	v := zonalRWO()
	v.AccessMode = inventory.AccessRWX
	d := Classify(v, Options{})
	if d.Strategy != Stop || !d.RequiresReview {
		t.Fatalf("RWX must stop for review, got %+v", d)
	}
}

func TestClassify_KnownOperatorManaged(t *testing.T) {
	v := zonalRWO()
	v.Operator = &inventory.OperatorRef{GVK: "Cluster.postgresql.cnpg.io", Known: true}
	if d := Classify(v, Options{}); d.Strategy != OperatorManaged {
		t.Fatalf("want operator-managed, got %s", d.Strategy)
	}
}

func TestClassify_UnknownOperatorStops(t *testing.T) {
	v := zonalRWO()
	v.Operator = &inventory.OperatorRef{GVK: "Foo.example.com", Known: false}
	d := Classify(v, Options{})
	if d.Strategy != Stop || !d.RequiresReview {
		t.Fatalf("unknown CRD must stop for SME review, got %+v", d)
	}
}

func TestClassify_OperatorBeatsConvertFlag(t *testing.T) {
	v := zonalRWO()
	v.Operator = &inventory.OperatorRef{GVK: "Cluster.postgresql.cnpg.io", Known: true}
	if d := Classify(v, Options{PreferConvert: true}); d.Strategy != OperatorManaged {
		t.Fatalf("operator-managed must beat convert, got %s", d.Strategy)
	}
}
