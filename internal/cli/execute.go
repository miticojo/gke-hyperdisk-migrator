// SPDX-License-Identifier: Apache-2.0
package cli

import (
	"fmt"
	"os"

	"github.com/spf13/cobra"

	"github.com/miticojo/gke-hyperdisk-migrator/internal/execute"
	"github.com/miticojo/gke-hyperdisk-migrator/internal/gcp"
	"github.com/miticojo/gke-hyperdisk-migrator/internal/gitops"
	"github.com/miticojo/gke-hyperdisk-migrator/internal/k8s"
	"github.com/miticojo/gke-hyperdisk-migrator/internal/plan"
)

var executeFlags struct {
	planPath string
	dryRun   bool
	apply    bool
	gitops   string // "", suspend, pr
}

var executeCmd = &cobra.Command{
	Use:   "execute",
	Short: "Execute a migration plan (one workload at a time, gated)",
	Long: `Execute the migration plan produced by "plan". Each workload is migrated
one at a time following the state machine from design.md §6:

  pre-check → app-consistency gate → snapshot → new disk → new PV/PVC →
  cutover → start → verify gate → (optionally cleanup)

Always runs as --dry-run by default. Pass --apply to perform real mutations.
The source disk remains intact until cleanup.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		ctx := cmd.Context()
		// --apply is a user-friendly alias for --dry-run=false.
		if executeFlags.apply {
			executeFlags.dryRun = false
		}

		p, err := plan.Load(executeFlags.planPath)
		if err != nil {
			return fmt.Errorf("load plan: %w", err)
		}

		kc, err := k8s.NewFromKubeconfig(rootFlags.kubeCtx)
		if err != nil {
			return fmt.Errorf("k8s client: %w", err)
		}

		compute, err := gcp.NewCompute(ctx, rootFlags.project)
		if err != nil {
			return fmt.Errorf("compute client: %w", err)
		}
		defer func() { _ = compute.Close() }()

		// GitOps suspend mode: pause reconciliation on managed workloads before
		// the imperative migration so the controller does not revert the cutover
		// (docs/design.md §9.2). Resume + commit happens after.
		if executeFlags.gitops == "suspend" && !executeFlags.dryRun {
			if err := gitops.SuspendPause(ctx, kc, p); err != nil {
				return fmt.Errorf("gitops suspend: %w", err)
			}
		}

		exec := execute.New(kc, compute, p, execute.Options{
			DryRun:         executeFlags.dryRun,
			StatusCallback: savePlanCallback(executeFlags.planPath),
		})

		updated, err := exec.Run(ctx)
		if err != nil {
			fmt.Fprintf(os.Stderr, "execute error: %v\n", err)
			_ = savePlanCallback(executeFlags.planPath)(updated)
			return err
		}

		// GitOps suspend: commit the final state to Git, then hand the workload
		// back to the reconciler with git already matching the cluster.
		if executeFlags.gitops == "suspend" && !executeFlags.dryRun {
			if err := gitops.ResumeCommit(ctx, kc, updated); err != nil {
				fmt.Fprintf(os.Stderr, "gitops resume error: %v\n", err)
				_ = savePlanCallback(executeFlags.planPath)(updated)
				return err
			}
		}

		_ = savePlanCallback(executeFlags.planPath)(updated)
		printExecuteSummary(updated)
		return nil
	},
}

func savePlanCallback(path string) func(plan.Plan) error {
	return func(p plan.Plan) error {
		if err := plan.Save(p, path); err != nil {
			return fmt.Errorf("save plan status: %w", err)
		}
		return nil
	}
}

func printExecuteSummary(p plan.Plan) {
	migrated, rolled, inprog := 0, 0, 0
	for _, it := range p.Items {
		switch it.Status {
		case plan.StatusMigrated:
			migrated++
		case plan.StatusRolledBack:
			rolled++
		case plan.StatusInProgress:
			inprog++
		}
	}
	fmt.Fprintf(os.Stderr, "execute complete: %d migrated, %d rolled back, %d in-progress\n",
		migrated, rolled, inprog)
}

func init() {
	rootCmd.AddCommand(executeCmd)

	executeCmd.Flags().StringVarP(&executeFlags.planPath, "plan", "p", "plan.yaml", "Migration plan file")
	executeCmd.Flags().BoolVar(&executeFlags.dryRun, "dry-run", true, "Validate without applying changes (set to false or use --apply to run for real)")
	// --apply is the user-visible alias: "migrator execute --apply" reads naturally.
	executeCmd.Flags().BoolVarP(&executeFlags.apply, "apply", "", false, "Apply changes for real (alias for --dry-run=false)")
	executeCmd.Flags().StringVar(&executeFlags.gitops, "gitops", "", "GitOps coordination for managed workloads: suspend (pause→migrate→commit→resume) for Config Sync and Flux. [Config Sync e2e-validated; Flux implemented]")
}
