package main

import (
	"github.com/kubehub-io/kubehubcli/pkg/kubehubcli"
	"github.com/spf13/cobra"
)

func resetCmd(cfg *kubehubcli.Config) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "reset",
		Short: "Reset this node, removing all Kubernetes components (kubeadm reset equivalent)",
		Run: func(cmd *cobra.Command, args []string) {
			output, err := validatedOutputFormat()
			if err != nil {
				errorExit("%v", err)
			}
			cluster, _ := cmd.Flags().GetString("cluster")
			if cluster == "" {
				cmd.Help()
				return
			}
			opts := &kubehubcli.ResetOptions{
				ClusterName:   cluster,
				ServerURL:     cfg.Server,
				OIDCIssuerURL: cfg.Issuer,
				OIDCClientID:  cfg.ClientID,
				Token:         cfg.Token,
				Verbose:       verbose,
				DeviceMode:    deviceMode,
			}
			if err := kubehubcli.ResetNode(opts); err != nil {
				errorExit("%v", err)
			}
			if outputIsStructured(output) {
				if err := renderDocument(cmd, map[string]any{"cluster": cluster, "reset": true}, output); err != nil {
					errorExit("%v", err)
				}
			}
		},
	}
	cmd.Flags().String("cluster", "", "Cluster name (required)")
	cmd.MarkFlagRequired("cluster")
	addOutputFlag(cmd)
	return cmd
}
