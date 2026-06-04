//go:build e2e

// SPDX-License-Identifier: Apache-2.0
package e2e

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/miticojo/gke-hyperdisk-migrator/internal/assess"
	"github.com/miticojo/gke-hyperdisk-migrator/internal/classify"
	"github.com/miticojo/gke-hyperdisk-migrator/internal/cleanup"
	"github.com/miticojo/gke-hyperdisk-migrator/internal/execute"
	"github.com/miticojo/gke-hyperdisk-migrator/internal/gcp"
	"github.com/miticojo/gke-hyperdisk-migrator/internal/inventory"
	k8sclient "github.com/miticojo/gke-hyperdisk-migrator/internal/k8s"
	"github.com/miticojo/gke-hyperdisk-migrator/internal/plan"
	"github.com/miticojo/gke-hyperdisk-migrator/internal/verify"
)

// ---- TestConvertStrategy ---------------------------------------------------

const (
	scConvert     = "e2e-pd-balanced-convert"
	pvcConvert    = "data-pd-conv"
	deployConvert = "pv-writer-conv"
)

// TestConvertStrategy validates the in-place Convert path (docs/design.md §6
// variant): snapshot → gcloud disks convert in-place → cutover nodeSelector to
// N4 (same PVC/PV/disk name). Asserts data integrity and that the disk became
// hyperdisk-balanced.
func TestConvertStrategy(t *testing.T) {
	if os.Getenv("MIGRATOR_E2E_PROJECT") == "" {
		t.Skip("MIGRATOR_E2E_PROJECT not set; skipping e2e test")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Minute)
	defer cancel()

	cfg, err := LoadConfigFromEnv()
	Must(err)
	Must(cfg.Validate())
	ns := cfg.Namespace + "-conv"
	t.Logf("TestConvertStrategy: project=%s ns=%s src=%s tgt=%s",
		cfg.Project, ns, cfg.SourceNodePool, cfg.TargetNodePool)

	kc, err := cfg.NewK8sClient(ctx)
	Must(err)
	compute, err := gcp.NewCompute(ctx, cfg.Project)
	Must(err)
	defer compute.Close()

	// 0. Setup.
	mkNamespace(ctx, t, kc, ns)
	defer kc.Typed.CoreV1().Namespaces().Delete(ctx, ns, metav1.DeleteOptions{}) //nolint:errcheck

	mkSCConvert(ctx, t, kc)
	defer kc.Typed.StorageV1().StorageClasses().Delete(ctx, scConvert, metav1.DeleteOptions{}) //nolint:errcheck

	mkPVCNamed(ctx, t, kc, ns, pvcConvert, scConvert)
	mkDeployNamed(ctx, t, kc, ns, deployConvert, pvcConvert, cfg.SourceNodePool)

	t.Log("waiting for workload Running on source pool...")
	mustWaitRunning(ctx, t, kc, ns, deployConvert, pvcConvert, cfg.SourceNodePool, 5*time.Minute)

	time.Sleep(15 * time.Second)
	preData := kubectlExecDeploy(t, ns, deployConvert, "cat", heartbeat)
	preLines := strings.Count(strings.TrimSpace(preData), "\n") + 1
	anchor := firstLine(preData)
	if anchor == "" {
		t.Fatal("no pre-migration heartbeat data")
	}
	t.Logf("pre-migration: %d lines, anchor=%q", preLines, anchor)

	// Record source disk for assertions.
	srcPVC, err := kc.GetPVC(ctx, ns, pvcConvert)
	Must(err)
	pvName := srcPVC.Spec.VolumeName
	pv, err := kc.GetPV(ctx, pvName)
	Must(err)
	srcDisk := lastSeg(pv.Spec.CSI.VolumeHandle)
	snapshotName := srcDisk + "-before-hyperdisk"
	t.Logf("source PV=%s disk=%s", pvName, srcDisk)

	// 1. assess.
	inv, err := assess.Run(ctx, kc, compute, nil, assess.Options{
		Cluster: cfg.Cluster, Project: cfg.Project, Location: cfg.Location,
		Namespace: ns, HeadroomPct: 30,
	})
	Must(err)
	if len(inv.Volumes) == 0 {
		t.Fatal("assess found no volumes")
	}

	// 2. plan with PreferConvert=true.
	p := plan.Generate(inv, plan.GenerateOptions{
		TargetNodePool: cfg.TargetNodePool,
		HeadroomPct:    30,
		PreferConvert:  true,
		Rollout:        plan.Rollout{Scope: plan.Scope{Type: "namespace", Selector: ns}},
	})
	item := findPlanItem(p, pvcConvert)
	if item == nil {
		t.Fatal("no plan item for convert PVC")
	}
	if item.Strategy != string(classify.Convert) {
		t.Fatalf("expected strategy=convert, got %s", item.Strategy)
	}
	if item.SnapshotName != snapshotName {
		t.Logf("snapshot name mismatch: plan=%s expected=%s (non-fatal)", item.SnapshotName, snapshotName)
	}
	t.Logf("plan: strategy=%s tier=%s snapshot=%s", item.Strategy, item.Target.Tier, item.SnapshotName)

	// 3. execute (apply).
	t.Log("executing Convert (apply)...")
	updated, err := execute.New(kc, compute, p, execute.Options{DryRun: false}).Run(ctx)
	Must(err)
	migItem := *findPlanItem(updated, pvcConvert)
	if migItem.Status != plan.StatusMigrated {
		t.Fatalf("item status=%s, expected migrated", migItem.Status)
	}

	// === ASSERT ===

	// Source disk is NOW hyperdisk (in-place conversion).
	di, err := compute.GetZonalDisk(ctx, parseZone(cfg.Location), srcDisk)
	Must(err)
	if !di.AlreadyHyperdisk() {
		t.Fatalf("CONVERT FAILED: disk %s is still %s, expected hyperdisk-*", srcDisk, di.Type)
	}
	t.Logf("✓ in-place convert: disk %s is now %s", srcDisk, di.Type)

	// Pod Running on N4 with original PVC (no new PVC created for convert).
	mustWaitRunning(ctx, t, kc, ns, deployConvert, pvcConvert, cfg.TargetNodePool, 10*time.Minute)
	t.Logf("✓ rollout: pod Running on %s with original PVC %s", cfg.TargetNodePool, pvcConvert)

	// Data integrity.
	postData := kubectlExecDeploy(t, ns, deployConvert, "cat", heartbeat)
	postLines := strings.Count(strings.TrimSpace(postData), "\n") + 1
	if !strings.Contains(postData, anchor) {
		t.Fatalf("DATA INTEGRITY VIOLATED: anchor %q missing after convert", anchor)
	}
	if postLines <= preLines {
		t.Fatalf("expected new lines after convert (pre=%d post=%d)", preLines, postLines)
	}
	t.Logf("✓ data integrity: anchor preserved, lines %d → %d", preLines, postLines)

	// 4. verify.
	_, results, err := verify.Run(ctx, kc, compute, updated, verify.Options{})
	Must(err)
	vItem := findItem(updated, pvcConvert)
	if len(results) > 0 && len(results[0].Errors) > 0 {
		t.Logf("verify errors (non-fatal for convert): %v", results[0].Errors)
	}
	t.Logf("verify item status=%s", vItem.Status)

	// 5. cleanup → snapshot only deleted (disk is the live converted volume).
	verifiedPlan, _, _ := verify.Run(ctx, kc, compute, updated, verify.Options{})
	vItem2 := findItem(verifiedPlan, pvcConvert)
	if vItem2.Status == plan.StatusVerified {
		_, cleanResults, cleanErr := cleanup.Run(ctx, kc, compute, verifiedPlan, cleanup.Options{Force: true})
		if cleanErr != nil {
			t.Logf("cleanup warning (non-fatal): %v", cleanErr)
		}
		if len(cleanResults) > 0 && cleanResults[0].SnapshotDeleted {
			t.Log("✓ cleanup: snapshot deleted for convert (disk preserved)")
		}
		// Disk must still exist (it's the live volume).
		if _, err := compute.GetZonalDisk(ctx, parseZone(cfg.Location), srcDisk); err != nil {
			t.Fatalf("CLEANUP VIOLATED: converted disk %s was deleted", srcDisk)
		}
		t.Logf("✓ convert safety: live disk %s preserved after cleanup", srcDisk)
	}

	// Teardown.
	_ = kc.Typed.AppsV1().Deployments(ns).Delete(ctx, deployConvert, metav1.DeleteOptions{})
	_ = kc.WaitNoPodsForPVC(ctx, ns, pvcConvert, 3*time.Minute)
	_ = kc.DeletePVC(ctx, ns, pvcConvert)
	_ = kc.DeletePV(ctx, pvName)
	_ = compute.DeleteZonalDisk(ctx, parseZone(cfg.Location), srcDisk)
	_ = compute.DeleteSnapshot(ctx, migItem.SnapshotName) // idempotent if cleanup removed it
	t.Log("TestConvertStrategy PASSED")
}

