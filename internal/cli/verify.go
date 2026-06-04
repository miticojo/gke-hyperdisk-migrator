// SPDX-License-Identifier: Apache-2.0
package cli

import (
	"fmt"
	"os"

	"github.com/spf13/cobra"

	"github.com/miticojo/gke-hyperdisk-migrator/internal/gcp"
	"github.com/miticojo/gke-hyperdisk-migrator/internal/k8s"
	"github.com/miticojo/gke-hyperdisk-migrator/internal/plan"
	"github.com/miticojo/gke-hyperdisk-migrator/internal/verify"
)

var verifyFlags struct {
	planPath   string
	healthHook string
}

var verifyCmd = &cobra.Command{
	Use:   "verify",
	Short: "Post-migration verification of pod, attach, disk type, and health",
	Long: `Verify that migrated workloads are running on the target node pool with
the correct disk type and expected performance.

Checks:
  1. Pod is Running on the target node pool
  2. SuccessfulAttachVolume event was recorded
  3. Backing disk is a Hyperdisk type
  4. Optional health hook passes (--health-hook)

Read-only: no mutations to the cluster or cloud.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		ctx := cmd.Context()

		p, err := plan.Load(verifyFlags.planPath)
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

		updated, results, err := verify.Run(ctx, kc, compute, p, verify.Options{
			HealthHook: verifyFlags.healthHook,
		})
		if err != nil {
			fmt.Fprintf(os.Stderr, "verify error: %v\n", err)
		}

		// Save updated plan status.
		_ = plan.Save(updated, verifyFlags.planPath)

		// Print results.
		passed, failed := 0, 0
		for _, r := range results {
			if r.Passed {
				passed++
				fmt.Fprintf(os.Stderr, "✓ %s/%s passed\n", r.Item.Namespace, r.Item.PVC)
			} else {
				failed++
				fmt.Fprintf(os.Stderr, "✗ %s/%s failed:\n", r.Item.Namespace, r.Item.PVC)
				for _, e := range r.Errors {
					fmt.Fprintf(os.Stderr, "    - %s\n", e)
				}
			}
		}
		fmt.Fprintf(os.Stderr, "verify: %d passed, %d failed\n", passed, failed)
		if failed > 0 {
			os.Exit(1)
		}
		return nil
	},
}

func init() {
	rootCmd.AddCommand(verifyCmd)

	verifyCmd.Flags().StringVarP(&verifyFlags.planPath, "plan", "p", "plan.yaml", "Migration plan file")
	verifyCmd.Flags().StringVar(&verifyFlags.healthHook, "health-hook", "", "Health check command to run post-migration")
}
