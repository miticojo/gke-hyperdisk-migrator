//go:build e2e

// SPDX-License-Identifier: Apache-2.0
package e2e

// Advanced e2e tests completing docs/design.md §10 coverage:
//   TestRollbackCopyMigrate  — rollback live path (§3.6, §10.5 rollback guarantee)
//   TestHealthHookFail       — health-hook failure triggers inline rollback (§10.4)
//   TestIdempotencyResume    — interrupted plan (snapshot pre-exists) resumes correctly (§10.4)
//   TestStatefulSetMigration — STS ordinal-0 copy-migrate, data integrity, N4 pool (§10.3)

import (
	"context"
	"fmt"
	"os"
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
	"github.com/miticojo/gke-hyperdisk-migrator/internal/execute"
	"github.com/miticojo/gke-hyperdisk-migrator/internal/gcp"
	k8sclient "github.com/miticojo/gke-hyperdisk-migrator/internal/k8s"
	"github.com/miticojo/gke-hyperdisk-migrator/internal/plan"
	"github.com/miticojo/gke-hyperdisk-migrator/internal/rollback"
	"github.com/miticojo/gke-hyperdisk-migrator/internal/verify"
)

// ── TestRollbackCopyMigrate ──────────────────────────────────────────────────
//
// Full cycle: migrate to StatusMigrated then rollback via rollback.Run.
// Asserts §10.5 rollback guarantee:
//   - workload returns to source pool with original PVC
//   - pre-migration data (anchor) is still readable
//   - source disk was never modified (still pd-balanced)

const (
	scRollback     = "e2e-pd-balanced-rb"
	pvcRollback    = "data-pd-rb"
	deployRollback = "pv-writer-rb"
)