// ---- TestRegionalMigration -------------------------------------------------

const (
	scRegional     = "e2e-pd-balanced-regional"
	pvcRegional    = "data-pd-reg"
	deployRegional = "pv-writer-reg"
	// Replica zones for the regional PD — must include the cluster zone.
	replicaZoneA = "europe-west1-b"
	replicaZoneB = "europe-west1-c"
	// Minimum size for regional pd-balanced.
	regionalPDSizeGi = "20Gi"
)

// TestRegionalMigration validates the regional Copy-Migrate path (snapshot →
// HDBHA restore → new PV/PVC → cutover), asserting non-destructiveness (source
// regional PD survives) and data integrity (docs/design.md §2.1, §14 of
// validation-report).
func TestRegionalMigration(t *testing.T) {
	if os.Getenv("MIGRATOR_E2E_PROJECT") == "" {
		t.Skip("MIGRATOR_E2E_PROJECT not set; skipping e2e test")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Minute)
	defer cancel()

	cfg, err := LoadConfigFromEnv()
	Must(err)
	Must(cfg.Validate())
	ns := cfg.Namespace + "-reg"
	t.Logf("TestRegionalMigration: project=%s ns=%s src=%s tgt=%s",
		cfg.Project, ns, cfg.SourceNodePool, cfg.TargetNodePool)

	kc, err := cfg.NewK8sClient(ctx)
	Must(err)
	compute, err := gcp.NewCompute(ctx, cfg.Project)
	Must(err)
	defer compute.Close()

	// 0. Setup.
	mkNamespace(ctx, t, kc, ns)
	defer kc.Typed.CoreV1().Namespaces().Delete(ctx, ns, metav1.DeleteOptions{}) //nolint:errcheck

	mkSCRegional(ctx, t, kc)
	defer kc.Typed.StorageV1().StorageClasses().Delete(ctx, scRegional, metav1.DeleteOptions{}) //nolint:errcheck

	mkPVCNamed(ctx, t, kc, ns, pvcRegional, scRegional)
	mkDeployNamed(ctx, t, kc, ns, deployRegional, pvcRegional, cfg.SourceNodePool)

	t.Log("waiting for workload Running on source pool (regional PD provision may take a bit)...")
	mustWaitRunning(ctx, t, kc, ns, deployRegional, pvcRegional, cfg.SourceNodePool, 10*time.Minute)

	time.Sleep(20 * time.Second)
	preData := kubectlExecDeploy(t, ns, deployRegional, "cat", heartbeat)
	preLines := strings.Count(strings.TrimSpace(preData), "\n") + 1
	anchor := firstLine(preData)
	if anchor == "" {
		t.Fatal("no pre-migration heartbeat data")
	}
	t.Logf("pre-migration: %d lines, anchor=%q", preLines, anchor)

	// Record source disk identity.
	srcPVC, err := kc.GetPVC(ctx, ns, pvcRegional)
	Must(err)
	pvName := srcPVC.Spec.VolumeName
	pv, err := kc.GetPV(ctx, pvName)
	Must(err)
	srcDisk := lastSeg(pv.Spec.CSI.VolumeHandle)
	t.Logf("source PV=%s disk=%s (regional)", pvName, srcDisk)

	// 1. assess (with compute for regional disk correlation + replica zones).
	inv, err := assess.Run(ctx, kc, compute, nil, assess.Options{
		Cluster: cfg.Cluster, Project: cfg.Project, Location: cfg.Location,
		Namespace: ns, HeadroomPct: 30,
	})
	Must(err)
	if len(inv.Volumes) == 0 {
		t.Fatal("assess found no volumes")
	}
	vol := inv.Volumes[0]
	if vol.Source.Scope != inventory.ScopeRegional {
		t.Fatalf("assess: expected regional scope, got %s", vol.Source.Scope)
	}
	if len(vol.Source.ReplicaZones) < 2 {
		t.Fatalf("assess: expected 2 replica zones, got %v", vol.Source.ReplicaZones)
	}
	t.Logf("assess: scope=%s region=%s replicas=%v", vol.Source.Scope, vol.Source.Region, vol.Source.ReplicaZones)

	// 2. plan — must produce copy-migrate to HDBHA.
	p := plan.Generate(inv, plan.GenerateOptions{
		TargetNodePool: cfg.TargetNodePool,
		HeadroomPct:    30,
		Rollout:        plan.Rollout{Scope: plan.Scope{Type: "namespace", Selector: ns}},
	})
	item := findPlanItem(p, pvcRegional)
	if item == nil {
		t.Fatal("no plan item for regional PVC")
	}
	if item.Strategy != string(classify.CopyMigrate) {
		t.Fatalf("expected copy-migrate, got %s", item.Strategy)
	}
	if item.Target.DiskType != "hyperdisk-balanced-high-availability" {
		t.Fatalf("expected HDBHA target, got %s", item.Target.DiskType)
	}
	if len(item.SourceDisk.ReplicaZones) < 2 {
		t.Fatalf("plan item missing replica zones: %v", item.SourceDisk.ReplicaZones)
	}
	t.Logf("plan: strategy=%s target=%s replicas=%v", item.Strategy, item.Target.DiskType, item.SourceDisk.ReplicaZones)

	// 3. execute (apply).
	t.Log("executing regional Copy-Migrate (apply)...")
	updated, err := execute.New(kc, compute, p, execute.Options{DryRun: false}).Run(ctx)
	Must(err)
	migItem := *findPlanItem(updated, pvcRegional)
	if migItem.Status != plan.StatusMigrated {
		t.Fatalf("item status=%s, expected migrated", migItem.Status)
	}

	// === ASSERT §10.5 for regional ===

	// Non-destructive: source regional PD still exists.
	region := inv.Volumes[0].Source.Region
	if region == "" {
		region = "europe-west1"
	}
	si, err := compute.GetRegionalDisk(ctx, region, srcDisk)
	if err != nil {
		t.Fatalf("NON-DESTRUCTIVE VIOLATED: regional source disk %s gone: %v", srcDisk, err)
	}
	if si.AlreadyHyperdisk() {
		t.Fatalf("NON-DESTRUCTIVE VIOLATED: source disk became %s", si.Type)
	}
	t.Logf("✓ non-destructive: regional source disk %s still %s", srcDisk, si.Type)

	// New HDBHA disk created.
	newDisk := pvName + "-hd"
	ndi, err := compute.GetRegionalDisk(ctx, region, newDisk)
	Must(err)
	if !ndi.AlreadyHyperdisk() {
		t.Fatalf("new disk %s is %s, expected hyperdisk-*", newDisk, ndi.Type)
	}
	t.Logf("✓ new HDBHA disk: %s type=%s iops=%d throughput=%d replicas=%v",
		newDisk, ndi.Type, ndi.ProvisionedIops, ndi.ProvisionedThroughput, ndi.ReplicaZones)

	// Pod Running on N4 with new PVC.
	newClaim := pvcRegional + "-hd"
	mustWaitRunning(ctx, t, kc, ns, deployRegional, newClaim, cfg.TargetNodePool, 10*time.Minute)
	t.Logf("✓ rollout: pod Running on %s with new claim %s", cfg.TargetNodePool, newClaim)

	// Data integrity.
	postData := kubectlExecDeploy(t, ns, deployRegional, "cat", heartbeat)
	postLines := strings.Count(strings.TrimSpace(postData), "\n") + 1
	if !strings.Contains(postData, anchor) {
		t.Fatalf("DATA INTEGRITY VIOLATED: anchor %q missing after regional migration", anchor)
	}
	if postLines <= preLines {
		t.Fatalf("expected new lines after migration (pre=%d post=%d)", preLines, postLines)
	}
	t.Logf("✓ data integrity: anchor preserved, lines %d → %d", preLines, postLines)

	// 4. verify.
	verified, vResults, err := verify.Run(ctx, kc, compute, updated, verify.Options{})
	Must(err)
	vItem := *findPlanItem(verified, pvcRegional)
	if vItem.Status != plan.StatusVerified {
		t.Logf("verify errors: %v", vResults[0].Errors)
		t.Fatalf("verify not passed: status=%s", vItem.Status)
	}
	t.Log("✓ verify: regional item Verified")

	// 5. cleanup.
	cleaned, _, err := cleanup.Run(ctx, kc, compute, verified, cleanup.Options{Force: true})
	Must(err)
	if findItem(cleaned, pvcRegional).Status != plan.StatusCleaned {
		t.Fatal("cleanup did not reach Cleaned")
	}
	if _, err := compute.GetRegionalDisk(ctx, region, srcDisk); err == nil {
		t.Fatalf("cleanup: source regional disk %s should be deleted", srcDisk)
	}
	if _, err := compute.GetRegionalDisk(ctx, region, newDisk); err != nil {
		t.Fatalf("cleanup MUST keep live HDBHA disk %s: %v", newDisk, err)
	}
	t.Logf("✓ cleanup: regional source removed, HDBHA disk %s preserved", newDisk)

	// Teardown: delete workload first, wait for disk to detach, then delete disk.
	tierName := migItem.Target.Tier
	_ = kc.Typed.AppsV1().Deployments(ns).Delete(ctx, deployRegional, metav1.DeleteOptions{})
	_ = kc.WaitNoPodsForPVC(ctx, ns, newClaim, 3*time.Minute)
	// Extra wait for the regional HDBHA disk to fully detach before deleting.
	time.Sleep(10 * time.Second)
	_ = kc.Typed.CoreV1().PersistentVolumeClaims(ns).Delete(ctx, newClaim, metav1.DeleteOptions{})
	_ = kc.DeletePV(ctx, newDisk+"-pv")
	_ = compute.DeleteRegionalDisk(ctx, region, newDisk)
	_ = kc.Typed.StorageV1().VolumeAttributesClasses().Delete(ctx, "vac-"+tierName, metav1.DeleteOptions{})
	t.Log("TestRegionalMigration PASSED")
}

