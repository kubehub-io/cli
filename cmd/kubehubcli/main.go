package main

import (
	"os"

	"github.com/kubehub-io/kubehubcli/pkg/kubehubcli"
	"github.com/spf13/cobra"
)

var version = "dev"

var verbose bool
var autoYes bool
var acceptAll bool
var deviceMode bool
var tokenValue string

func main() {
	cfg, err := kubehubcli.LoadConfig()
	if err != nil {
		errorExit("loading config: %v", err)
	}

	rootCmd := &cobra.Command{
		Use:     "kubehubcli",
		Short:   "Kubehub command line utility to operate clusters/nodes.",
		Version: version,
		PersistentPreRun: func(cmd *cobra.Command, args []string) {
			kubehubcli.SetAutoAccept(autoYes || acceptAll)
			cfg.Token = tokenValue
		},
	}
	rootCmd.PersistentFlags().BoolVarP(&verbose, "verbose", "v", false, "verbose output")
	rootCmd.PersistentFlags().BoolVarP(&autoYes, "yes", "y", false, "skip all confirmation prompts")
	rootCmd.PersistentFlags().BoolVar(&acceptAll, "accept-all", false, "skip all confirmation prompts (same as --yes)")
	rootCmd.PersistentFlags().BoolVar(&deviceMode, "device-mode", false, "force OAuth2 device authorization flow instead of opening a browser")
	rootCmd.PersistentFlags().StringVar(&tokenValue, "token", "", "Pass a bearer token directly (skips OAuth2 authentication)")
	rootCmd.AddCommand(setupCmd(cfg))
	rootCmd.AddCommand(resetCmd(cfg))
	rootCmd.AddCommand(destroyCmd(cfg))
	rootCmd.AddCommand(inspectCmd())
	rootCmd.AddCommand(serverInfoCmd(cfg))
	rootCmd.AddCommand(clusterCmd(cfg))
	rootCmd.AddCommand(nodeCmd(cfg))

	if err := rootCmd.Execute(); err != nil {
		os.Exit(1)
	}
}
