package cmd

import (
	"fmt"

	"github.com/spf13/cobra"
)

// version is the agent version; overridden at build time via -ldflags.
var version = "dev"

var versionCmd = &cobra.Command{
	Use:   "version",
	Short: "Print version",
	Run: func(_ *cobra.Command, _ []string) {
		fmt.Printf("aiops-agent %s\n", version)
	},
}

func init() {
	rootCmd.AddCommand(versionCmd)
}
