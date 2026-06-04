// SPDX-License-Identifier: Apache-2.0
package cli

import (
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/miticojo/gke-hyperdisk-migrator/internal/inventory"
	"github.com/miticojo/gke-hyperdisk-migrator/internal/plan"
	"github.com/miticojo/gke-hyperdisk-migrator/internal/sizing"
)

var planFlags struct {
	inventoryPath string
	outputPath    string
	reportPath    string
	targetPool    string
	preferConvert bool
	tiers         []string
	scopeType     string
	scopeSelector string
	sequencing    string
	maxConcurrent int
	drainPools    []string
	waves         []string
	headroomPct   int
}

var planCmd = &cobra.Command{
	Use:   "plan",
	Short: "Generate a versionable migration plan from an inventory",
	Long: `Read an inventory file from "assess" and produce a versionable, reviewable
migration plan. The plan assigns a strategy to each volume, quantizes performance
sizing into VolumeAttributesClass tiers, and captures rollout sequencing.

This is a read-only command: the plan is a YAML artifact that can be reviewed,
versioned in Git, and approved via PR before any execution.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		verbosePrint("generating plan from %s", planFlags.inventoryPath)

		inv, err := inventory.LoadYAML(planFlags.inventoryPath)
		if err != nil {
			return fmt.Errorf("load inventory: %w", err)
		}

		tiers := sizing.DefaultTiers()

		// Default the scope selector sensibly: for a namespace scope with no
		// explicit selector, use the -n namespace; for cluster/empty scope no
		// selector is needed. Without this a "namespace" scope with an empty
		// selector matches nothing and execute migrates zero items.
		scopeSelector := planFlags.scopeSelector
		if scopeSelector == "" && planFlags.scopeType == "namespace" {
			scopeSelector = rootFlags.namespace
		}
		if planFlags.scopeType == "namespace" && scopeSelector == "" {
			return fmt.Errorf("scope-type=namespace requires -n <namespace> or --scope-selector")
		}
		scope := plan.Scope{Type: planFlags.scopeType, Selector: scopeSelector}

		rollout := plan.Rollout{
			Scope:          scope,
			Waves:          planFlags.waves,
			Sequencing:     planFlags.sequencing,
			MaxConcurrent:  planFlags.maxConcurrent,
			DrainNodePools: planFlags.drainPools,
		}

		opts := plan.GenerateOptions{
			TargetNodePool: planFlags.targetPool,
			HeadroomPct:    planFlags.headroomPct,
			PreferConvert:  planFlags.preferConvert,
			Tiers:          tiers,
			Rollout:        rollout,
		}
		if opts.TargetNodePool == "" {
			opts.TargetNodePool = "n4-pool"
		}

		p := plan.Generate(inv, opts)

		if err := plan.Save(p, planFlags.outputPath); err != nil {
			return fmt.Errorf("save plan: %w", err)
		}

		// Write optional human-readable report.
		if planFlags.reportPath != "" {
			report := buildPlanReport(p)
			if err := os.WriteFile(planFlags.reportPath, []byte(report), 0o600); err != nil {
				return fmt.Errorf("write report %s: %w", planFlags.reportPath, err)
			}
		}

		// Quick summary.
		planned, manual, migrated := 0, 0, 0
		for _, it := range p.Items {
			switch it.Status {
			case plan.StatusManualReview:
				manual++
			case plan.StatusVerified:
				migrated++
			default:
				planned++
			}
		}
		fmt.Fprintf(os.Stderr, "wrote plan (%d total: %d planned, %d already migrated, %d manual-review) to %s\n",
			len(p.Items), planned, migrated, manual, planFlags.outputPath)
		return nil
	},
}

func init() {
	rootCmd.AddCommand(planCmd)

	planCmd.Flags().StringVarP(&planFlags.inventoryPath, "inventory", "i", "inventory.yaml", "Input inventory file path")
	planCmd.Flags().StringVarP(&planFlags.outputPath, "output", "o", "plan.yaml", "Output plan file path")
	planCmd.Flags().StringVar(&planFlags.targetPool, "target-pool", "n4-pool", "Target GKE node pool name")
	planCmd.Flags().BoolVar(&planFlags.preferConvert, "strategy-convert", false, "Prefer in-place convert strategy for zonal disks")
	planCmd.Flags().StringVar(&planFlags.scopeType, "scope-type", "namespace", "Rollout scope type (pvc|workload|namespace|label|nodepool|cluster)")
	planCmd.Flags().StringVar(&planFlags.scopeSelector, "scope-selector", "", "Scope selector (e.g. namespace name, label selector)")
	planCmd.Flags().StringVar(&planFlags.sequencing, "sequencing", "canary", "Sequencing strategy (canary|risk-waves|nodepool-drain)")
	planCmd.Flags().IntVar(&planFlags.maxConcurrent, "max-concurrent", 1, "Maximum concurrent migrations")
	planCmd.Flags().StringSliceVar(&planFlags.drainPools, "drain-pool", nil, "Node pools to drain after migration (endgame)")
	planCmd.Flags().StringSliceVar(&planFlags.waves, "wave", []string{"staging", "prod-noncritical", "prod-critical"}, "Risk waves in order")
	planCmd.Flags().IntVar(&planFlags.headroomPct, "headroom", 30, "Headroom percentage for performance sizing")
	planCmd.Flags().StringVar(&planFlags.reportPath, "report", "", "Optional human-readable report output path")
}

// buildPlanReport generates a human-readable summary from the plan.
func buildPlanReport(p plan.Plan) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Cluster:   %s\n", p.Cluster)
	fmt.Fprintf(&b, "Project:   %s\n", p.Project)
	fmt.Fprintf(&b, "Location:  %s\n", p.Location)
	fmt.Fprintf(&b, "Generated: %s\n", p.GeneratedAt.Format(time.RFC3339))
	fmt.Fprintf(&b, "Strategy:  %s\n\n", p.Defaults.Strategy)

	planned, manual, migrated, inprog, rolled := 0, 0, 0, 0, 0
	for _, it := range p.Items {
		switch it.Status {
		case plan.StatusManualReview:
			manual++
		case plan.StatusVerified:
			migrated++
		case plan.StatusInProgress:
			inprog++
		case plan.StatusRolledBack:
			rolled++
		default:
			planned++
		}
	}
	fmt.Fprintf(&b, "Items: %d total\n", len(p.Items))
	fmt.Fprintf(&b, "  %d planned\n", planned)
	fmt.Fprintf(&b, "  %d already migrated (no-op)\n", migrated)
	fmt.Fprintf(&b, "  %d manual-review\n", manual)
	fmt.Fprintf(&b, "  %d in-progress\n", inprog)
	fmt.Fprintf(&b, "  %d rolled back\n\n", rolled)

	fmt.Fprintf(&b, "Rollout scope=%s selector=%q waves=%v max-concurrent=%d sequencing=%s\n",
		p.Rollout.Scope.Type, p.Rollout.Scope.Selector, p.Rollout.Waves, p.Rollout.MaxConcurrent, p.Rollout.Sequencing)

	fmt.Fprintf(&b, "\n%-40s %-10s %-8s %-10s %s\n", "PVC", "Strategy", "Tier", "Confidence", "Status")
	fmt.Fprintf(&b, "%-40s %-10s %-8s %-10s %s\n", "---", "--------", "----", "----------", "------")
	for _, it := range p.Items {
		fmt.Fprintf(&b, "%-40s %-10s %-8s %-10s %s\n",
			it.Namespace+"/"+it.PVC, it.Strategy, it.Target.Tier, it.Sizing.Confidence, it.Status)
	}

	fmt.Fprintf(&b, "\nPerformance tiers:\n")
	for _, t := range p.PerformanceTiers {
		fmt.Fprintf(&b, "  %s: %d IOPS / %d MiB/s\n", t.Name, t.IOPS, t.ThroughputMiBps)
	}
	return b.String()
}
