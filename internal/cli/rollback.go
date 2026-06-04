// SPDX-License-Identifier: Apache-2.0
package cli

import (
	"fmt"
	"os"

	"github.com/spf13/cobra"

	"github.com/miticojo/gke-hyperdisk-migrator/internal/gcp"
	"github.com/miticojo/gke-hyperdisk-migrator/internal/k8s"
	"github.com/miticojo/gke-hyperdisk-migrator/internal/plan"
	"github.com/miticojo/gke-hyperdisk-migrator/internal/rollback"
)

var rollbackFlags struct {
	planPath string
	dryRun   bool
}

var rollbackCmd = &cobra.Command{
	Use:   "rollback",
	Short: "Roll back a migration: reattach source PVC or restore from snapshot",
	Long: `Revert migrated workloads to their original Persistent Disk.

- Copy-Migrate: repoint the workload back to the original PVC (still alive).
- Convert: restore the disk from the mandatory pre-conversion snapshot.
- Operator-managed: switchover back to the old member (not yet implemented).

The source disk is never touched by the migrator until cleanup, making rollback
safe and fast.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		ctx := cmd.Context()

		p, err := plan.Load(rollbackFlags.planPath)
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

		updated, err := rollback.Run(ctx, kc, compute, p, rollback.Options{
			DryRun: rollbackFlags.dryRun,
		})
		if err != nil {
			fmt.Fprintf(os.Stderr, "rollback error: %v\n", err)
		}

		_ = plan.Save(updated, rollbackFlags.planPath)

		rolled := 0
		for _, it := range updated.Items {
			if it.Status == plan.StatusRolledBack {
				rolled++
			}
		}
		fmt.Fprintf(os.Stderr, "rollback complete: %d items rolled back\n", rolled)
		if err != nil {
			os.Exit(1)
		}
		return nil
	},
}

func init() {
	rootCmd.AddCommand(rollbackCmd)

	rollbackCmd.Flags().StringVarP(&rollbackFlags.planPath, "plan", "p", "plan.yaml", "Migration plan file")
	rollbackCmd.Flags().BoolVar(&rollbackFlags.dryRun, "dry-run", true, "Validate without applying changes")
}
