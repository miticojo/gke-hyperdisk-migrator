// SPDX-License-Identifier: Apache-2.0
package cli

import (
	"fmt"
	"os"

	"github.com/spf13/cobra"

	"github.com/miticojo/gke-hyperdisk-migrator/internal/cleanup"
	"github.com/miticojo/gke-hyperdisk-migrator/internal/gcp"
	"github.com/miticojo/gke-hyperdisk-migrator/internal/k8s"
	"github.com/miticojo/gke-hyperdisk-migrator/internal/plan"
)

var cleanupFlags struct {
	planPath string
	dryRun   bool
	force    bool
}

var cleanupCmd = &cobra.Command{
	Use:   "cleanup",
	Short: "Delete source disks and snapshots after successful migration",
	Long: `Remove the source Persistent Disk and pre-migration snapshot for
migrated workloads. Only applicable to items in StatusVerified.

This is an explicit, gated step: the source disk is intentionally preserved
until the operator confirms the migration. Reversal is no longer possible
once source data is deleted.

Requires --force to proceed without confirmation.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		ctx := cmd.Context()

		p, err := plan.Load(cleanupFlags.planPath)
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

		if !cleanupFlags.force && !cleanupFlags.dryRun {
			fmt.Fprintf(os.Stderr, "WARNING: cleanup will delete source disks and snapshots. Use --force to proceed.\n")
			return fmt.Errorf("aborted: use --force to confirm")
		}

		updated, results, err := cleanup.Run(ctx, kc, compute, p, cleanup.Options{
			DryRun: cleanupFlags.dryRun,
			Force:  cleanupFlags.force,
		})
		if err != nil {
			fmt.Fprintf(os.Stderr, "cleanup error: %v\n", err)
		}

		_ = plan.Save(updated, cleanupFlags.planPath)

		cleaned, skipped, failed := 0, 0, 0
		for _, r := range results {
			if r.Error != "" {
				failed++
				fmt.Fprintf(os.Stderr, "✗ %s/%s: %s\n", r.Item.Namespace, r.Item.PVC, r.Error)
			} else if r.Skipped {
				skipped++
			} else {
				cleaned++
				fmt.Fprintf(os.Stderr, "✓ %s/%s cleaned (disk=%v snapshot=%v)\n",
					r.Item.Namespace, r.Item.PVC, r.DiskDeleted, r.SnapshotDeleted)
			}
		}
		fmt.Fprintf(os.Stderr, "cleanup: %d cleaned, %d skipped, %d failed\n", cleaned, skipped, failed)
		if err != nil {
			os.Exit(1)
		}
		return nil
	},
}

func init() {
	rootCmd.AddCommand(cleanupCmd)

	cleanupCmd.Flags().StringVarP(&cleanupFlags.planPath, "plan", "p", "plan.yaml", "Migration plan file")
	cleanupCmd.Flags().BoolVar(&cleanupFlags.dryRun, "dry-run", true, "Validate without applying changes")
	cleanupCmd.Flags().BoolVar(&cleanupFlags.force, "force", false, "Skip confirmation prompt")
}
