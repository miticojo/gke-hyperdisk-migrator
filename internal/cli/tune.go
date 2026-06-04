// SPDX-License-Identifier: Apache-2.0
package cli

import (
	"fmt"
	"os"

	"github.com/spf13/cobra"

	"github.com/miticojo/gke-hyperdisk-migrator/internal/k8s"
	"github.com/miticojo/gke-hyperdisk-migrator/internal/tune"
)

var tuneFlags struct {
	pvc        string
	namespace  string
	tier       string
	vacName    string
	iops       int64
	throughput int64
	dryRun     bool
	createVAC  bool
}

var tuneCmd = &cobra.Command{
	Use:   "tune",
	Short: "Adjust performance of a bound PVC via VolumeAttributesClass (online)",
	Long: `Change the volumeAttributesClassName on a bound PVC to tune IOPS/throughput
without downtime (ModifyVolume). Use both to reconcile disks that exited convert
with default performance and for day-2 re-sizing after monitoring shows drift.

Requires a VolumeAttributesClass name (--vac) or a performance tier (--tier)
with the silver/gold/platinum profile.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		ctx := cmd.Context()

		vacName := tuneFlags.vacName
		if vacName == "" && tuneFlags.tier != "" {
			vacName = "vac-" + tuneFlags.tier
		}
		if vacName == "" {
			return fmt.Errorf("either --vac or --tier must be specified")
		}

		kc, err := k8s.NewFromKubeconfig(rootFlags.kubeCtx)
		if err != nil {
			return fmt.Errorf("k8s client: %w", err)
		}

		ns := tuneFlags.namespace
		if ns == "" {
			ns = rootFlags.namespace
		}
		if ns == "" {
			ns = "default"
		}

		if tuneFlags.createVAC && tuneFlags.iops > 0 {
			if err := tune.EnsureVAC(ctx, kc, vacName, tuneFlags.iops, tuneFlags.throughput, tune.Options{DryRun: tuneFlags.dryRun}); err != nil {
				return fmt.Errorf("ensure vac: %w", err)
			}
			if tuneFlags.dryRun {
				fmt.Fprintf(os.Stderr, "[dry-run] would create VAC %s with %d IOPS / %d MiB/s\n", vacName, tuneFlags.iops, tuneFlags.throughput)
			}
		}

		if err := tune.Run(ctx, kc, ns, tuneFlags.pvc, vacName, tune.Options{DryRun: tuneFlags.dryRun}); err != nil {
			return fmt.Errorf("tune: %w", err)
		}

		if tuneFlags.dryRun {
			fmt.Fprintf(os.Stderr, "[dry-run] would tune PVC %s/%s to VAC %s\n", ns, tuneFlags.pvc, vacName)
		} else {
			fmt.Fprintf(os.Stderr, "tuned PVC %s/%s to VAC %s\n", ns, tuneFlags.pvc, vacName)
		}
		return nil
	},
}

func init() {
	rootCmd.AddCommand(tuneCmd)

	tuneCmd.Flags().StringVarP(&tuneFlags.pvc, "pvc", "p", "", "PVC name to tune (required)")
	tuneCmd.Flags().StringVarP(&tuneFlags.namespace, "namespace", "n", "", "PVC namespace (default: from global --namespace or 'default')")
	tuneCmd.Flags().StringVar(&tuneFlags.tier, "tier", "", "Performance tier: silver|gold|platinum")
	tuneCmd.Flags().StringVar(&tuneFlags.vacName, "vac", "", "VolumeAttributesClass name (overrides --tier)")
	tuneCmd.Flags().Int64Var(&tuneFlags.iops, "iops", 0, "IOPS for VAC creation")
	tuneCmd.Flags().Int64Var(&tuneFlags.throughput, "throughput", 0, "Throughput MiB/s for VAC creation")
	tuneCmd.Flags().BoolVar(&tuneFlags.createVAC, "create-vac", true, "Create VAC if it does not exist")
	tuneCmd.Flags().BoolVar(&tuneFlags.dryRun, "dry-run", true, "Validate without applying changes")
	_ = tuneCmd.MarkFlagRequired("pvc")
}
