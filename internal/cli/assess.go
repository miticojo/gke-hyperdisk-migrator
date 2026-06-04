package cli

import (
	"fmt"
	"os"
	"time"

	"github.com/spf13/cobra"

	"github.com/giorgioc/gke-hyperdisk-migrator/internal/assess"
	"github.com/giorgioc/gke-hyperdisk-migrator/internal/gcp"
	"github.com/giorgioc/gke-hyperdisk-migrator/internal/k8s"
	"github.com/giorgioc/gke-hyperdisk-migrator/internal/sizing"
)

var assessFlags struct {
	headroomPct     int
	metricsDays     int
	outputPath      string
	vmCapIOPS       int64
	vmCapThroughput int64
}

var assessCmd = &cobra.Command{
	Use:   "assess",
	Short: "Read-only inventory and performance sizing of PVCs",
	Long: `Build a read-only inventory of cluster PVCs, correlate each with its
Compute Engine disk, classify its migration strategy, and size performance
requirements from Cloud Monitoring data (14-day lookback by default).

Output is a YAML inventory file that feeds the "plan" command.
No writes to the cluster or cloud APIs.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		verbosePrint("assessing cluster %s in project %s/%s", rootFlags.cluster, rootFlags.project, rootFlags.location)

		ctx := cmd.Context()

		kc, err := k8s.NewFromKubeconfig(rootFlags.kubeCtx)
		if err != nil {
			return fmt.Errorf("k8s client: %w", err)
		}

		compute, err := gcp.NewCompute(ctx, rootFlags.project)
		if err != nil {
			return fmt.Errorf("compute client: %w", err)
		}
		defer compute.Close()

		metrics, err := gcp.NewMetrics(ctx, rootFlags.project)
		if err != nil {
			return fmt.Errorf("monitoring client: %w", err)
		}
		defer metrics.Close()

		vmCap := sizing.VMCap{IOPS: assessFlags.vmCapIOPS, ThroughputMiBps: assessFlags.vmCapThroughput}
		if assessFlags.vmCapIOPS == 0 && assessFlags.vmCapThroughput == 0 {
			verbosePrint("no --vm-cap set; sizing will not clamp to per-VM limits")
		}

		opts := assess.Options{
			Cluster:       rootFlags.cluster,
			Project:       rootFlags.project,
			Location:      rootFlags.location,
			Namespace:     rootFlags.namespace,
			HeadroomPct:   assessFlags.headroomPct,
			MetricsWindow: time.Duration(assessFlags.metricsDays) * 24 * time.Hour,
			TargetVMCap:   vmCap,
		}

		inv, err := assess.Run(ctx, kc, compute, metrics, opts)
		if err != nil {
			return fmt.Errorf("assess: %w", err)
		}

		outPath := assessFlags.outputPath
		data, err := inv.MarshalYAML()
		if err != nil {
			return fmt.Errorf("marshal inventory: %w", err)
		}
		if err := os.WriteFile(outPath, data, 0o644); err != nil {
			return fmt.Errorf("write inventory %s: %w", outPath, err)
		}

		fmt.Fprintf(os.Stderr, "wrote inventory (%d volumes) to %s\n", len(inv.Volumes), outPath)
		return nil
	},
}

func init() {
	rootCmd.AddCommand(assessCmd)

	assessCmd.Flags().IntVar(&assessFlags.headroomPct, "headroom", 30, "Headroom percentage over peak observed")
	assessCmd.Flags().IntVar(&assessFlags.metricsDays, "metrics-days", 14, "Cloud Monitoring lookback window in days")
	assessCmd.Flags().StringVarP(&assessFlags.outputPath, "output", "o", "inventory.yaml", "Output inventory file path")
	assessCmd.Flags().Int64Var(&assessFlags.vmCapIOPS, "vm-cap-iops", 0, "Per-VM IOPS ceiling on target N4 (0 = unconstrained)")
	assessCmd.Flags().Int64Var(&assessFlags.vmCapThroughput, "vm-cap-throughput", 0, "Per-VM throughput ceiling on target N4 (0 = unconstrained)")
}
