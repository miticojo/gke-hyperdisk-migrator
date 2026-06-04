// Package cli wires the migrator commands via cobra. All seven subcommands from
// docs/design.md §3 are registered on the root command.
package cli

import (
	"context"
	"fmt"
	"os"
	"os/signal"

	"github.com/spf13/cobra"
	"github.com/spf13/viper"
)

var rootFlags struct {
	project   string
	cluster   string
	location  string
	kubeCtx   string
	namespace string
	verbose   bool
}

var cfgFile string

// rootCmd is the top-level "migrator" command.
var rootCmd = &cobra.Command{
	Use:   "migrator",
	Short: "GKE PD → Hyperdisk Migrator",
	Long: `Automate the non-destructive migration of GKE workloads from Persistent
Disk (N2/N2D nodes) to Hyperdisk (N4/N4D/N4A nodes).

Read-only commands (assess, plan, verify) can be run in production with zero risk.
Writing commands (execute, tune, rollback, cleanup) require --apply and are gated.`,
	PersistentPreRunE: func(cmd *cobra.Command, args []string) error {
		viper.AutomaticEnv()
		viper.SetEnvPrefix("MIGRATOR")
		return nil
	},
	RunE: func(cmd *cobra.Command, args []string) error {
		return cmd.Help()
	},
}

// Execute is the entry point called by main.
func Execute() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
	defer cancel()

	if err := rootCmd.ExecuteContext(ctx); err != nil {
		os.Exit(1)
	}
}

func init() {
	cobra.OnInitialize(initConfig)

	rootCmd.PersistentFlags().StringVar(&rootFlags.project, "project", "", "GCP project ID (required)")
	rootCmd.PersistentFlags().StringVar(&rootFlags.cluster, "cluster", "", "GKE cluster name (required)")
	rootCmd.PersistentFlags().StringVar(&rootFlags.location, "location", "", "GKE cluster location (zone or region)")
	rootCmd.PersistentFlags().StringVar(&rootFlags.kubeCtx, "kube-context", "", "Kubernetes context (default: current)")
	rootCmd.PersistentFlags().StringVarP(&rootFlags.namespace, "namespace", "n", "", "Kubernetes namespace (default: all)")
	rootCmd.PersistentFlags().BoolVarP(&rootFlags.verbose, "verbose", "v", false, "Verbose output")

	rootCmd.MarkPersistentFlagRequired("project")
	rootCmd.MarkPersistentFlagRequired("cluster")
}

func initConfig() {
	if cfgFile != "" {
		viper.SetConfigFile(cfgFile)
	} else {
		viper.AddConfigPath(".")
		viper.AddConfigPath("$HOME/.migrator")
		viper.SetConfigName("migrator")
		viper.SetConfigType("yaml")
	}

	viper.AutomaticEnv()
	viper.SetEnvPrefix("MIGRATOR")

	if err := viper.ReadInConfig(); err != nil {
		if _, ok := err.(viper.ConfigFileNotFoundError); !ok {
			fmt.Fprintf(os.Stderr, "error reading config: %v\n", err)
		}
	}
}

func verbosePrint(format string, args ...any) {
	if rootFlags.verbose {
		fmt.Fprintf(os.Stderr, format+"\n", args...)
	}
}
