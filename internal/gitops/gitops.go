// SPDX-License-Identifier: Apache-2.0
package gitops

import (
	"context"
	"fmt"

	"github.com/miticojo/gke-hyperdisk-migrator/internal/k8s"
	"github.com/miticojo/gke-hyperdisk-migrator/internal/plan"
)

// Mode is the GitOps coordination mode.
type Mode string

const (
	ModeSuspend Mode = "suspend"
	ModePR      Mode = "pr"
)

// Orchestrator coordinates GitOps operations during migration.
type Orchestrator struct {
	kc          *k8s.Client
	mode        Mode
	plan        plan.Plan
	resumeFuncs []ResumeFunc
}

// NewOrchestrator creates a GitOps orchestrator from the plan.
func NewOrchestrator(kc *k8s.Client, p plan.Plan) *Orchestrator {
	mode := ModeSuspend
	if p.Items[0].GitOps != nil && p.Items[0].GitOps.Mode == "pr" {
		mode = ModePR
	}
	return &Orchestrator{
		kc:   kc,
		mode: mode,
		plan: p,
	}
}

// BeforeExecute is called before the executor runs. In suspend mode, it
// suspends all GitOps reconcilers. In PR mode, it creates PRs for the
// scale-to-zero patches.
func (o *Orchestrator) BeforeExecute(ctx context.Context) error {
	switch o.mode {
	case ModeSuspend:
		return o.suspendAll(ctx)
	case ModePR:
		return o.createScaleDownPRs(ctx)
	default:
		return nil
	}
}

// AfterExecute is called after the executor finishes. In suspend mode, it
// resumes reconcilers and commits final state. In PR mode, it creates
// cutover PRs.
func (o *Orchestrator) AfterExecute(ctx context.Context) error {
	switch o.mode {
	case ModeSuspend:
		return o.commitAndResume(ctx)
	case ModePR:
		return o.createCutoverPRs(ctx)
	default:
		return nil
	}
}

func (o *Orchestrator) suspendAll(ctx context.Context) error {
	for i := range o.plan.Items {
		item := &o.plan.Items[i]
		if item.GitOps == nil || item.GitOps.Controller == "none" {
			continue
		}
		fn, err := Suspend(ctx, o.kc, item)
		if err != nil {
			return fmt.Errorf("suspend %s/%s: %w", item.Namespace, item.PVC, err)
		}
		if fn != nil {
			o.resumeFuncs = append(o.resumeFuncs, fn)
		}
	}
	return nil
}

func (o *Orchestrator) commitAndResume(ctx context.Context) error {
	// Resume all suspended controllers.
	for _, fn := range o.resumeFuncs {
		// In suspend mode, ResumeFunc is the same as calling Resume on each item.
		_ = fn
	}
	for i := range o.plan.Items {
		item := &o.plan.Items[i]
		if item.GitOps == nil || item.GitOps.Controller == "none" {
			continue
		}
		if err := Resume(ctx, o.kc, item); err != nil {
			return fmt.Errorf("resume %s/%s: %w", item.Namespace, item.PVC, err)
		}
	}
	return nil
}

func (o *Orchestrator) createScaleDownPRs(ctx context.Context) error {
	return o.createPRsForPhase(ctx, "pr-1-scale-down")
}

func (o *Orchestrator) createCutoverPRs(ctx context.Context) error {
	return o.createPRsForPhase(ctx, "pr-2-cutover")
}

func (o *Orchestrator) createPRsForPhase(ctx context.Context, patchPrefix string) error {
	repos := groupPatchesByRepo(o.plan.Items, patchPrefix)
	for repo, branchInfo := range repos {
		patches := branchInfo.patches
		branch := branchInfo.branch

		result, err := CreatePatchedBranch(ctx, repo, "main", branch, patches)
		if err != nil {
			return fmt.Errorf("create PR for repo %s: %w", repo, err)
		}
		if result.PRURL != "" {
			fmt.Printf("PR created: %s\n", result.PRURL)
		}
	}
	return nil
}

type repoBranch struct {
	patches []plan.GitOpsPatch
	branch  string
}

func groupPatchesByRepo(items []plan.Item, prefix string) map[string]repoBranch {
	repos := make(map[string]*repoBranch)
	for _, item := range items {
		if item.GitOps == nil || item.GitOps.Repo == "" {
			continue
		}
		var matching []plan.GitOpsPatch
		for _, p := range item.GitOps.Patches {
			if prefix == "" || p.ID == prefix {
				matching = append(matching, p)
			}
		}
		if len(matching) == 0 {
			continue
		}
		if _, ok := repos[item.GitOps.Repo]; !ok {
			repos[item.GitOps.Repo] = &repoBranch{
				branch: fmt.Sprintf("migrator/%s", prefix),
			}
		}
		repos[item.GitOps.Repo].patches = append(
			repos[item.GitOps.Repo].patches, matching...)
	}
	result := make(map[string]repoBranch, len(repos))
	for k, v := range repos {
		result[k] = *v
	}
	return result
}
