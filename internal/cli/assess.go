// SPDX-License-Identifier: Apache-2.0
package cli

import (
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/miticojo/gke-hyperdisk-migrator/internal/assess"
	"github.com/miticojo/gke-hyperdisk-migrator/internal/gcp"
	"github.com/miticojo/gke-hyperdisk-migrator/internal/inventory"
	"github.com/miticojo/gke-hyperdisk-migrator/internal/k8s"
	"github.com/miticojo/gke-hyperdisk-migrator/internal/sizing"
)

var assessFlags struct {
	headroomPct     int
	metricsDays     int
	outputPath      string
	reportPath      string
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
		defer func() { _ = compute.Close() }()

		metrics, err := gcp.NewMetrics(ctx, rootFlags.project)
		if err != nil {
			return fmt.Errorf("monitoring client: %w", err)
		}
		defer func() { _ = metrics.Close() }()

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
		if err := os.WriteFile(outPath, data, 0o600); err != nil {
			return fmt.Errorf("write inventory %s: %w", outPath, err)
		}

		// Write optional human-readable report.
		if assessFlags.reportPath != "" {
			report := buildAssessReport(inv)
			if err := os.WriteFile(assessFlags.reportPath, []byte(report), 0o600); err != nil {
				return fmt.Errorf("write report %s: %w", assessFlags.reportPath, err)
			}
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
	assessCmd.Flags().StringVar(&assessFlags.reportPath, "report", "", "Optional human-readable report output path")
}

// buildAssessReport generates a human-readable summary from the inventory.
func buildAssessReport(inv inventory.Inventory) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Cluster:  %s\n", inv.Cluster)
	fmt.Fprintf(&b, "Project:  %s\n", inv.Project)
	fmt.Fprintf(&b, "Location: %s\n", inv.Location)
	fmt.Fprintf(&b, "Generated: %s\n\n", inv.GeneratedAt.Format(time.RFC3339))

	high, low, hyper := 0, 0, 0
	for _, v := range inv.Volumes {
		switch v.Sizing.Confidence {
		case sizing.ConfidenceHigh:
			high++
		case sizing.ConfidenceLow:
			low++
		}
		if v.Source.AlreadyHyperdisk {
			hyper++
		}
	}

	fmt.Fprintf(&b, "Volumes: %d total (%d already Hyperdisk)\n", len(inv.Volumes), hyper)
	fmt.Fprintf(&b, "Sizing confidence: %d high, %d low\n\n", high, low)

	fmt.Fprintf(&b, "%-40s %-12s %-20s %s\n", "PVC", "Disk Type", "Size", "Confidence")
	fmt.Fprintf(&b, "%-40s %-12s %-20s %s\n", "----", "---------", "----", "----------")
	for _, v := range inv.Volumes {
		size := fmt.Sprintf("%d GiB", v.Source.SizeGi)
		conf := v.Sizing.Confidence
		if conf == "" {
			conf = "n/a"
		} else if v.Source.AlreadyHyperdisk {
			conf = "already-hd"
		}
		fmt.Fprintf(&b, "%-40s %-12s %-20s %s\n", v.Namespace+"/"+v.PVC, v.Source.Type, size, conf)
		if v.Sizing.Confidence == sizing.ConfidenceLow && !v.Source.AlreadyHyperdisk {
			fmt.Fprintf(&b, "  ⚠ low confidence — manual review suggested\n")
		}
	}

	fmt.Fprintf(&b, "\nSizing key: high=based on Monitoring data, low=no/bursty data, baseline used\n")
	return b.String()
}
