// SPDX-License-Identifier: Apache-2.0
package cli

import (
	"fmt"
	"runtime"

	"github.com/spf13/cobra"
)

// Build metadata, injected at build time via -ldflags:
//
//	-X github.com/miticojo/gke-hyperdisk-migrator/internal/cli.version=v0.1.0
//	-X github.com/miticojo/gke-hyperdisk-migrator/internal/cli.commit=<sha>
//	-X github.com/miticojo/gke-hyperdisk-migrator/internal/cli.date=<iso8601>
var (
	version = "dev"
	commit  = "none"
	date    = "unknown"
)

// VersionString returns a one-line human-readable build identifier.
func VersionString() string {
	return fmt.Sprintf("migrator %s (commit %s, built %s, %s/%s, %s)",
		version, commit, date, runtime.GOOS, runtime.GOARCH, runtime.Version())
}

var versionCmd = &cobra.Command{
	Use:   "version",
	Short: "Print version, commit and build information",
	RunE: func(cmd *cobra.Command, args []string) error {
		_, _ = fmt.Fprintln(cmd.OutOrStdout(), VersionString())
		return nil
	},
}

func init() {
	rootCmd.AddCommand(versionCmd)
	rootCmd.Version = version
	rootCmd.SetVersionTemplate("{{.Version}}\n")
}
