// Package execute implements the non-destructive state machine from
// docs/design.md §6. It executes a versionable plan one item at a time,
// idempotently, with dry-run support and progress callbacks.
package execute

import (
	"context"
	"fmt"
	"sort"

	"github.com/giorgioc/gke-hyperdisk-migrator/internal/classify"
	"github.com/giorgioc/gke-hyperdisk-migrator/internal/gcp"
	"github.com/giorgioc/gke-hyperdisk-migrator/internal/k8s"
	"github.com/giorgioc/gke-hyperdisk-migrator/internal/operator"
	"github.com/giorgioc/gke-hyperdisk-migrator/internal/plan"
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
	indices := e.selectItemIndices()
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
	return e.plan, nil
}

func (e *Executor) emitStatus() error {
	if e.opts.StatusCallback != nil {
		return e.opts.StatusCallback(e.plan)
	}
	return nil
}

func (e *Executor) selectItemIndices() []int {
	var indices []int
	for i, item := range e.plan.Items {
		if item.Status != plan.StatusPlanned && item.Status != plan.StatusInProgress {
			continue
		}
		if !e.matchesScope(item) {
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

func (e *Executor) matchesScope(item plan.Item) bool {
	s := e.plan.Rollout.Scope
	switch s.Type {
	case "pvc":
		return item.PVC == s.Selector
	case "workload":
		return item.Workload == s.Selector
	case "namespace":
		return item.Namespace == s.Selector
	case "", "cluster":
		return true
	default:
		return true
	}
}
