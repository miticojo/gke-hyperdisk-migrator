// SPDX-License-Identifier: Apache-2.0
// Package execute implements the non-destructive state machine from
// docs/design.md §6. It executes a versionable plan one item at a time,
// idempotently, with dry-run support and progress callbacks.
package execute

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"sort"
	"strings"

	"github.com/miticojo/gke-hyperdisk-migrator/internal/classify"
	"github.com/miticojo/gke-hyperdisk-migrator/internal/gcp"
	"github.com/miticojo/gke-hyperdisk-migrator/internal/k8s"
	"github.com/miticojo/gke-hyperdisk-migrator/internal/operator"
	"github.com/miticojo/gke-hyperdisk-migrator/internal/plan"
)

// Options controls execution behaviour.
type Options struct {
	DryRun         bool
	StatusCallback func(plan.Plan) error // called after each item status change
}

// Executor drives the state machine for one plan.
type Executor struct {
	k8s     *k8s.Client
	compute *gcp.Compute
	plan    plan.Plan
	opts    Options
}

// New builds an Executor.
func New(k8s *k8s.Client, compute *gcp.Compute, p plan.Plan, opts Options) *Executor {
	return &Executor{k8s: k8s, compute: compute, plan: p, opts: opts}
}

// Run executes every planned or in-progress item that matches the rollout
// scope, in order (StatefulSet ordinals ascending), through its strategy state
// machine. Returns the updated plan with per-item status transitions.
func (e *Executor) Run(ctx context.Context) (plan.Plan, error) {
	indices := e.selectItemIndices(ctx)

	// MaxConcurrent is the rollout's parallelism cap (docs/design.md §2.2).
	// Parallel execution is not yet enabled: items mutate a shared plan and
	// StatefulSet ordinals of the same workload must stay strictly ordered, so
	// until that synchronization is race-tested we process every selected item
	// serially regardless of the cap. Crucially we process ALL items — we never
	// silently drop work to satisfy the cap.
	maxConc := e.plan.Rollout.MaxConcurrent
	if maxConc <= 0 {
		maxConc = 1
	}
	if maxConc > 1 {
		e.warnf("--max-concurrent=%d requested; parallel execution not yet enabled, running %d item(s) serially", maxConc, len(indices))
	}

	for _, idx := range indices {
		item := &e.plan.Items[idx]
		if item.Status != plan.StatusPlanned && item.Status != plan.StatusInProgress {
			continue
		}

		// Dry-run must not mutate or persist plan status: report intent only.
		if e.opts.DryRun {
			continue
		}

		item.Status = plan.StatusInProgress
		if err := e.emitStatus(); err != nil {
			return e.plan, err
		}

		var err error
		switch item.Strategy {
		case string(classify.CopyMigrate):
			err = e.migrateItem(ctx, item)
		case string(classify.Convert):
			err = e.convertItem(ctx, item)
		case string(classify.OperatorManaged):
			err = operator.Run(ctx, e.k8s, e.compute, item, e.plan.PerformanceTiers, operator.MigrateOptions{
				DryRun: e.opts.DryRun,
			})
			if err == nil {
				item.Status = plan.StatusMigrated
			}
		default:
			continue
		}
		if err != nil {
			return e.plan, fmt.Errorf("%s/%s: %w", item.Namespace, item.PVC, err)
		}

		if err := e.emitStatus(); err != nil {
			return e.plan, err
		}
	}

	// Post-execution: drain source node pools when sequencing=nodepool-drain.
	if !e.opts.DryRun && e.plan.Rollout.Sequencing == "nodepool-drain" {
		if err := e.drainSourcePools(ctx, indices); err != nil {
			return e.plan, fmt.Errorf("nodepool-drain: %w", err)
		}
	}

	return e.plan, nil
}

