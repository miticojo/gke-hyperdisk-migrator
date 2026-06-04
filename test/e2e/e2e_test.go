//go:build e2e

// SPDX-License-Identifier: Apache-2.0
package e2e

import (
	"context"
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
	"github.com/miticojo/gke-hyperdisk-migrator/internal/cleanup"
	"github.com/miticojo/gke-hyperdisk-migrator/internal/execute"
	"github.com/miticojo/gke-hyperdisk-migrator/internal/gcp"
	"github.com/miticojo/gke-hyperdisk-migrator/internal/k8s"
	"github.com/miticojo/gke-hyperdisk-migrator/internal/plan"
	"github.com/miticojo/gke-hyperdisk-migrator/internal/verify"
)

const (
	scName     = "e2e-pd-balanced"
	pvcName    = "data-pd"
	deployName = "pv-writer"
	heartbeat  = "/data/heartbeat.log"
)

// TestFullMigration runs the complete zonal Copy-Migrate cycle on a real GKE
// cluster and asserts the five guarantees of docs/design.md §10.5:
// non-destructiveness, data integrity, idempotency, performance applied, and a
// correct rollout (pod lands on the N4 pool). It then runs cleanup and asserts
// the source disk is removed while the migrated volume stays live.
func TestFullMigration(t *testing.T) {
	if os.Getenv("MIGRATOR_E2E_PROJECT") == "" {
		t.Skip("MIGRATOR_E2E_PROJECT not set; skipping e2e test")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Minute)
	defer cancel()

	cfg, err := LoadConfigFromEnv()
	Must(err)
	Must(cfg.Validate())
	t.Logf("project=%s cluster=%s location=%s src=%s tgt=%s ns=%s",
		cfg.Project, cfg.Cluster, cfg.Location, cfg.SourceNodePool, cfg.TargetNodePool, cfg.Namespace)

	kc, err := cfg.NewK8sClient(ctx)
	Must(err)
	compute, err := gcp.NewCompute(ctx, cfg.Project)
	Must(err)
	defer compute.Close()

	// --- 0. Setup: namespace, StorageClass, PVC, heartbeat Deployment on N2. ---
	mkNamespace(ctx, t, kc, cfg.Namespace)
	defer kc.Typed.CoreV1().Namespaces().Delete(ctx, cfg.Namespace, metav1.DeleteOptions{})

	mkStorageClass(ctx, t, kc)
	defer kc.Typed.StorageV1().StorageClasses().Delete(ctx, scName, metav1.DeleteOptions{})

	mkPVC(ctx, t, kc, cfg.Namespace)
	mkDeployment(ctx, t, kc, cfg.Namespace, cfg.SourceNodePool)

	t.Log("waiting for workload Running on source pool...")
	waitRunning(ctx, t, kc, cfg.Namespace, pvcName, cfg.SourceNodePool, 5*time.Minute)

	// Let the writer accumulate a few lines, then snapshot the pre-migration
	// data (first boot marker line is our integrity anchor).
	time.Sleep(15 * time.Second)
	preData := kubectlExec(t, cfg.Namespace, "cat", heartbeat)
	preLines := strings.Count(strings.TrimSpace(preData), "\n") + 1
	anchor := firstLine(preData)
	if anchor == "" {
		t.Fatal("no pre-migration heartbeat data captured")
	}
	t.Logf("pre-migration: %d lines, anchor=%q", preLines, anchor)

	// Record the source disk identity for the non-destructive assertion.
	srcPV, err := kc.GetPVC(ctx, cfg.Namespace, pvcName)
	Must(err)
	pvName := srcPV.Spec.VolumeName
	pv, err := kc.GetPV(ctx, pvName)
	Must(err)
	srcDisk := lastSeg(pv.Spec.CSI.VolumeHandle)
	t.Logf("source PV=%s disk=%s", pvName, srcDisk)

	// --- 1. assess (read-only). ---
	inv, err := assess.Run(ctx, kc, compute, nil, assess.Options{
		Cluster: cfg.Cluster, Project: cfg.Project, Location: cfg.Location,
		Namespace: cfg.Namespace, HeadroomPct: 30,
	})
	Must(err)
	if len(inv.Volumes) == 0 {
		t.Fatal("assess found no volumes")
	}
	t.Logf("assess: %d volume(s), source type=%s scope=%s",
		len(inv.Volumes), inv.Volumes[0].Source.Type, inv.Volumes[0].Source.Scope)

	// --- 2. plan. ---
	p := plan.Generate(inv, plan.GenerateOptions{
		TargetNodePool: cfg.TargetNodePool,
		HeadroomPct:    30,
		Rollout:        plan.Rollout{Scope: plan.Scope{Type: "namespace", Selector: cfg.Namespace}},
	})
	var item *plan.Item
	for i := range p.Items {
		if p.Items[i].PVC == pvcName {
			item = &p.Items[i]
		}
	}
	if item == nil {
		t.Fatal("plan has no item for test PVC")
	}
	t.Logf("plan: strategy=%s target=%s tier=%s snapshot=%s",
		item.Strategy, item.Target.DiskType, item.Target.Tier, item.SnapshotName)
	if item.Strategy != "copy-migrate" {
		t.Fatalf("expected copy-migrate, got %s", item.Strategy)
	}

	// --- 3. execute (apply). ---
	t.Log("executing Copy-Migrate (apply)...")
	updated, err := execute.New(kc, compute, p, execute.Options{DryRun: false}).Run(ctx)
	Must(err)
	migItem := findItem(updated, pvcName)
	if migItem.Status != plan.StatusMigrated {
		t.Fatalf("item status=%s, expected migrated", migItem.Status)
	}

	// === ASSERT §10.5 ===

	// (a) Non-destructive: the source PD still exists and is pd-balanced.
	si, err := compute.GetZonalDisk(ctx, parseZone(cfg.Location), srcDisk)
	if err != nil {
		t.Fatalf("NON-DESTRUCTIVE VIOLATED: source disk %s gone: %v", srcDisk, err)
	}
	if si.AlreadyHyperdisk() {
		t.Fatalf("NON-DESTRUCTIVE VIOLATED: source disk became %s", si.Type)
	}
	t.Logf("✓ non-destructive: source disk %s still %s", srcDisk, si.Type)

	// (d) Rollout: pod Running on the N4 target pool.
	newClaim := pvcName + "-hd"
	waitRunning(ctx, t, kc, cfg.Namespace, newClaim, cfg.TargetNodePool, 10*time.Minute)
	t.Logf("✓ rollout: pod Running on %s", cfg.TargetNodePool)

	// (d) Performance: the new disk is Hyperdisk with provisioned IOPS.
	newDisk := pvName + "-hd"
	ndi, err := compute.GetZonalDisk(ctx, parseZone(cfg.Location), newDisk)
	Must(err)
	if !ndi.AlreadyHyperdisk() {
		t.Fatalf("new disk %s is %s, expected hyperdisk-*", newDisk, ndi.Type)
	}
	t.Logf("✓ performance: new disk %s type=%s iops=%d throughput=%d",
		newDisk, ndi.Type, ndi.ProvisionedIops, ndi.ProvisionedThroughput)

	// (b) Data integrity: anchor line survives AND new lines were written.
	postData := kubectlExec(t, cfg.Namespace, "cat", heartbeat)
	postLines := strings.Count(strings.TrimSpace(postData), "\n") + 1
	if !strings.Contains(postData, anchor) {
		t.Fatalf("DATA INTEGRITY VIOLATED: anchor %q missing after migration", anchor)
	}
	if postLines <= preLines {
		t.Fatalf("expected new heartbeat lines after migration (pre=%d post=%d)", preLines, postLines)
	}
	t.Logf("✓ data integrity: anchor preserved, lines %d → %d", preLines, postLines)

	// (c) Idempotency: re-running execute is a no-op (already migrated).
	snapBefore, _ := compute.SnapshotExists(ctx, migItem.SnapshotName)
	again, err := execute.New(kc, compute, updated, execute.Options{DryRun: false}).Run(ctx)
	Must(err)
	if findItem(again, pvcName).Status != plan.StatusMigrated {
		t.Fatal("idempotency: status changed on second run")
	}
	snapAfter, _ := compute.SnapshotExists(ctx, migItem.SnapshotName)
	if snapBefore != snapAfter {
		t.Fatal("idempotency: snapshot state changed on second run")
	}
	t.Log("✓ idempotency: second execute is a no-op")

	// --- 4. verify → Verified. ---
	verified, results, err := verify.Run(ctx, kc, compute, again, verify.Options{})
	Must(err)
	vItem := findItem(verified, pvcName)
	if vItem.Status != plan.StatusVerified {
		t.Fatalf("verify did not pass: status=%s errors=%v", vItem.Status, results[0].Errors)
	}
	t.Log("✓ verify: item Verified")

	// --- 5. cleanup (force) → source disk + snapshot gone, new disk alive. ---
	cleaned, _, err := cleanup.Run(ctx, kc, compute, verified, cleanup.Options{Force: true})
	Must(err)
	if findItem(cleaned, pvcName).Status != plan.StatusCleaned {
		t.Fatal("cleanup did not reach Cleaned")
	}
	if _, err := compute.GetZonalDisk(ctx, parseZone(cfg.Location), srcDisk); err == nil {
		t.Fatalf("cleanup: source disk %s should be deleted", srcDisk)
	}
	if _, err := compute.GetZonalDisk(ctx, parseZone(cfg.Location), newDisk); err != nil {
		t.Fatalf("cleanup MUST keep live migrated disk %s: %v", newDisk, err)
	}
	t.Logf("✓ cleanup: source removed, migrated disk %s preserved", newDisk)

	// Final teardown of migrated resources. Delete the workload first and wait
	// for the volume to detach before deleting the disk, otherwise the disk
	// delete races the still-attached pod.
	_ = kc.Typed.AppsV1().Deployments(cfg.Namespace).Delete(ctx, deployName, metav1.DeleteOptions{})
	_ = kc.WaitNoPodsForPVC(ctx, cfg.Namespace, newClaim, 3*time.Minute)
	_ = kc.Typed.CoreV1().PersistentVolumeClaims(cfg.Namespace).Delete(ctx, newClaim, metav1.DeleteOptions{})
	_ = kc.DeletePV(ctx, newDisk+"-pv")
	_ = compute.DeleteZonalDisk(ctx, parseZone(cfg.Location), newDisk)
	_ = kc.Typed.StorageV1().VolumeAttributesClasses().Delete(ctx, "vac-"+migItem.Target.Tier, metav1.DeleteOptions{})
	t.Log("E2E PASSED: zonal Copy-Migrate validated against real GKE")
}