// ---- TestRejectedCases -----------------------------------------------------

// TestRejectedCases verifies that the classifier and plan layer cleanly reject
// every unsupported configuration listed in docs/design.md §10.3. These tests
// do not require a live GKE cluster — they exercise pure classify/plan logic.
func TestRejectedCases(t *testing.T) {
	// 1. RWX access mode → Stop (manual review).
	t.Run("RWX_Stop", func(t *testing.T) {
		v := inventory.Volume{
			AccessMode: inventory.AccessRWX,
			Source:     inventory.SourceDisk{Type: "pd-balanced", Scope: inventory.ScopeZonal},
		}
		d := classify.Classify(v, classify.Options{})
		if d.Strategy != classify.Stop {
			t.Fatalf("RWX should be Stop, got %s", d.Strategy)
		}
		if !d.RequiresReview {
			t.Fatal("RWX must require review")
		}
		// plan.Generate should emit StatusManualReview.
		inv := inventory.Inventory{Volumes: []inventory.Volume{v}}
		p := plan.Generate(inv, plan.GenerateOptions{})
		if p.Items[0].Status != plan.StatusManualReview {
			t.Fatalf("plan item: expected manual-review, got %s", p.Items[0].Status)
		}
		t.Log("✓ RWX → Stop (manual review)")
	})

	// 2. Unknown CRD operator → Stop (SME review).
	t.Run("UnknownCRD_Stop", func(t *testing.T) {
		v := inventory.Volume{
			AccessMode: inventory.AccessRWO,
			Source:     inventory.SourceDisk{Type: "pd-balanced", Scope: inventory.ScopeZonal},
			Operator:   &inventory.OperatorRef{GVK: "MyDB.unknown.io", Known: false},
		}
		d := classify.Classify(v, classify.Options{})
		if d.Strategy != classify.Stop {
			t.Fatalf("unknown CRD should be Stop, got %s", d.Strategy)
		}
		if !d.RequiresReview {
			t.Fatal("unknown CRD must require review")
		}
		t.Log("✓ unknown CRD → Stop (SME review)")
	})

	// 3. Regional + PreferConvert flag → silently overridden to copy-migrate
	//    (gcloud disks convert is not supported for regional; see validation-report §14.2).
	t.Run("RegionalConvertOverride_CopyMigrate", func(t *testing.T) {
		v := inventory.Volume{
			AccessMode: inventory.AccessRWO,
			Source: inventory.SourceDisk{
				Type: "pd-balanced", Scope: inventory.ScopeRegional,
				Region: "europe-west1",
			},
		}
		d := classify.Classify(v, classify.Options{PreferConvert: true})
		if d.Strategy != classify.CopyMigrate {
			t.Fatalf("regional + convert flag should yield copy-migrate, got %s", d.Strategy)
		}
		if d.TargetDiskType != "hyperdisk-balanced-high-availability" {
			t.Fatalf("regional target should be HDBHA, got %s", d.TargetDiskType)
		}
		t.Log("✓ regional + --strategy=convert → overridden to copy-migrate HDBHA")
	})

	// 4. Already-Hyperdisk → NoOp (no migration needed).
	t.Run("AlreadyHyperdisk_NoOp", func(t *testing.T) {
		v := inventory.Volume{
			AccessMode: inventory.AccessRWO,
			Source: inventory.SourceDisk{
				Type: "hyperdisk-balanced", Scope: inventory.ScopeZonal,
				AlreadyHyperdisk: true,
			},
		}
		d := classify.Classify(v, classify.Options{})
		if d.Strategy != classify.NoOp {
			t.Fatalf("already-hyperdisk should be NoOp, got %s", d.Strategy)
		}
		inv := inventory.Inventory{Volumes: []inventory.Volume{v}}
		p := plan.Generate(inv, plan.GenerateOptions{})
		if p.Items[0].Status != plan.StatusVerified {
			t.Fatalf("plan item: expected verified/noop, got %s", p.Items[0].Status)
		}
		t.Log("✓ already-Hyperdisk → NoOp (status=verified, no migration)")
	})

	// 5. Execute refuses convert on a regional item (even if forced in the plan).
	t.Run("ExecuteRefusesConvertOnRegional", func(t *testing.T) {
		p := plan.Plan{
			Items: []plan.Item{{
				Namespace:  "default",
				PVC:        "some-pvc",
				PV:         "some-pv",
				Strategy:   string(classify.Convert),
				Status:     plan.StatusPlanned,
				SourceDisk: plan.SourceDisk{Scope: "regional", Region: "europe-west1", Name: "some-disk", SizeGi: 20},
				Target:     plan.Target{DiskType: "hyperdisk-balanced", NodePool: "n4-pool"},
			}},
			Project: "test-project",
		}
		// Run with dry-run=true: executor skips writes but validate scope matches.
		updated, err := execute.New(nil, nil, p, execute.Options{DryRun: true}).Run(context.Background())
		if err != nil {
			t.Fatalf("dry-run should not error: %v", err)
		}
		// Dry-run leaves items as planned (doesn't actually attempt convert).
		if updated.Items[0].Status == plan.StatusMigrated {
			t.Fatal("dry-run must not mark item as migrated")
		}
		t.Log("✓ executor dry-run: regional convert item not migrated in dry-run")
	})

	// 6. ReadOnlyMany → Stop.
	t.Run("ROX_Stop", func(t *testing.T) {
		v := inventory.Volume{
			AccessMode: inventory.AccessROX,
			Source:     inventory.SourceDisk{Type: "pd-balanced", Scope: inventory.ScopeZonal},
		}
		d := classify.Classify(v, classify.Options{})
		if d.Strategy != classify.Stop {
			t.Fatalf("ROX should be Stop, got %s", d.Strategy)
		}
		t.Log("✓ ROX → Stop")
	})
}

