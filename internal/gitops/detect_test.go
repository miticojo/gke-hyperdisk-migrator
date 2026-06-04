// SPDX-License-Identifier: Apache-2.0
package gitops

import "testing"

func TestDetect_None(t *testing.T) {
	if got := Detect(nil, nil); got.Controller != None {
		t.Errorf("want none, got %s", got.Controller)
	}
}

func TestDetect_ArgoExplicitInstance(t *testing.T) {
	got := Detect(map[string]string{"argocd.argoproj.io/instance": "pv-writer"}, nil)
	if got.Controller != ArgoCD || got.Owner != "pv-writer" {
		t.Errorf("got %+v", got)
	}
}

func TestDetect_ArgoViaTrackingAnnotation(t *testing.T) {
	got := Detect(
		map[string]string{"app.kubernetes.io/instance": "pv-writer"},
		map[string]string{"argocd.argoproj.io/tracking-id": "pv-writer:apps/Deployment:default/pv-writer"},
	)
	if got.Controller != ArgoCD {
		t.Errorf("want argocd via tracking-id, got %s", got.Controller)
	}
}

func TestDetect_GenericInstanceLabelIsNotArgo(t *testing.T) {
	// app.kubernetes.io/instance alone (Helm, etc.) must not be misread as Argo.
	got := Detect(map[string]string{"app.kubernetes.io/instance": "some-helm-release"}, nil)
	if got.Controller != None {
		t.Errorf("bare instance label should be none, got %s", got.Controller)
	}
}

func TestDetect_Flux(t *testing.T) {
	got := Detect(map[string]string{
		"kustomize.toolkit.fluxcd.io/name":      "apps",
		"kustomize.toolkit.fluxcd.io/namespace": "flux-system",
	}, nil)
	if got.Controller != Flux || got.Owner != "flux-system/apps" {
		t.Errorf("got %+v", got)
	}
}

func TestDetect_ConfigSyncResourceID(t *testing.T) {
	got := Detect(nil, map[string]string{"configsync.gke.io/resource-id": "apps_default_pv-writer"})
	if got.Controller != ConfigSync {
		t.Errorf("want configsync, got %s", got.Controller)
	}
}

func TestDetect_ConfigSyncManagedBy(t *testing.T) {
	got := Detect(map[string]string{"app.kubernetes.io/managed-by": "configmanagement.gke.io"}, nil)
	if got.Controller != ConfigSync {
		t.Errorf("want configsync, got %s", got.Controller)
	}
}