// ---- helpers ----

func mkNamespace(ctx context.Context, t *testing.T, kc *k8s.Client, name string) {
	t.Helper()
	_, err := kc.Typed.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{"e2e": "migrator"}},
	}, metav1.CreateOptions{})
	if err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatalf("create namespace: %v", err)
	}
}

func mkStorageClass(ctx context.Context, t *testing.T, kc *k8s.Client) {
	t.Helper()
	wffc := storagev1.VolumeBindingWaitForFirstConsumer
	_, err := kc.Typed.StorageV1().StorageClasses().Create(ctx, &storagev1.StorageClass{
		ObjectMeta:        metav1.ObjectMeta{Name: scName},
		Provisioner:       "pd.csi.storage.gke.io",
		VolumeBindingMode: &wffc,
		Parameters:        map[string]string{"type": "pd-balanced"},
	}, metav1.CreateOptions{})
	if err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatalf("create storageclass: %v", err)
	}
}

func mkPVC(ctx context.Context, t *testing.T, kc *k8s.Client, ns string) {
	t.Helper()
	sc := scName
	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: pvcName, Namespace: ns},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			StorageClassName: &sc,
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("20Gi")},
			},
		},
	}
	Must(kc.CreatePVC(ctx, pvc))
}

func mkDeployment(ctx context.Context, t *testing.T, kc *k8s.Client, ns, pool string) {
	t.Helper()
	replicas := int32(1)
	script := `echo "BOOT $(hostname) $(date -Iseconds)" >> ` + heartbeat + `; ` +
		`while true; do date -Iseconds >> ` + heartbeat + `; hostname >> ` + heartbeat + `; sleep 2; done`
	d := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: deployName, Namespace: ns},
		Spec: appsv1.DeploymentSpec{
			Replicas: &replicas,
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": deployName}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": deployName}},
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
							PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: pvcName},
						},
					}},
				},
			},
		},
	}
	_, err := kc.Typed.AppsV1().Deployments(ns).Create(ctx, d, metav1.CreateOptions{})
	if err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatalf("create deployment: %v", err)
	}
}