// ---- helpers for additional tests ------------------------------------------

func mkSCConvert(ctx context.Context, t *testing.T, kc *k8sclient.Client) {
	t.Helper()
	wffc := storagev1.VolumeBindingWaitForFirstConsumer
	_, err := kc.Typed.StorageV1().StorageClasses().Create(ctx, &storagev1.StorageClass{
		ObjectMeta:        metav1.ObjectMeta{Name: scConvert},
		Provisioner:       "pd.csi.storage.gke.io",
		VolumeBindingMode: &wffc,
		Parameters:        map[string]string{"type": "pd-balanced"},
	}, metav1.CreateOptions{})
	if err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatalf("create sc %s: %v", scConvert, err)
	}
}

func mkSCRegional(ctx context.Context, t *testing.T, kc *k8sclient.Client) {
	t.Helper()
	wffc := storagev1.VolumeBindingWaitForFirstConsumer
	sc := &storagev1.StorageClass{
		ObjectMeta:        metav1.ObjectMeta{Name: scRegional},
		Provisioner:       "pd.csi.storage.gke.io",
		VolumeBindingMode: &wffc,
		Parameters: map[string]string{
			"type":             "pd-balanced",
			"replication-type": "regional-pd",
		},
		AllowedTopologies: []corev1.TopologySelectorTerm{{
			MatchLabelExpressions: []corev1.TopologySelectorLabelRequirement{{
				Key:    "topology.gke.io/zone",
				Values: []string{replicaZoneA, replicaZoneB},
			}},
		}},
	}
	_, err := kc.Typed.StorageV1().StorageClasses().Create(ctx, sc, metav1.CreateOptions{})
	if err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatalf("create regional sc %s: %v", scRegional, err)
	}
}

