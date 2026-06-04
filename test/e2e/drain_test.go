//go:build e2e

// SPDX-License-Identifier: Apache-2.0
package e2e

// TestNodePoolDrain validates the nodepool-drain rollout endgame
// (docs/design.md §2.2): after migrating the workload off the source N2 pool to
// N4, execute cordons and drains every node of the source pool so it can be
// deleted. Requires a dedicated sacrificial N2 pool (MIGRATOR_E2E_DRAIN_POOL)
// so it never disturbs other workloads.

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/miticojo/gke-hyperdisk-migrator/internal/assess"
	"github.com/miticojo/gke-hyperdisk-migrator/internal/execute"
	"github.com/miticojo/gke-hyperdisk-migrator/internal/gcp"
	"github.com/miticojo/gke-hyperdisk-migrator/internal/plan"
)

const (
	scDrain     = "e2e-pd-balanced-drain"
	pvcDrain    = "data-pd-drain"
	deployDrain = "pv-writer-drain"
)

func TestNodePoolDrain(t *testing.T) {
	if os.Getenv("MIGRATOR_E2E_PROJECT") == "" {
		t.Skip("MIGRATOR_E2E_PROJECT not set")
	}
	drainPool := os.Getenv("MIGRATOR_E2E_DRAIN_POOL")
	if drainPool == "" {
		t.Skip("MIGRATOR_E2E_DRAIN_POOL not set; need a dedicated sacrificial N2 pool")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Minute)
	defer cancel()

	cfg, err := LoadConfigFromEnv()
	Must(err)
	Must(cfg.Validate())
	ns := cfg.Namespace + "-drain"

	kc, err := cfg.NewK8sClient(ctx)
	Must(err)
	compute, err := gcp.NewCompute(ctx, cfg.Project)
	Must(err)
	defer compute.Close()

	mkNamespace(ctx, t, kc, ns)
	defer kc.Typed.CoreV1().Namespaces().Delete(ctx, ns, metav1.DeleteOptions{}) //nolint:errcheck

	mkSCNamed(ctx, t, kc, scDrain, "pd-balanced")
	defer kc.Typed.StorageV1().StorageClasses().Delete(ctx, scDrain, metav1.DeleteOptions{}) //nolint:errcheck

	// Deploy the workload pinned to the sacrificial source pool.
	mkPVCNamed(ctx, t, kc, ns, pvcDrain, scDrain)
	mkDeployNamed(ctx, t, kc, ns, deployDrain, pvcDrain, drainPool)
	t.Logf("waiting for workload Running on sacrificial source pool %s...", drainPool)
	mustWaitRunning(ctx, t, kc, ns, deployDrain, pvcDrain, drainPool, 8*time.Minute)
	time.Sleep(10 * time.Second)

	srcPVC, err := kc.GetPVC(ctx, ns, pvcDrain)
	Must(err)
	pvName := srcPVC.Spec.VolumeName

	// assess.
	inv, err := assess.Run(ctx, kc, compute, nil, assess.Options{
		Cluster: cfg.Cluster, Project: cfg.Project, Location: cfg.Location,
		Namespace: ns, HeadroomPct: 30,
	})
	Must(err)
	if len(inv.Volumes) == 0 {
		t.Fatal("assess: no volumes")
	}
	if inv.Volumes[0].NodePool != drainPool {
		t.Fatalf("assess: expected source pool %s, got %s", drainPool, inv.Volumes[0].NodePool)
	}
	t.Logf("assess: source pool=%s", inv.Volumes[0].NodePool)

	// plan with sequencing=nodepool-drain.
	p := plan.Generate(inv, plan.GenerateOptions{
		TargetNodePool: cfg.TargetNodePool,
		HeadroomPct:    30,
		Rollout: plan.Rollout{
			Scope:          plan.Scope{Type: "namespace", Selector: ns},
			Sequencing:     "nodepool-drain",
			DrainNodePools: []string{drainPool},
		},
	})
	item := findPlanItem(p, pvcDrain)
	if item == nil {
		t.Fatal("no plan item for drain PVC")
	}
	if item.SourceNodePool != drainPool {
		t.Fatalf("plan: SourceNodePool=%s, expected %s", item.SourceNodePool, drainPool)
	}
	t.Logf("plan: strategy=%s sequencing=nodepool-drain sourcePool=%s", item.Strategy, item.SourceNodePool)

	// Record the pool's nodes before draining.
	nodesBefore, err := kc.ListNodeNamesByPool(ctx, drainPool)
	Must(err)
	if len(nodesBefore) == 0 {
		t.Fatalf("no nodes found in pool %s", drainPool)
	}
	t.Logf("source pool %s has %d node(s): %v", drainPool, len(nodesBefore), nodesBefore)

	// execute (apply) → migrate then drain source pool.
	t.Log("executing Copy-Migrate + nodepool-drain (apply)...")
	updated, err := execute.New(kc, compute, p, execute.Options{DryRun: false}).Run(ctx)
	Must(err)
	if findItem(updated, pvcDrain).Status != plan.StatusMigrated {
		t.Fatalf("item status=%s, expected migrated", findItem(updated, pvcDrain).Status)
	}

	// === ASSERT: workload migrated to N4 ===
	newClaim := pvcDrain + "-hd"
	mustWaitRunning(ctx, t, kc, ns, deployDrain, newClaim, cfg.TargetNodePool, 10*time.Minute)
	t.Logf("✓ workload migrated to %s", cfg.TargetNodePool)

	// === ASSERT: every node of the source pool is cordoned (unschedulable) ===
	for _, node := range nodesBefore {
		n, err := kc.Typed.CoreV1().Nodes().Get(ctx, node, metav1.GetOptions{})
		if err != nil {
			t.Fatalf("get node %s after drain: %v", node, err)
		}
		if !n.Spec.Unschedulable {
			t.Fatalf("DRAIN FAILED: node %s is not cordoned (Unschedulable=false)", node)
		}
		t.Logf("✓ node %s cordoned (Unschedulable=true)", node)
	}

	// === ASSERT: no non-daemonset workload pods remain on the source pool ===
	for _, node := range nodesBefore {
		pods, err := kc.Typed.CoreV1().Pods("").List(ctx, metav1.ListOptions{
			FieldSelector: "spec.nodeName=" + node,
		})
		Must(err)
		for _, pod := range pods.Items {
			if isDaemonSetPod(pod) || pod.Namespace == "kube-system" {
				continue
			}
			if pod.Namespace == ns {
				t.Fatalf("DRAIN FAILED: workload pod %s/%s still on drained node %s", pod.Namespace, pod.Name, node)
			}
		}
	}
	t.Logf("✓ source pool %s drained: no workload pods remain", drainPool)

	// Teardown: migrated resources (pool deletion is a manual operator step,
	// asserted only that drain prepared it — we delete it here to clean up).
	newDisk := pvName + "-hd"
	tierName := findItem(updated, pvcDrain).Target.Tier
	_ = kc.Typed.AppsV1().Deployments(ns).Delete(ctx, deployDrain, metav1.DeleteOptions{})
	_ = kc.WaitNoPodsForPVC(ctx, ns, newClaim, 3*time.Minute)
	_ = kc.Typed.CoreV1().PersistentVolumeClaims(ns).Delete(ctx, newClaim, metav1.DeleteOptions{})
	_ = kc.DeletePV(ctx, newDisk+"-pv")
	_ = compute.DeleteZonalDisk(ctx, parseZone(cfg.Location), newDisk)
	_ = compute.DeleteSnapshot(ctx, findItem(updated, pvcDrain).SnapshotName)
	if tierName != "" {
		_ = kc.Typed.StorageV1().VolumeAttributesClasses().Delete(ctx, "vac-"+tierName, metav1.DeleteOptions{})
	}
	t.Log("TestNodePoolDrain PASSED")
}

func isDaemonSetPod(pod corev1.Pod) bool {
	for _, o := range pod.OwnerReferences {
		if o.Kind == "DaemonSet" {
			return true
		}
	}
	// GKE-managed pods often carry this; treat node-local infra as daemonset-ish.
	return strings.HasPrefix(pod.Name, "fluentbit") || strings.HasPrefix(pod.Name, "gke-")
}
