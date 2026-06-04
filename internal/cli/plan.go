package cli

import (
	"fmt"
	"os"

	"github.com/spf13/cobra"

	"github.com/giorgioc/gke-hyperdisk-migrator/internal/inventory"
	"github.com/giorgioc/gke-hyperdisk-migrator/internal/plan"
	"github.com/giorgioc/gke-hyperdisk-migrator/internal/sizing"
)

var planFlags struct {
	inventoryPath string
	outputPath    string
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

		scope := plan.Scope{Type: planFlags.scopeType, Selector: planFlags.scopeSelector}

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
}