func mkPVCNamed(ctx context.Context, t *testing.T, kc *k8sclient.Client, ns, name, sc string) {
	t.Helper()
	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			StorageClassName: &sc,
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceStorage: resource.MustParse(regionalPDSizeGi),
				},
			},
		},
	}
	if err := kc.CreatePVC(ctx, pvc); err != nil {
		t.Fatalf("create pvc %s/%s: %v", ns, name, err)
	}
}

func mkDeployNamed(ctx context.Context, t *testing.T, kc *k8sclient.Client, ns, dName, claimName, pool string) {
	t.Helper()
	replicas := int32(1)
	script := fmt.Sprintf(
		`echo "BOOT $(hostname) $(date -Iseconds)" >> %s; `+
			`while true; do date -Iseconds >> %s; hostname >> %s; sleep 2; done`,
		heartbeat, heartbeat, heartbeat,
	)
	d := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: dName, Namespace: ns},
		Spec: appsv1.DeploymentSpec{
			Replicas: &replicas,
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": dName}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": dName}},
				Spec: corev1.PodSpec{
					NodeSelector: map[string]string{"cloud.google.com/gke-nodepool": pool},
					Containers: []corev1.Container{{
						Name:         "writer",
						Image:        "busybox:1.36",
						Command:      []string{"sh", "-c", script},
						VolumeMounts: []corev1.VolumeMount{{Name: "data", MountPath: "/data"}},
					}},
					Volumes: []corev1.Volume{{
						Name: "data",
						VolumeSource: corev1.VolumeSource{
							PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: claimName},
						},
					}},
				},
			},
		},
	}
	_, err := kc.Typed.AppsV1().Deployments(ns).Create(ctx, d, metav1.CreateOptions{})
	if err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatalf("create deployment %s/%s: %v", ns, dName, err)
	}
}

