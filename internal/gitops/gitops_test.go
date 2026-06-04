// SPDX-License-Identifier: Apache-2.0
package gitops

import (
	"testing"

	"github.com/miticojo/gke-hyperdisk-migrator/internal/plan"
)

func TestSplitOwner_NamespaceName(t *testing.T) {
	ns, name := splitOwner("argocd/my-app")
	if ns != "argocd" || name != "my-app" {
		t.Errorf("splitOwner(argocd/my-app) = (%q, %q), want (argocd, my-app)", ns, name)
	}
}

func TestSplitOwner_NameOnly(t *testing.T) {
	ns, name := splitOwner("my-app")
	if ns != "" || name != "my-app" {
		t.Errorf("splitOwner(my-app) = (%q, %q), want (, my-app)", ns, name)
	}
}

func TestSplitOwner_Empty(t *testing.T) {
	ns, name := splitOwner("")
	if ns != "" || name != "" {
		t.Errorf("splitOwner() = (%q, %q), want (,)", ns, name)
	}
}

func TestGroupPatchesByRepo_Empty(t *testing.T) {
	result := groupPatchesByRepo(nil, "")
	if len(result) != 0 {
		t.Errorf("expected empty, got %d", len(result))
	}
}

func TestGroupPatchesByRepo_SingleItem(t *testing.T) {
	items := []plan.Item{
		{
			PVC: "pvc-1",
			GitOps: &plan.GitOps{
				Repo: "git@github.com:org/repo.git",
				Patches: []plan.GitOpsPatch{
					{ID: "pr-1-scale-down", Change: map[string]any{"deploy.yaml": `{"spec":{"replicas":0}}`}},
				},
			},
		},
	}
	result := groupPatchesByRepo(items, "")
	if len(result) != 1 {
		t.Fatalf("expected 1 repo, got %d", len(result))
	}
	rb, ok := result["git@github.com:org/repo.git"]
	if !ok {
		t.Fatal("expected repo key")
	}
	if len(rb.patches) != 1 {
		t.Errorf("expected 1 patch, got %d", len(rb.patches))
	}
}

func TestGroupPatchesByRepo_FiltersByPrefix(t *testing.T) {
	items := []plan.Item{
		{
			GitOps: &plan.GitOps{
				Repo: "git@github.com:org/repo.git",
				Patches: []plan.GitOpsPatch{
					{ID: "pr-1-scale-down", Change: map[string]any{"a": "1"}},
					{ID: "pr-2-cutover", Change: map[string]any{"b": "2"}},
				},
			},
		},
	}
	result := groupPatchesByRepo(items, "pr-1-scale-down")
	rb := result["git@github.com:org/repo.git"]
	if len(rb.patches) != 1 {
		t.Errorf("expected 1 filtered patch, got %d", len(rb.patches))
	}
}

func TestNewOrchestrator_DefaultsToSuspend(t *testing.T) {
	p := plan.Plan{
		Items: []plan.Item{
			{PVC: "pvc-1", GitOps: &plan.GitOps{Mode: ""}},
		},
	}
	o := NewOrchestrator(nil, p)
	if o.mode != ModeSuspend {
		t.Errorf("expected suspend mode, got %s", o.mode)
	}
}

func TestNewOrchestrator_PRModes(t *testing.T) {
	p := plan.Plan{
		Items: []plan.Item{
			{PVC: "pvc-1", GitOps: &plan.GitOps{Mode: "pr"}},
		},
	}
	o := NewOrchestrator(nil, p)
	if o.mode != ModePR {
		t.Errorf("expected pr mode, got %s", o.mode)
	}
}

func TestApplyPatch_NoChanges(t *testing.T) {
	patch := plan.GitOpsPatch{ID: "test", Change: map[string]any{}}
	err := applyPatch("/tmp", patch)
	if err != nil {
		t.Errorf("apply empty patch: %v", err)
	}
}

func TestGroupPatchesByRepo_MultipleItemsSameRepo(t *testing.T) {
	items := []plan.Item{
		{PVC: "pvc-1", GitOps: &plan.GitOps{Repo: "git@github.com:org/repo.git",
			Patches: []plan.GitOpsPatch{{ID: "p1"}}}},
		{PVC: "pvc-2", GitOps: &plan.GitOps{Repo: "git@github.com:org/repo.git",
			Patches: []plan.GitOpsPatch{{ID: "p2"}}}},
	}
	result := groupPatchesByRepo(items, "")
	rb := result["git@github.com:org/repo.git"]
	if len(rb.patches) != 2 {
		t.Errorf("expected 2 patches for same repo, got %d", len(rb.patches))
	}
}

func TestGroupPatchesByRepo_SkipsNoGitOps(t *testing.T) {
	items := []plan.Item{
		{PVC: "pvc-1"},
		{PVC: "pvc-2", GitOps: &plan.GitOps{Repo: "git@github.com:org/repo.git",
			Patches: []plan.GitOpsPatch{{ID: "p1"}}}},
	}
	result := groupPatchesByRepo(items, "")
	if len(result) != 1 {
		t.Errorf("expected 1 repo (skipped item without gitops), got %d", len(result))
	}
}
