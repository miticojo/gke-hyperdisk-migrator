// SPDX-License-Identifier: Apache-2.0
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
		viper.SetEnvPrefix("MIGRATOR")
		viper.AutomaticEnv()

		// Bind persistent flags to viper so env vars (MIGRATOR_PROJECT etc.)
		// and config file values override or fill in for missing flags.
		resolveViperFlags(cmd)

		// Resolve struct values from viper (env > flag > config).
		if v := viper.GetString("project"); v != "" {
			rootFlags.project = v
		}
		if v := viper.GetString("cluster"); v != "" {
			rootFlags.cluster = v
		}
		if v := viper.GetString("location"); v != "" {
			rootFlags.location = v
		}
		if v := viper.GetString("kube-context"); v != "" {
			rootFlags.kubeCtx = v
		}
		if v := viper.GetString("namespace"); v != "" {
			rootFlags.namespace = v
		}

		// Validate required settings AFTER viper resolution so env vars
		// (MIGRATOR_PROJECT / MIGRATOR_CLUSTER) and config-file values satisfy
		// them — cobra's MarkFlagRequired would fire before this resolution and
		// reject env-only invocations, so we enforce it manually here.
		// Skip the check for help/completion subcommands.
		if cmd.Name() == "help" || cmd.Name() == "completion" || cmd.Name() == "version" {
			return nil
		}
		var missing []string
		if rootFlags.project == "" {
			missing = append(missing, "project (or MIGRATOR_PROJECT)")
		}
		if rootFlags.cluster == "" {
			missing = append(missing, "cluster (or MIGRATOR_CLUSTER)")
		}
		if len(missing) > 0 {
			return fmt.Errorf("missing required setting(s): %v", missing)
		}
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
	// project/cluster are required but enforced manually in PersistentPreRunE
	// (after viper resolution) so MIGRATOR_PROJECT / MIGRATOR_CLUSTER env vars
	// and config-file values can satisfy them.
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
		// Only surface config errors when the user explicitly pointed at a file
		// with --config. During auto-discovery a malformed or non-config file on
		// the search path (e.g. an unrelated "migrator" file in CWD) must not
		// emit a scary error — it is simply "no usable config".
		if cfgFile != "" {
			fmt.Fprintf(os.Stderr, "error reading config %s: %v\n", cfgFile, err)
		}
	}
}

// resolveViperFlags binds persistent flags to viper so env and config file
// values can fill in when flags are not provided on the command line.
func resolveViperFlags(cmd *cobra.Command) {
	for _, name := range []string{"project", "cluster", "location", "kube-context", "namespace"} {
		if f := cmd.PersistentFlags().Lookup(name); f != nil {
			_ = viper.BindPFlag(name, f)
		}
	}
}

func verbosePrint(format string, args ...any) {
	if rootFlags.verbose {
		fmt.Fprintf(os.Stderr, format+"\n", args...)
	}
}
