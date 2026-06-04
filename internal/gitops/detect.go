// SPDX-License-Identifier: Apache-2.0
// Package gitops detects which GitOps controller (if any) manages a workload,
// from its labels and annotations (docs/design.md §9.3, architecture-diagrams §5).
// Detection drives whether execute must coordinate via suspend/PR rather than
// writing to the live cluster.
package gitops

// Controller identifies a GitOps reconciler.
type Controller string

const (
	None       Controller = "none"
	ArgoCD     Controller = "argocd"
	Flux       Controller = "flux"
	ConfigSync Controller = "configsync"
)

// Owner is the detected controller plus the owning unit (Application /
// Kustomization / RootSync) needed to know where to commit changes.
type Owner struct {
	Controller Controller
	// Owner is the controller-specific owning object identifier.
	Owner string
}

// Detect inspects labels and annotations to identify the managing controller.
// Order matters only in that each controller has a distinctive key; a workload
// is assumed to be owned by at most one controller.
func Detect(labels, annotations map[string]string) Owner {
	get := func(k string) string {
		if v, ok := labels[k]; ok {
			return v
		}
		return annotations[k]
	}

	if v := get("argocd.argoproj.io/instance"); v != "" {
		return Owner{Controller: ArgoCD, Owner: v}
	}
	if v := labels["app.kubernetes.io/instance"]; v != "" && isArgo(annotations) {
		return Owner{Controller: ArgoCD, Owner: v}
	}
	if v := labels["kustomize.toolkit.fluxcd.io/name"]; v != "" {
		ns := labels["kustomize.toolkit.fluxcd.io/namespace"]
		owner := v
		if ns != "" {
			owner = ns + "/" + v
		}
		return Owner{Controller: Flux, Owner: owner}
	}
	if v := annotations["configsync.gke.io/resource-id"]; v != "" {
		return Owner{Controller: ConfigSync, Owner: v}
	}
	if annotations["app.kubernetes.io/managed-by"] == "configmanagement.gke.io" ||
		labels["app.kubernetes.io/managed-by"] == "configmanagement.gke.io" {
		return Owner{Controller: ConfigSync}
	}

	return Owner{Controller: None}
}

// isArgo disambiguates the generic app.kubernetes.io/instance label, which
// ArgoCD sets, from other tools that also use it: ArgoCD additionally stamps a
// tracking annotation on managed resources.
func isArgo(annotations map[string]string) bool {
	_, ok := annotations["argocd.argoproj.io/tracking-id"]
	return ok
}