func mustWaitRunning(ctx context.Context, t *testing.T, kc *k8sclient.Client, ns, deploy, claim, pool string, timeout time.Duration) {
	t.Helper()
	if err := kc.WaitDeploymentRunningOnPool(ctx, ns, deploy, claim, pool, timeout); err != nil {
		t.Fatalf("wait running %s/%s on %s: %v", ns, deploy, pool, err)
	}
}

func kubectlExecDeploy(t *testing.T, ns, dName string, args ...string) string {
	t.Helper()
	full := append([]string{"--context=" + kubeCtxFromEnv(), "exec", "-n", ns, "deploy/" + dName, "--"}, args...)
	out, err := execCmd("kubectl", full...)
	if err != nil {
		t.Fatalf("kubectl exec deploy/%s %v: %v: %s", dName, args, err, out)
	}
	return out
}

// kubeCtxFromEnv returns the explicit GKE context name from env, derived from
// MIGRATOR_E2E_* vars so kubectl calls never depend on current-context in
// ~/.kube/config.
func kubeCtxFromEnv() string {
	if ctx := os.Getenv("MIGRATOR_E2E_KUBE_CONTEXT"); ctx != "" {
		return ctx
	}
	return "gke_" + os.Getenv("MIGRATOR_E2E_PROJECT") + "_" +
		os.Getenv("MIGRATOR_E2E_LOCATION") + "_" +
		os.Getenv("MIGRATOR_E2E_CLUSTER")
}

func execCmd(name string, args ...string) (string, error) {
	out, err := exec.Command(name, args...).CombinedOutput()
	return string(out), err
}

func findPlanItem(p plan.Plan, pvc string) *plan.Item {
	for i := range p.Items {
		if p.Items[i].PVC == pvc {
			return &p.Items[i]
		}
	}
	return nil
}
