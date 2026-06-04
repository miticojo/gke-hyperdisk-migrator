// SPDX-License-Identifier: Apache-2.0
// Package gitops handles GitOps controller detection (§9.3), suspend/resume,
// and PR-based coordination for ArgoCD, Flux, and ConfigSync.
package gitops

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/miticojo/gke-hyperdisk-migrator/internal/k8s"
	"github.com/miticojo/gke-hyperdisk-migrator/internal/plan"
)

// Suspend disables automatic reconciliation for the workload's GitOps
// controller. Returns a ResumeFunc that restores the original state.
func Suspend(ctx context.Context, kc *k8s.Client, item *plan.Item) (ResumeFunc, error) {
	if item.GitOps == nil {
		return nil, nil
	}
	switch Controller(item.GitOps.Controller) {
	case ArgoCD:
		return suspendArgo(ctx, kc, item)
	case Flux:
		return suspendFlux(ctx, kc, item)
	case ConfigSync:
		return suspendConfigSync(ctx, kc, item)
	default:
		return nil, nil
	}
}

// ResumeFunc restores reconciliation after a suspend.
type ResumeFunc func(context.Context, *k8s.Client, *plan.Item) error

// Resume restores automatic reconciliation for the workload.
func Resume(ctx context.Context, kc *k8s.Client, item *plan.Item) error {
	if item.GitOps == nil {
		return nil
	}
	switch Controller(item.GitOps.Controller) {
	case ArgoCD:
		return resumeArgo(ctx, kc, item)
	case Flux:
		return resumeFlux(ctx, kc, item)
	case ConfigSync:
		return resumeConfigSync(ctx, kc, item)
	default:
		return nil
	}
}

// suspendArgo disables sync by patching the ArgoCD Application to suspend.
func suspendArgo(ctx context.Context, kc *k8s.Client, item *plan.Item) (ResumeFunc, error) {
	owner := item.GitOps.Owner
	if owner == "" {
		return nil, nil
	}
	ns, name := splitOwner(owner)
	if ns == "" {
		ns = "argocd"
	}
	data, err := json.Marshal(map[string]any{
		"spec": map[string]any{
			"suspend": true,
		},
	})
	if err != nil {
		return nil, fmt.Errorf("marshal argocd suspend: %w", err)
	}
	if err := kc.PatchCR(ctx, argoAppGVR, ns, name, data); err != nil {
		return nil, err
	}
	return func(ctx context.Context, kc *k8s.Client, item *plan.Item) error {
		return resumeArgo(ctx, kc, item)
	}, nil
}

// resumeArgo re-enables sync on the ArgoCD Application.
func resumeArgo(ctx context.Context, kc *k8s.Client, item *plan.Item) error {
	owner := item.GitOps.Owner
	if owner == "" {
		return nil
	}
	ns, name := splitOwner(owner)
	if ns == "" {
		ns = "argocd"
	}
	data, err := json.Marshal(map[string]any{
		"spec": map[string]any{
			"suspend": false,
		},
	})
	if err != nil {
		return fmt.Errorf("marshal argocd resume: %w", err)
	}
	return kc.PatchCR(ctx, argoAppGVR, ns, name, data)
}

// suspendFlux suspends reconciliation by patching the Flux Kustomization
// with the reconcile disabled annotation.
func suspendFlux(ctx context.Context, kc *k8s.Client, item *plan.Item) (ResumeFunc, error) {
	owner := item.GitOps.Owner
	if owner == "" {
		return nil, nil
	}
	ns, name := splitOwner(owner)
	if ns == "" {
		return nil, nil
	}
	data, err := json.Marshal(map[string]any{
		"metadata": map[string]any{
			"annotations": map[string]any{
				"kustomize.toolkit.fluxcd.io/reconcile": "disabled",
			},
		},
	})
	if err != nil {
		return nil, fmt.Errorf("marshal flux suspend: %w", err)
	}
	if err := kc.PatchCR(ctx, fluxKustomizationGVR, ns, name, data); err != nil {
		return nil, err
	}
	return func(ctx context.Context, kc *k8s.Client, item *plan.Item) error {
		return resumeFlux(ctx, kc, item)
	}, nil
}

// resumeFlux restores reconciliation on a Flux resource.
func resumeFlux(ctx context.Context, kc *k8s.Client, item *plan.Item) error {
	ns, name := splitOwner(item.GitOps.Owner)
	if ns == "" {
		return nil
	}
	data, err := json.Marshal(map[string]any{
		"metadata": map[string]any{
			"annotations": map[string]any{
				"kustomize.toolkit.fluxcd.io/reconcile": nil, // remove annotation
			},
		},
	})
	if err != nil {
		return fmt.Errorf("marshal flux resume: %w", err)
	}
	return kc.PatchCR(ctx, fluxKustomizationGVR, ns, name, data)
}

// suspendConfigSync disables ConfigSync management for the workload's
// RootSync or RepoSync by annotating the sync object.
func suspendConfigSync(ctx context.Context, kc *k8s.Client, item *plan.Item) (ResumeFunc, error) {
	owner := item.GitOps.Owner
	if owner == "" {
		return nil, nil
	}
	_, name := splitOwner(owner)
	gvr := configSyncRootSyncGVR
	if name == "" {
		name = owner
	}
	data, err := json.Marshal(map[string]any{
		"metadata": map[string]any{
			"annotations": map[string]any{
				"configmanagement.gke.io/pause": "true",
			},
		},
	})
	if err != nil {
		return nil, fmt.Errorf("marshal configsync suspend: %w", err)
	}
	if err := kc.PatchCR(ctx, gvr, "", name, data); err != nil {
		return nil, err
	}
	return func(ctx context.Context, kc *k8s.Client, item *plan.Item) error {
		return resumeConfigSync(ctx, kc, item)
	}, nil
}

// resumeConfigSync re-enables ConfigSync reconciliation.
func resumeConfigSync(ctx context.Context, kc *k8s.Client, item *plan.Item) error {
	owner := item.GitOps.Owner
	if owner == "" {
		return nil
	}
	_, name := splitOwner(owner)
	if name == "" {
		name = owner
	}
	data, err := json.Marshal(map[string]any{
		"metadata": map[string]any{
			"annotations": map[string]any{
				"configmanagement.gke.io/pause": nil, // remove annotation
			},
		},
	})
	if err != nil {
		return fmt.Errorf("marshal configsync resume: %w", err)
	}
	return kc.PatchCR(ctx, configSyncRootSyncGVR, "", name, data)
}

// splitOwner splits a "namespace/name" owner string.
func splitOwner(owner string) (string, string) {
	for i := 0; i < len(owner); i++ {
		if owner[i] == '/' {
			return owner[:i], owner[i+1:]
		}
	}
	return "", owner
}

var (
	argoAppGVR            = k8s.GVR("argoproj.io", "v1alpha1", "applications")
	fluxKustomizationGVR  = k8s.GVR("kustomize.toolkit.fluxcd.io", "v1", "kustomizations")
	configSyncRootSyncGVR = k8s.GVR("configsync.gke.io", "v1", "rootsyncs")
)