// drainSourcePools cordons and drains the nodes of each source node pool that
// previously ran a migrated workload, so the now-empty N2 pool can be deleted
// (docs/design.md §2.2 nodepool-drain endgame).
//
// There is no `gcloud container node-pools drain`; draining is a Kubernetes
// operation. We cordon each node in the pool and evict its pods via
// `kubectl drain`. Deleting the pool itself is left as an explicit operator
// step (destructive infra change) and is not performed automatically.
func (e *Executor) drainSourcePools(ctx context.Context, indices []int) error {
	drained := map[string]bool{}
	for _, idx := range indices {
		item := e.plan.Items[idx]
		if item.Status != plan.StatusMigrated {
			continue
		}
		pool := item.SourceNodePool
		if pool == "" || drained[pool] {
			continue
		}
		nodes, err := e.k8s.ListNodeNamesByPool(ctx, pool)
		if err != nil {
			return fmt.Errorf("list nodes for pool %s: %w", pool, err)
		}
		for _, node := range nodes {
			args := []string{"drain", node,
				"--ignore-daemonsets", "--delete-emptydir-data", "--force",
				"--timeout=300s",
			}
			cmd := exec.CommandContext(ctx, "kubectl", args...) // #nosec G204 -- fixed tool/user-supplied hook, positional args, no shell
			if out, err := cmd.CombinedOutput(); err != nil {
				return fmt.Errorf("kubectl drain node %s (pool %s): %w: %s", node, pool, err, strings.TrimSpace(string(out)))
			}
		}
		e.warnf("source pool %s drained (%d node(s)); delete it explicitly with: gcloud container node-pools delete %s --cluster=%s", pool, len(nodes), pool, e.plan.Cluster)
		drained[pool] = true
	}
	return nil
}

// warnf prints an operational notice to stderr.
func (e *Executor) warnf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "migrator: "+format+"\n", args...)
}

func (e *Executor) emitStatus() error {
	if e.opts.StatusCallback != nil {
		return e.opts.StatusCallback(e.plan)
	}
	return nil
}

func (e *Executor) selectItemIndices(ctx context.Context) []int {
	var indices []int
	for i, item := range e.plan.Items {
		if item.Status != plan.StatusPlanned && item.Status != plan.StatusInProgress {
			continue
		}
		if !e.matchesScope(ctx, item) {
			continue
		}
		indices = append(indices, i)
	}
	sort.SliceStable(indices, func(a, b int) bool {
		ia := e.plan.Items[indices[a]]
		ib := e.plan.Items[indices[b]]
		oa, ob := ia.StatefulSetOrdinal, ib.StatefulSetOrdinal
		if oa == nil && ob == nil {
			return indices[a] < indices[b]
		}
		if oa == nil {
			return true
		}
		if ob == nil {
			return false
		}
		return *oa < *ob
	})
	return indices
}

func (e *Executor) matchesScope(ctx context.Context, item plan.Item) bool {
	s := e.plan.Rollout.Scope
	switch s.Type {
	case "pvc":
		return item.PVC == s.Selector
	case "workload":
		return item.Workload == s.Selector
	case "namespace":
		return item.Namespace == s.Selector
	case "nodepool":
		return item.SourceNodePool == s.Selector
	case "label":
		return e.matchesLabelScope(ctx, item, s.Selector)
	case "", "cluster":
		return true
	default:
		return true
	}
}

// matchesLabelScope checks whether the PVC backing the item carries a matching
// label selector. On lookup error it fails CLOSED (excludes the item): for a
// destructive operation it is safer to skip an item whose scope membership is
// unknown — the item stays "planned" and visible for a re-run — than to widen
// the blast radius by migrating a workload the user meant to exclude.
func (e *Executor) matchesLabelScope(ctx context.Context, item plan.Item, selector string) bool {
	if selector == "" {
		return true
	}
	pvc, err := e.k8s.GetPVC(ctx, item.Namespace, item.PVC)
	if err != nil {
		e.warnf("label-scope: cannot read PVC %s/%s (%v); excluding from this run", item.Namespace, item.PVC, err)
		return false
	}
	if strings.Contains(selector, "=") {
		parts := strings.SplitN(selector, "=", 2)
		return pvc.Labels[parts[0]] == parts[1]
	}
	_, ok := pvc.Labels[selector]
	return ok
}
