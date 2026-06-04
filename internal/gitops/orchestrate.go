// SPDX-License-Identifier: Apache-2.0
package gitops

import (
	"context"
	"fmt"
	"time"

	"github.com/miticojo/gke-hyperdisk-migrator/internal/execute"
	"github.com/miticojo/gke-hyperdisk-migrator/internal/k8s"
	"github.com/miticojo/gke-hyperdisk-migrator/internal/plan"
)

const (
	csNamespace         = "config-management-system"
	csReconcilerManager = "reconciler-manager"
	csRootReconciler    = "root-reconciler"
)

// SuspendPause pauses GitOps reconciliation for the migration window so the
// imperative Copy-Migrate is not reverted (docs/design.md §9.2). The pause
// primitive differs per controller:
//
//   - Config Sync: scale the reconciler to zero (reconciler-manager first, since
//     it owns root-reconciler). The live managed:disabled annotation is itself
//     reverted as drift, so reconciler-scaling is the reliable pause.
//   - Flux: set spec.suspend=true on the owning Kustomization — the documented,
//     reconciler-honored pause (it is not treated as drift).
//
// It is a no-op when the plan has no committable GitOps work.
func SuspendPause(ctx context.Context, kc *k8s.Client, p plan.Plan) error {
	if hasConfigSyncWork(p) {
		if err := kc.ScaleDeployment(ctx, csNamespace, csReconcilerManager, 0); err != nil {
			return fmt.Errorf("pause Config Sync reconciler-manager: %w", err)
		}
		if err := kc.ScaleDeployment(ctx, csNamespace, csRootReconciler, 0); err != nil {
			return fmt.Errorf("pause Config Sync root-reconciler: %w", err)
		}
	}

	for _, owner := range fluxOwners(p) {
		ns, name := splitOwner(owner)
		if err := kc.SetFluxSuspend(ctx, ns, name, true); err != nil {
			return fmt.Errorf("suspend Flux kustomization %s: %w", owner, err)
		}
	}

	if hasConfigSyncWork(p) || len(fluxOwners(p)) > 0 {
		// Let in-flight reconcile loops settle before mutating workloads.
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(5 * time.Second):
		}
	}
	return nil
}

// ResumeCommit commits the post-migration state to Git for each migrated GitOps
// item, then restores reconciliation so the controller reconciles against a repo
// that already matches the cluster (no drift, no revert).
func ResumeCommit(ctx context.Context, kc *k8s.Client, p plan.Plan) error {
	for i := range p.Items {
		it := &p.Items[i]
		if !isGitOpsManaged(it) || it.Status != plan.StatusMigrated {
			continue
		}
		claim, _, pv := execute.TargetNames(it)
		vac := "vac-" + it.Target.Tier
		if err := CommitMigratedState(ctx, kc, it, claim, pv, vac); err != nil {
			return fmt.Errorf("commit migrated state for %s/%s: %w", it.Namespace, it.Workload, err)
		}
	}

	if hasConfigSyncWork(p) {
		// The manager re-creates/scales the root-reconciler.
		if err := kc.ScaleDeployment(ctx, csNamespace, csReconcilerManager, 1); err != nil {
			return fmt.Errorf("resume Config Sync reconciler-manager: %w", err)
		}
	}
	for _, owner := range fluxOwners(p) {
		ns, name := splitOwner(owner)
		if err := kc.SetFluxSuspend(ctx, ns, name, false); err != nil {
			return fmt.Errorf("resume Flux kustomization %s: %w", owner, err)
		}
	}
	return nil
}

func hasConfigSyncWork(p plan.Plan) bool {
	for i := range p.Items {
		if isControllerManaged(&p.Items[i], ConfigSync) {
			return true
		}
	}
	return false
}

// fluxOwners returns the distinct Flux Kustomization owners ("ns/name") that
// have committable work in the plan.
func fluxOwners(p plan.Plan) []string {
	seen := map[string]bool{}
	var out []string
	for i := range p.Items {
		it := &p.Items[i]
		if isControllerManaged(it, Flux) && it.GitOps.Owner != "" && !seen[it.GitOps.Owner] {
			seen[it.GitOps.Owner] = true
			out = append(out, it.GitOps.Owner)
		}
	}
	return out
}

func isGitOpsManaged(it *plan.Item) bool {
	return isControllerManaged(it, ConfigSync) || isControllerManaged(it, Flux)
}

func isControllerManaged(it *plan.Item, c Controller) bool {
	return it.GitOps != nil && it.GitOps.Controller == string(c) && it.GitOps.Repo != ""
}
