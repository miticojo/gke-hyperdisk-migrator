//go:build e2e

// SPDX-License-Identifier: Apache-2.0
package e2e

// TestConfigSyncSuspend validates the GitOps suspend flow against a real GKE
// cluster running Config Sync (docs/design.md §9.2). It is gated on a
// pre-provisioned environment because installing Config Sync + a RootSync + a
// Git repo is out of scope for the test binary; see docs/gitops-e2e.md for the
// one-time setup. Required env:
//
//	MIGRATOR_E2E_CS=1                    enable this test
//	MIGRATOR_E2E_CS_NAMESPACE=cs-demo    namespace of the Config Sync workload
//	MIGRATOR_E2E_CS_DEPLOY=cs-writer     the managed Deployment
//	MIGRATOR_E2E_CS_PVC=data-cs          its PVC (RWO, pd-balanced, on N2)
//
// The flow proven here: pause Config Sync (scale reconciler to 0) → imperative
// Copy-Migrate → commit the new state to Git → resume the reconciler → assert
// Config Sync does NOT revert the cutover (no drift) and data survives.

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/miticojo/gke-hyperdisk-migrator/internal/assess"
	"github.com/miticojo/gke-hyperdisk-migrator/internal/execute"
	"github.com/miticojo/gke-hyperdisk-migrator/internal/gcp"
	"github.com/miticojo/gke-hyperdisk-migrator/internal/gitops"
	"github.com/miticojo/gke-hyperdisk-migrator/internal/plan"
)

