package gitops

import (
	"context"
	"fmt"
	"time"

	"github.com/giorgioc/gke-hyperdisk-migrator/internal/execute"
	"github.com/giorgioc/gke-hyperdisk-migrator/internal/k8s"
	"github.com/giorgioc/gke-hyperdisk-migrator/internal/plan"
)

const (
	csNamespace         = "config-management-system"
	csReconcilerManager = "reconciler-manager"
	csRootReconciler    = "root-reconciler"
)

// SuspendPause pauses Config Sync for the migration window (docs/design.md §9.2).
//
// The object-level opt-out annotation (configmanagement.gke.io/managed:disabled)
// only works when declared in the Git source — setting it live is itself
// reverted by the reconciler. So to reliably stop reconciliation we scale the
// Config Sync reconciler to zero. Because the reconciler-manager controller owns
// the root-reconciler Deployment and would scale it back up, we pause the
// manager first, then the reconciler. Resume restores the manager, which
// recreates the reconciler.
//
// It is a no-op when the plan has no Config Sync–managed items.
func SuspendPause(ctx context.Context, kc *k8s.Client, p plan.Plan) error {
	if !hasConfigSyncWork(p) {
		return nil
	}
	if err := kc.ScaleDeployment(ctx, csNamespace, csReconcilerManager, 0); err != nil {
		return fmt.Errorf("pause Config Sync reconciler-manager: %w", err)
	}
	if err := kc.ScaleDeployment(ctx, csNamespace, csRootReconciler, 0); err != nil {
		return fmt.Errorf("pause Config Sync root-reconciler: %w", err)
	}
	// Give in-flight reconcile loops a moment to stop before mutating workloads.
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(5 * time.Second):
	}
	return nil
}

// ResumeCommit commits the post-migration state to Git for each migrated Config
// Sync item, then restores the Config Sync reconciler so it reconciles against a
// repo that already matches the cluster (no drift, no revert).
func ResumeCommit(ctx context.Context, kc *k8s.Client, p plan.Plan) error {
	if !hasConfigSyncWork(p) {
		return nil
	}
	for i := range p.Items {
		it := &p.Items[i]
		if !isConfigSyncManaged(it) || it.Status != plan.StatusMigrated {
			continue
		}
		claim, _, pv := execute.TargetNames(it)
		vac := "vac-" + it.Target.Tier
		if err := CommitMigratedState(ctx, kc, it, claim, pv, vac); err != nil {
			return fmt.Errorf("commit migrated state for %s/%s: %w", it.Namespace, it.Workload, err)
		}
	}
	// Restore reconciliation: the manager re-creates/scales the root-reconciler.
	if err := kc.ScaleDeployment(ctx, csNamespace, csReconcilerManager, 1); err != nil {
		return fmt.Errorf("resume Config Sync reconciler-manager: %w", err)
	}
	return nil
}

func hasConfigSyncWork(p plan.Plan) bool {
	for i := range p.Items {
		if isConfigSyncManaged(&p.Items[i]) {
			return true
		}
	}
	return false
}

func isConfigSyncManaged(it *plan.Item) bool {
	return it.GitOps != nil && it.GitOps.Controller == string(ConfigSync) && it.GitOps.Repo != ""
}
