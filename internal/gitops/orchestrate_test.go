// SPDX-License-Identifier: Apache-2.0
package gitops

import (
	"reflect"
	"testing"

	"github.com/miticojo/gke-hyperdisk-migrator/internal/plan"
)

func csItem(repo string) plan.Item {
	return plan.Item{GitOps: &plan.GitOps{Controller: string(ConfigSync), Repo: repo}}
}

func fluxItem(owner, repo string) plan.Item {
	return plan.Item{GitOps: &plan.GitOps{Controller: string(Flux), Owner: owner, Repo: repo}}
}

func TestHasConfigSyncWork(t *testing.T) {
	if hasConfigSyncWork(plan.Plan{Items: []plan.Item{fluxItem("flux-system/apps", "r")}}) {
		t.Error("flux-only plan must not report Config Sync work")
	}
	if !hasConfigSyncWork(plan.Plan{Items: []plan.Item{csItem("https://example/repo")}}) {
		t.Error("config sync item with repo must report work")
	}
	// Config Sync item without a repo is not committable → no work.
	if hasConfigSyncWork(plan.Plan{Items: []plan.Item{csItem("")}}) {
		t.Error("config sync item without repo must not report work")
	}
}

func TestFluxOwners_Dedup(t *testing.T) {
	p := plan.Plan{Items: []plan.Item{
		fluxItem("flux-system/apps", "r"),
		fluxItem("flux-system/apps", "r"), // dup owner
		fluxItem("flux-system/db", "r"),
		csItem("r"),                      // not flux
		fluxItem("flux-system/nope", ""), // no repo → excluded
	}}
	got := fluxOwners(p)
	want := []string{"flux-system/apps", "flux-system/db"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("fluxOwners = %v, want %v", got, want)
	}
}

func TestIsGitOpsManaged(t *testing.T) {
	cs := csItem("r")
	fx := fluxItem("ns/n", "r")
	none := plan.Item{}
	noRepo := csItem("")
	if !isGitOpsManaged(&cs) || !isGitOpsManaged(&fx) {
		t.Error("cs and flux items with repo must be managed")
	}
	if isGitOpsManaged(&none) || isGitOpsManaged(&noRepo) {
		t.Error("item without gitops/repo must not be managed")
	}
}