func TestConfigSyncSuspend(t *testing.T) {
	if os.Getenv("MIGRATOR_E2E_PROJECT") == "" || os.Getenv("MIGRATOR_E2E_CS") == "" {
		t.Skip("MIGRATOR_E2E_CS not set; skipping Config Sync suspend e2e")
	}
	csNS := envOr("MIGRATOR_E2E_CS_NAMESPACE", "cs-demo")
	csDeploy := envOr("MIGRATOR_E2E_CS_DEPLOY", "cs-writer")
	csPVC := envOr("MIGRATOR_E2E_CS_PVC", "data-cs")

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Minute)
	defer cancel()

	cfg, err := LoadConfigFromEnv()
	Must(err)
	Must(cfg.Validate())
	kc, err := cfg.NewK8sClient(ctx)
	Must(err)
	compute, err := gcp.NewCompute(ctx, cfg.Project)
	Must(err)
	defer compute.Close()

	mustWaitRunning(ctx, t, kc, csNS, csDeploy, csPVC, cfg.SourceNodePool, 8*time.Minute)
	time.Sleep(10 * time.Second)
	preData := kubectlExecDeploy(t, csNS, csDeploy, "cat", heartbeat)
	anchor := firstLine(preData)
	if anchor == "" {
		t.Fatal("no pre-migration data")
	}
	t.Logf("anchor=%q", anchor)

	srcPVC, err := kc.GetPVC(ctx, csNS, csPVC)
	Must(err)
	pv, err := kc.GetPV(ctx, srcPVC.Spec.VolumeName)
	Must(err)
	srcDisk := lastSeg(pv.Spec.CSI.VolumeHandle)

	// assess → must detect Config Sync + repo + path.
	inv, err := assess.Run(ctx, kc, compute, nil, assess.Options{
		Cluster: cfg.Cluster, Project: cfg.Project, Location: cfg.Location,
		Namespace: csNS, HeadroomPct: 30,
	})
	Must(err)
	v := inv.Volumes[0]
	if v.GitOps == nil || v.GitOps.Controller != "configsync" || v.GitOps.Repo == "" {
		t.Fatalf("assess did not detect Config Sync repo: %+v", v.GitOps)
	}
	t.Logf("assess: configsync repo=%s path=%s", v.GitOps.Repo, v.GitOps.Path)

	// plan.
	p := plan.Generate(inv, plan.GenerateOptions{
		TargetNodePool: cfg.TargetNodePool, HeadroomPct: 30, GitOpsMode: "suspend",
		Rollout: plan.Rollout{Scope: plan.Scope{Type: "namespace", Selector: csNS}},
	})

	// suspend → migrate → resume+commit.
	t.Log("pausing Config Sync...")
	Must(gitops.SuspendPause(ctx, kc, p))
	t.Log("executing Copy-Migrate...")
	updated, err := execute.New(kc, compute, p, execute.Options{DryRun: false}).Run(ctx)
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	t.Log("committing final state + resuming Config Sync...")
	Must(gitops.ResumeCommit(ctx, kc, updated))

	// Assert: pod on N4 with the new claim.
	newClaim := csPVC + "-hd"
	mustWaitRunning(ctx, t, kc, csNS, csDeploy, newClaim, cfg.TargetNodePool, 10*time.Minute)
	t.Logf("✓ migrated: pod on %s with claim %s", cfg.TargetNodePool, newClaim)

	// Assert: source disk untouched (non-destructive).
	si, err := compute.GetZonalDisk(ctx, parseZone(cfg.Location), srcDisk)
	Must(err)
	if si.AlreadyHyperdisk() {
		t.Fatalf("NON-DESTRUCTIVE VIOLATED: source disk became %s", si.Type)
	}
	t.Logf("✓ non-destructive: source disk %s still %s", srcDisk, si.Type)

	// === ASSERT NO DRIFT: wait for Config Sync to resync the migrator commit
	// and confirm it does NOT revert the cutover. ===
	t.Log("waiting for Config Sync resync (no-drift check)...")
	deadline := time.Now().Add(5 * time.Minute)
	var claimNow, poolNow string
	for time.Now().Before(deadline) {
		d, derr := kc.GetDeployment(ctx, csNS, csDeploy)
		if derr == nil && len(d.Spec.Template.Spec.Volumes) > 0 &&
			d.Spec.Template.Spec.Volumes[0].PersistentVolumeClaim != nil {
			claimNow = d.Spec.Template.Spec.Volumes[0].PersistentVolumeClaim.ClaimName
			poolNow = d.Spec.Template.Spec.NodeSelector["cloud.google.com/gke-nodepool"]
		}
		// managed=enabled again means the reconciler resumed managing it.
		d2, _ := kc.GetDeployment(ctx, csNS, csDeploy)
		if d2 != nil && d2.Annotations["configmanagement.gke.io/managed"] == "enabled" &&
			claimNow == newClaim {
			break
		}
		time.Sleep(10 * time.Second)
	}
	if claimNow != newClaim {
		t.Fatalf("DRIFT: Config Sync reverted claimName to %q (expected %q)", claimNow, newClaim)
	}
	if poolNow != cfg.TargetNodePool {
		t.Fatalf("DRIFT: Config Sync reverted nodeSelector to %q (expected %q)", poolNow, cfg.TargetNodePool)
	}
	t.Logf("✓ no drift: after resync claim=%s pool=%s (Config Sync did not revert)", claimNow, poolNow)

	// Assert: data integrity.
	postData := kubectlExecDeploy(t, csNS, csDeploy, "cat", heartbeat)
	if !strings.Contains(postData, anchor) {
		t.Fatalf("DATA INTEGRITY VIOLATED: anchor %q missing", anchor)
	}
	t.Log("✓ data integrity: pre-migration anchor preserved")

	// Clean up only the safety snapshot; leave the migrated workload + disks in
	// place for repeat runs (see docs/gitops-e2e.md for full teardown).
	_, newDisk, newPV := execute.TargetNames(findPlanItemPtr(updated, csPVC))
	_ = compute.DeleteSnapshot(ctx, findItem(updated, csPVC).SnapshotName)
	t.Logf("migrated disk=%s pv=%s (left in place; see docs/gitops-e2e.md for teardown)", newDisk, newPV)
	t.Log("TestConfigSyncSuspend PASSED")
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func findPlanItemPtr(p plan.Plan, pvc string) *plan.Item {
	for i := range p.Items {
		if p.Items[i].PVC == pvc {
			return &p.Items[i]
		}
	}
	return nil
}