func waitRunning(ctx context.Context, t *testing.T, kc *k8s.Client, ns, claim, pool string, timeout time.Duration) {
	t.Helper()
	if err := kc.WaitDeploymentRunningOnPool(ctx, ns, deployName, claim, pool, timeout); err != nil {
		t.Fatalf("wait running on %s: %v", pool, err)
	}
}

// kubectlExec reads data from the running pod via kubectl exec. The context is
// passed explicitly to avoid ambient ~/.kube/config current-context drift.
func kubectlExec(t *testing.T, ns string, args ...string) string {
	t.Helper()
	ctx := os.Getenv("MIGRATOR_E2E_KUBE_CONTEXT")
	if ctx == "" {
		proj := os.Getenv("MIGRATOR_E2E_PROJECT")
		loc := os.Getenv("MIGRATOR_E2E_LOCATION")
		cluster := os.Getenv("MIGRATOR_E2E_CLUSTER")
		ctx = "gke_" + proj + "_" + loc + "_" + cluster
	}
	full := append([]string{"--context=" + ctx, "exec", "-n", ns, "deploy/" + deployName, "--"}, args...)
	out, err := exec.Command("kubectl", full...).CombinedOutput()
	if err != nil {
		t.Fatalf("kubectl exec %v: %v: %s", args, err, string(out))
	}
	return string(out)
}

func findItem(p plan.Plan, pvc string) plan.Item {
	for _, it := range p.Items {
		if it.PVC == pvc {
			return it
		}
	}
	return plan.Item{}
}

func firstLine(s string) string {
	for _, ln := range strings.Split(s, "\n") {
		if strings.TrimSpace(ln) != "" {
			return strings.TrimSpace(ln)
		}
	}
	return ""
}

func lastSeg(s string) string {
	i := strings.LastIndex(s, "/")
	if i < 0 {
		return s
	}
	return s[i+1:]
}

// parseZone returns the location as-is (zonal locations are zones). For regional
// clusters callers must adapt; the zonal Copy-Migrate e2e uses a zone.
func parseZone(location string) string { return location }