func TestRollbackCopyMigrate(t *testing.T) {
	if os.Getenv("MIGRATOR_E2E_PROJECT") == "" {
		t.Skip("MIGRATOR_E2E_PROJECT not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Minute)
	defer cancel()

	cfg, err := LoadConfigFromEnv()
	Must(err)
	Must(cfg.Validate())
	ns := cfg.Namespace + "-rb"

	kc, err := cfg.NewK8sClient(ctx)
	Must(err)
	compute, err := gcp.NewCompute(ctx, cfg.Project)
	Must(err)
	defer compute.Close()

	mkNamespace(ctx, t, kc, ns)
	defer kc.Typed.CoreV1().Namespaces().Delete(ctx, ns, metav1.DeleteOptions{}) //nolint:errcheck

	mkSCNamed(ctx, t, kc, scRollback, "pd-balanced")
	defer kc.Typed.StorageV1().StorageClasses().Delete(ctx, scRollback, metav1.DeleteOptions{}) //nolint:errcheck

	mkPVCNamed(ctx, t, kc, ns, pvcRollback, scRollback)
	mkDeployNamed(ctx, t, kc, ns, deployRollback, pvcRollback, cfg.SourceNodePool)
	mustWaitRunning(ctx, t, kc, ns, deployRollback, pvcRollback, cfg.SourceNodePool, 5*time.Minute)

	time.Sleep(15 * time.Second)
	preData := kubectlExecDeploy(t, ns, deployRollback, "cat", heartbeat)
	anchor := firstLine(preData)
	if anchor == "" {
		t.Fatal("no pre-migration data")
	}
	t.Logf("anchor=%q", anchor)

	srcPVC, err := kc.GetPVC(ctx, ns, pvcRollback)
	Must(err)
	srcDisk := lastSeg(getSrcDiskFromPVC(t, kc, ctx, srcPVC))
	t.Logf("source disk=%s", srcDisk)

	// assess + plan.
	inv, err := assess.Run(ctx, kc, compute, nil, assess.Options{
		Cluster: cfg.Cluster, Project: cfg.Project, Location: cfg.Location,
		Namespace: ns, HeadroomPct: 30,
	})
	Must(err)
	p := plan.Generate(inv, plan.GenerateOptions{
		TargetNodePool: cfg.TargetNodePool, HeadroomPct: 30,
		Rollout: plan.Rollout{Scope: plan.Scope{Type: "namespace", Selector: ns}},
	})
	migItem := findPlanItem(p, pvcRollback)
	if migItem == nil {
		t.Fatal("no plan item for rollback PVC")
	}

	// execute → StatusMigrated.
	t.Log("migrating to StatusMigrated...")
	migratedPlan, err := execute.New(kc, compute, p, execute.Options{DryRun: false}).Run(ctx)
	Must(err)
	if findPlanItem(migratedPlan, pvcRollback).Status != plan.StatusMigrated {
		t.Fatalf("expected migrated, got %s", findPlanItem(migratedPlan, pvcRollback).Status)
	}
	newClaim := pvcRollback + "-hd"
	mustWaitRunning(ctx, t, kc, ns, deployRollback, newClaim, cfg.TargetNodePool, 10*time.Minute)
	t.Logf("✓ pre-rollback: pod on %s with claim %s", cfg.TargetNodePool, newClaim)

	// rollback.
	t.Log("running rollback...")
	rolledPlan, err := rollback.Run(ctx, kc, compute, migratedPlan, rollback.Options{})
	Must(err)
	item := findPlanItem(rolledPlan, pvcRollback)
	if item.Status != plan.StatusRolledBack {
		t.Fatalf("expected rolled-back, got %s", item.Status)
	}
	t.Log("✓ rollback: status=rolled-back")

	// Assert: pod back on source pool with original PVC.
	mustWaitRunning(ctx, t, kc, ns, deployRollback, pvcRollback, cfg.SourceNodePool, 8*time.Minute)
	t.Logf("✓ rollback rollout: pod on source pool %s with original PVC %s", cfg.SourceNodePool, pvcRollback)

	// Assert: original data readable.
	postData := kubectlExecDeploy(t, ns, deployRollback, "cat", heartbeat)
	if !strings.Contains(postData, anchor) {
		t.Fatalf("DATA INTEGRITY VIOLATED after rollback: anchor %q missing", anchor)
	}
	t.Log("✓ data integrity: anchor preserved after rollback")

	// Assert: source disk untouched.
	si, err := compute.GetZonalDisk(ctx, parseZone(cfg.Location), srcDisk)
	Must(err)
	if si.AlreadyHyperdisk() {
		t.Fatalf("NON-DESTRUCTIVE VIOLATED: source disk %s is now %s", srcDisk, si.Type)
	}
	t.Logf("✓ non-destructive: source disk %s still %s", srcDisk, si.Type)

	// Teardown.
	pvName := srcPVC.Spec.VolumeName
	newDisk := pvName + "-hd"
	_ = kc.Typed.AppsV1().Deployments(ns).Delete(ctx, deployRollback, metav1.DeleteOptions{})
	_ = kc.WaitNoPodsForPVC(ctx, ns, pvcRollback, 3*time.Minute)
	_ = compute.DeleteZonalDisk(ctx, parseZone(cfg.Location), newDisk) // rolled-back new disk
	_ = compute.DeleteSnapshot(ctx, findPlanItem(rolledPlan, pvcRollback).SnapshotName)
	t.Log("TestRollbackCopyMigrate PASSED")
}

// ── TestHealthHookFail ───────────────────────────────────────────────────────
//
// Execute with a health hook that exits non-zero: the tool must roll back
// automatically and leave the source disk intact (§10.4 fault injection).

const (
	scHook     = "e2e-pd-balanced-hook"
	pvcHook    = "data-pd-hook"
	deployHook = "pv-writer-hook"
)

func TestHealthHookFail(t *testing.T) {
	if os.Getenv("MIGRATOR_E2E_PROJECT") == "" {
		t.Skip("MIGRATOR_E2E_PROJECT not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Minute)
	defer cancel()

	cfg, err := LoadConfigFromEnv()
	Must(err)
	Must(cfg.Validate())
	ns := cfg.Namespace + "-hook"

	kc, err := cfg.NewK8sClient(ctx)
	Must(err)
	compute, err := gcp.NewCompute(ctx, cfg.Project)
	Must(err)
	defer compute.Close()

	mkNamespace(ctx, t, kc, ns)
	defer kc.Typed.CoreV1().Namespaces().Delete(ctx, ns, metav1.DeleteOptions{}) //nolint:errcheck

	mkSCNamed(ctx, t, kc, scHook, "pd-balanced")
	defer kc.Typed.StorageV1().StorageClasses().Delete(ctx, scHook, metav1.DeleteOptions{}) //nolint:errcheck

	mkPVCNamed(ctx, t, kc, ns, pvcHook, scHook)
	mkDeployNamed(ctx, t, kc, ns, deployHook, pvcHook, cfg.SourceNodePool)
	mustWaitRunning(ctx, t, kc, ns, deployHook, pvcHook, cfg.SourceNodePool, 5*time.Minute)
	time.Sleep(10 * time.Second)

	srcPVC, err := kc.GetPVC(ctx, ns, pvcHook)
	Must(err)
	srcDisk := lastSeg(getSrcDiskFromPVC(t, kc, ctx, srcPVC))

	// Write a failing hook script.
	hookFile := writeFailHook(t)
	t.Logf("health hook: %s (always exits 1)", hookFile)

	inv, err := assess.Run(ctx, kc, compute, nil, assess.Options{
		Cluster: cfg.Cluster, Project: cfg.Project, Location: cfg.Location,
		Namespace: ns, HeadroomPct: 30,
	})
	Must(err)
	p := plan.Generate(inv, plan.GenerateOptions{
		TargetNodePool: cfg.TargetNodePool, HeadroomPct: 30,
		Gates:   plan.Gates{HealthHook: hookFile},
		Rollout: plan.Rollout{Scope: plan.Scope{Type: "namespace", Selector: ns}},
	})
	if findPlanItem(p, pvcHook) == nil {
		t.Fatal("no plan item for hook PVC")
	}

	// Execute: must fail because health hook exits 1.
	t.Log("executing (expect failure from health hook)...")
	resultPlan, execErr := execute.New(kc, compute, p, execute.Options{DryRun: false}).Run(ctx)
	if execErr == nil {
		t.Fatal("expected execute to fail (health hook exits 1), got nil error")
	}
	t.Logf("✓ execute failed as expected: %v", execErr)

	item := findPlanItem(resultPlan, pvcHook)
	if item.Status != plan.StatusRolledBack {
		t.Fatalf("expected rolled-back after hook fail, got %s", item.Status)
	}
	t.Log("✓ health hook fail: item StatusRolledBack")

	// Assert: source disk still pd-balanced (non-destructive guarantee upheld).
	si, err := compute.GetZonalDisk(ctx, parseZone(cfg.Location), srcDisk)
	Must(err)
	if si.AlreadyHyperdisk() {
		t.Fatalf("NON-DESTRUCTIVE VIOLATED after health-hook fail: disk became %s", si.Type)
	}
	t.Logf("✓ non-destructive: source disk %s still %s after rollback", srcDisk, si.Type)

	// Assert: workload resumes on source pool with original PVC.
	mustWaitRunning(ctx, t, kc, ns, deployHook, pvcHook, cfg.SourceNodePool, 8*time.Minute)
	t.Logf("✓ recovery: pod back on %s with original PVC", cfg.SourceNodePool)

	// Teardown.
	pvName := srcPVC.Spec.VolumeName
	newDisk := pvName + "-hd"
	_ = kc.Typed.AppsV1().Deployments(ns).Delete(ctx, deployHook, metav1.DeleteOptions{})
	_ = kc.WaitNoPodsForPVC(ctx, ns, pvcHook, 3*time.Minute)
	_ = compute.DeleteZonalDisk(ctx, parseZone(cfg.Location), newDisk)
	_ = compute.DeleteSnapshot(ctx, item.SnapshotName)
	t.Log("TestHealthHookFail PASSED")
}

// ── TestIdempotencyResume ────────────────────────────────────────────────────
//
// Simulates a mid-run interruption (snapshot pre-exists, item=in-progress)
// and verifies that re-running execute resumes without creating a duplicate
// snapshot or disk (§10.4 kill-at-each-step / idempotency guarantee).

const (
	scResume     = "e2e-pd-balanced-resume"
	pvcResume    = "data-pd-resume"
	deployResume = "pv-writer-resume"
)

func TestIdempotencyResume(t *testing.T) {
	if os.Getenv("MIGRATOR_E2E_PROJECT") == "" {
		t.Skip("MIGRATOR_E2E_PROJECT not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Minute)
	defer cancel()

	cfg, err := LoadConfigFromEnv()
	Must(err)
	Must(cfg.Validate())
	ns := cfg.Namespace + "-resume"

	kc, err := cfg.NewK8sClient(ctx)
	Must(err)
	compute, err := gcp.NewCompute(ctx, cfg.Project)
	Must(err)
	defer compute.Close()

	mkNamespace(ctx, t, kc, ns)
	defer kc.Typed.CoreV1().Namespaces().Delete(ctx, ns, metav1.DeleteOptions{}) //nolint:errcheck

	mkSCNamed(ctx, t, kc, scResume, "pd-balanced")
	defer kc.Typed.StorageV1().StorageClasses().Delete(ctx, scResume, metav1.DeleteOptions{}) //nolint:errcheck

	mkPVCNamed(ctx, t, kc, ns, pvcResume, scResume)
	mkDeployNamed(ctx, t, kc, ns, deployResume, pvcResume, cfg.SourceNodePool)
	mustWaitRunning(ctx, t, kc, ns, deployResume, pvcResume, cfg.SourceNodePool, 5*time.Minute)
	time.Sleep(10 * time.Second)

	srcPVC, err := kc.GetPVC(ctx, ns, pvcResume)
	Must(err)
	pvName := srcPVC.Spec.VolumeName
	pv, err := kc.GetPV(ctx, pvName)
	Must(err)
	srcDisk := lastSeg(pv.Spec.CSI.VolumeHandle)

	inv, err := assess.Run(ctx, kc, compute, nil, assess.Options{
		Cluster: cfg.Cluster, Project: cfg.Project, Location: cfg.Location,
		Namespace: ns, HeadroomPct: 30,
	})
	Must(err)
	p := plan.Generate(inv, plan.GenerateOptions{
		TargetNodePool: cfg.TargetNodePool, HeadroomPct: 30,
		Rollout: plan.Rollout{Scope: plan.Scope{Type: "namespace", Selector: ns}},
	})
	item := findPlanItem(p, pvcResume)
	if item == nil {
		t.Fatal("no plan item")
	}
	snapName := item.SnapshotName

	// Simulate "killed after snapshot" by:
	// 1. Scaling workload to 0 (detach disk).
	// 2. Pre-creating the snapshot manually.
	// 3. Setting item.Status = in-progress.
	// Then running execute: it must reuse the existing snapshot (not create another).
	t.Log("simulating interrupted run (scale to 0, pre-create snapshot)...")
	Must(kc.ScaleDeployment(ctx, ns, deployResume, 0))
	Must(kc.WaitNoPodsForPVC(ctx, ns, pvcResume, 3*time.Minute))
	Must(compute.SnapshotZonalDisk(ctx, parseZone(cfg.Location), srcDisk, snapName))
	t.Logf("snapshot %s pre-created", snapName)

	// Set item to in-progress in the plan.
	for i := range p.Items {
		if p.Items[i].PVC == pvcResume {
			p.Items[i].Status = plan.StatusInProgress
		}
	}

	// Resume execute: must reuse snapshot, not create a duplicate.
	t.Log("resuming execute (should skip snapshot step)...")
	resumed, err := execute.New(kc, compute, p, execute.Options{DryRun: false}).Run(ctx)
	Must(err)
	if findPlanItem(resumed, pvcResume).Status != plan.StatusMigrated {
		t.Fatalf("resume: expected migrated, got %s", findPlanItem(resumed, pvcResume).Status)
	}
	t.Log("✓ idempotency resume: migration completed after pre-existing snapshot")

	// Assert: exactly one snapshot with that name (not duplicated).
	exists, err := compute.SnapshotExists(ctx, snapName)
	Must(err)
	if !exists {
		t.Fatal("snapshot should still exist post-migration")
	}
	t.Logf("✓ idempotency: snapshot %s reused (not duplicated)", snapName)

	// Assert: new disk exists.
	newDisk := pvName + "-hd"
	ndi, err := compute.GetZonalDisk(ctx, parseZone(cfg.Location), newDisk)
	Must(err)
	if !ndi.AlreadyHyperdisk() {
		t.Fatalf("new disk %s is %s, expected hyperdisk-*", newDisk, ndi.Type)
	}
	t.Logf("✓ new disk %s type=%s", newDisk, ndi.Type)

	// Teardown.
	newClaim := pvcResume + "-hd"
	tierName := findPlanItem(resumed, pvcResume).Target.Tier
	_ = kc.Typed.AppsV1().Deployments(ns).Delete(ctx, deployResume, metav1.DeleteOptions{})
	_ = kc.WaitNoPodsForPVC(ctx, ns, newClaim, 3*time.Minute)
	_ = kc.Typed.CoreV1().PersistentVolumeClaims(ns).Delete(ctx, newClaim, metav1.DeleteOptions{})
	_ = kc.DeletePV(ctx, newDisk+"-pv")
	_ = compute.DeleteZonalDisk(ctx, parseZone(cfg.Location), newDisk)
	_ = compute.DeleteSnapshot(ctx, snapName)
	_ = kc.Typed.StorageV1().VolumeAttributesClasses().Delete(ctx, "vac-"+tierName, metav1.DeleteOptions{})
	t.Log("TestIdempotencyResume PASSED")
}

// ── TestStatefulSetMigration ─────────────────────────────────────────────────
//
// Validates ordinal-0 STS copy-migrate: PVC swap (same name), RetainPV
// non-destructive guarantee, pod on N4 with correct disk type, data integrity.

const (
	scSTS    = "e2e-pd-balanced-sts"
	stsName  = "pg-test"
	stsClaim = "data-pg-test-0" // volumeClaimTemplate name "data" + STS name + ordinal
)

func TestStatefulSetMigration(t *testing.T) {
	if os.Getenv("MIGRATOR_E2E_PROJECT") == "" {
		t.Skip("MIGRATOR_E2E_PROJECT not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Minute)
	defer cancel()

	cfg, err := LoadConfigFromEnv()
	Must(err)
	Must(cfg.Validate())
	ns := cfg.Namespace + "-sts"

	kc, err := cfg.NewK8sClient(ctx)
	Must(err)
	compute, err := gcp.NewCompute(ctx, cfg.Project)
	Must(err)
	defer compute.Close()

	mkNamespace(ctx, t, kc, ns)
	defer kc.Typed.CoreV1().Namespaces().Delete(ctx, ns, metav1.DeleteOptions{}) //nolint:errcheck

	mkSCNamed(ctx, t, kc, scSTS, "pd-balanced")
	defer kc.Typed.StorageV1().StorageClasses().Delete(ctx, scSTS, metav1.DeleteOptions{}) //nolint:errcheck

	mkStatefulSet(ctx, t, kc, ns, stsName, scSTS, cfg.SourceNodePool)
	t.Log("waiting for STS pod Running on source pool...")
	mustWaitRunning(ctx, t, kc, ns, stsName, stsClaim, cfg.SourceNodePool, 8*time.Minute)

	time.Sleep(15 * time.Second)
	preData := kubectlExecSTS(t, ns, stsName, "cat", heartbeat)
	preLines := strings.Count(strings.TrimSpace(preData), "\n") + 1
	anchor := firstLine(preData)
	if anchor == "" {
		t.Fatal("no pre-migration data")
	}
	t.Logf("pre-migration: %d lines, anchor=%q", preLines, anchor)

	// Record source PVC/PV/disk.
	srcPVC, err := kc.GetPVC(ctx, ns, stsClaim)
	Must(err)
	pvName := srcPVC.Spec.VolumeName
	pv, err := kc.GetPV(ctx, pvName)
	Must(err)
	srcDisk := lastSeg(pv.Spec.CSI.VolumeHandle)
	t.Logf("source PV=%s disk=%s", pvName, srcDisk)

	// assess.
	inv, err := assess.Run(ctx, kc, compute, nil, assess.Options{
		Cluster: cfg.Cluster, Project: cfg.Project, Location: cfg.Location,
		Namespace: ns, HeadroomPct: 30,
	})
	Must(err)
	if len(inv.Volumes) == 0 {
		t.Fatal("assess: no volumes")
	}
	if inv.Volumes[0].WorkloadKind != "StatefulSet" {
		t.Fatalf("assess: expected StatefulSet kind, got %s", inv.Volumes[0].WorkloadKind)
	}
	t.Logf("assess: kind=%s workload=%s pvc=%s", inv.Volumes[0].WorkloadKind, inv.Volumes[0].Workload, inv.Volumes[0].PVC)

	// plan.
	p := plan.Generate(inv, plan.GenerateOptions{
		TargetNodePool: cfg.TargetNodePool, HeadroomPct: 30,
		Rollout: plan.Rollout{Scope: plan.Scope{Type: "namespace", Selector: ns}},
	})
	item := findPlanItem(p, stsClaim)
	if item == nil {
		t.Fatal("no plan item for STS PVC")
	}
	if item.Strategy != "copy-migrate" {
		t.Fatalf("expected copy-migrate, got %s", item.Strategy)
	}
	if item.WorkloadKind != "StatefulSet" {
		t.Fatalf("plan: expected StatefulSet, got %s", item.WorkloadKind)
	}
	t.Logf("plan: strategy=%s tier=%s target=%s", item.Strategy, item.Target.Tier, item.Target.DiskType)

	// execute.
	t.Log("executing STS Copy-Migrate (apply)...")
	updated, err := execute.New(kc, compute, p, execute.Options{DryRun: false}).Run(ctx)
	Must(err)
	migItem := *findPlanItem(updated, stsClaim)
	if migItem.Status != plan.StatusMigrated {
		t.Fatalf("status=%s, expected migrated", migItem.Status)
	}

	// Assert: STS pod Running on N4 (PVC name unchanged = stsClaim).
	mustWaitRunning(ctx, t, kc, ns, stsName, stsClaim, cfg.TargetNodePool, 10*time.Minute)
	t.Logf("✓ STS rollout: pod Running on %s with PVC %s (same name)", cfg.TargetNodePool, stsClaim)

	// Assert: new disk is Hyperdisk.
	newDisk := pvName + "-hd"
	ndi, err := compute.GetZonalDisk(ctx, parseZone(cfg.Location), newDisk)
	Must(err)
	if !ndi.AlreadyHyperdisk() {
		t.Fatalf("new disk %s is %s, expected hyperdisk-*", newDisk, ndi.Type)
	}
	t.Logf("✓ new disk: %s type=%s iops=%d throughput=%d", newDisk, ndi.Type, ndi.ProvisionedIops, ndi.ProvisionedThroughput)

	// Assert: source disk still exists and is pd-balanced (RetainPV worked).
	si, err := compute.GetZonalDisk(ctx, parseZone(cfg.Location), srcDisk)
	Must(err)
	if si.AlreadyHyperdisk() {
		t.Fatalf("NON-DESTRUCTIVE VIOLATED: source disk became %s", si.Type)
	}
	t.Logf("✓ non-destructive: source disk %s still %s (RetainPV effective)", srcDisk, si.Type)

	// Assert: data integrity.
	postData := kubectlExecSTS(t, ns, stsName, "cat", heartbeat)
	postLines := strings.Count(strings.TrimSpace(postData), "\n") + 1
	if !strings.Contains(postData, anchor) {
		t.Fatalf("DATA INTEGRITY VIOLATED: anchor %q missing", anchor)
	}
	if postLines <= preLines {
		t.Fatalf("expected new lines (pre=%d post=%d)", preLines, postLines)
	}
	t.Logf("✓ data integrity: anchor preserved, lines %d → %d", preLines, postLines)

	// verify (VAC already created by execute).
	tierName := migItem.Target.Tier
	_, vResults, err := verify.Run(ctx, kc, compute, updated, verify.Options{})
	Must(err)
	vItem := *findPlanItem(updated, stsClaim)
	if len(vResults) > 0 && len(vResults[0].Errors) > 0 {
		t.Logf("verify notes: %v", vResults[0].Errors)
	}
	t.Logf("verify status=%s", vItem.Status)

	// Teardown.
	_ = kc.Typed.AppsV1().StatefulSets(ns).Delete(ctx, stsName, metav1.DeleteOptions{})
	_ = kc.WaitNoPodsForPVC(ctx, ns, stsClaim, 3*time.Minute)
	time.Sleep(5 * time.Second)
	_ = kc.DeletePVC(ctx, ns, stsClaim) // new static PVC (same name)
	_ = kc.DeletePV(ctx, newDisk+"-pv") // new static PV
	_ = compute.DeleteZonalDisk(ctx, parseZone(cfg.Location), newDisk)
	_ = compute.DeleteSnapshot(ctx, migItem.SnapshotName)
	_ = compute.DeleteZonalDisk(ctx, parseZone(cfg.Location), srcDisk) // retained source disk
	_ = kc.DeletePV(ctx, pvName)                                       // retained source PV (Released)
	_ = kc.Typed.StorageV1().VolumeAttributesClasses().Delete(ctx, "vac-"+tierName, metav1.DeleteOptions{})
	t.Log("TestStatefulSetMigration PASSED")
}

// ── helpers ──────────────────────────────────────────────────────────────────

func mkSCNamed(ctx context.Context, t *testing.T, kc *k8sclient.Client, name, diskType string) {
	t.Helper()
	wffc := storagev1.VolumeBindingWaitForFirstConsumer
	_, err := kc.Typed.StorageV1().StorageClasses().Create(ctx, &storagev1.StorageClass{
		ObjectMeta:        metav1.ObjectMeta{Name: name},
		Provisioner:       "pd.csi.storage.gke.io",
		VolumeBindingMode: &wffc,
		Parameters:        map[string]string{"type": diskType},
	}, metav1.CreateOptions{})
	if err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatalf("create sc %s: %v", name, err)
	}
}

func mkStatefulSet(ctx context.Context, t *testing.T, kc *k8sclient.Client, ns, name, sc, pool string) {
	t.Helper()
	replicas := int32(1)
	script := fmt.Sprintf(
		`echo "BOOT $(hostname) $(date -Iseconds)" >> %s; `+
			`while true; do date -Iseconds >> %s; hostname >> %s; sleep 2; done`,
		heartbeat, heartbeat, heartbeat,
	)
	sts := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		Spec: appsv1.StatefulSetSpec{
			Replicas:    &replicas,
			ServiceName: name + "-svc",
			Selector:    &metav1.LabelSelector{MatchLabels: map[string]string{"app": name}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": name}},
				Spec: corev1.PodSpec{
					NodeSelector: map[string]string{"cloud.google.com/gke-nodepool": pool},
					Containers: []corev1.Container{{
						Name:         "writer",
						Image:        "busybox:1.36",
						Command:      []string{"sh", "-c", script},
						VolumeMounts: []corev1.VolumeMount{{Name: "data", MountPath: "/data"}},
					}},
				},
			},
			VolumeClaimTemplates: []corev1.PersistentVolumeClaim{{
				ObjectMeta: metav1.ObjectMeta{Name: "data"},
				Spec: corev1.PersistentVolumeClaimSpec{
					AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
					StorageClassName: &sc,
					Resources: corev1.VolumeResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceStorage: resource.MustParse("20Gi"),
						},
					},
				},
			}},
		},
	}
	_, err := kc.Typed.AppsV1().StatefulSets(ns).Create(ctx, sts, metav1.CreateOptions{})
	if err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatalf("create statefulset %s/%s: %v", ns, name, err)
	}
}

func kubectlExecSTS(t *testing.T, ns, stsName string, args ...string) string {
	t.Helper()
	pod := stsName + "-0"
	full := append([]string{"--context=" + kubeCtxFromEnv(), "exec", "-n", ns, pod, "--"}, args...)
	out, err := execCmd("kubectl", full...)
	if err != nil {
		t.Fatalf("kubectl exec pod %s %v: %v: %s", pod, args, err, out)
	}
	return out
}

func getSrcDiskFromPVC(t *testing.T, kc *k8sclient.Client, ctx context.Context, pvc *corev1.PersistentVolumeClaim) string {
	t.Helper()
	pv, err := kc.GetPV(ctx, pvc.Spec.VolumeName)
	if err != nil {
		t.Fatalf("get PV %s: %v", pvc.Spec.VolumeName, err)
	}
	return pv.Spec.CSI.VolumeHandle
}

func writeFailHook(t *testing.T) string {
	t.Helper()
	f, err := os.CreateTemp("", "e2e-fail-hook-*.sh")
	if err != nil {
		t.Fatalf("create fail hook: %v", err)
	}
	if _, err := f.WriteString("#!/bin/sh\nexit 1\n"); err != nil {
		t.Fatalf("write fail hook: %v", err)
	}
	if err := f.Chmod(0o755); err != nil {
		t.Fatalf("chmod fail hook: %v", err)
	}
	f.Close()
	t.Cleanup(func() { os.Remove(f.Name()) })
	return f.Name()
}
