package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"os"

	v202611 "github.com/kubehub-io/kubehubcli/pkg/clientlib/v202611"
	"github.com/kubehub-io/kubehubcli/pkg/kubehubcli"
	"github.com/spf13/cobra"
)

func destroyCmd(cfg *kubehubcli.Config) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "destroy",
		Short: "Reset this node and delete the cluster",
		Long: `Reset this node (removing all Kubernetes components) and delete the cluster from the API.

This is a destructive operation that will:
  - Remove all Kubernetes data and binaries from this host
  - Delete the node from the cluster
  - Delete the cluster itself
  - All workloads running on this node will be terminated.`,
		Run: func(cmd *cobra.Command, args []string) {
			output, err := validatedOutputFormat()
			if err != nil {
				errorExit("%v", err)
			}
			cluster, _ := cmd.Flags().GetString("cluster")
			if cluster == "" {
				errorExit("--cluster is required")
			}

			ctx := context.Background()

			client, token, err := getAuthenticatedClient(ctx, cfg)
			if err != nil {
				errorExit("%v", err)
			}

			authHeader := withBearerToken(token)

			getResp, err := client.GetCluster(ctx, cluster, authHeader)
			if err != nil {
				errorExit("get cluster: %v", err)
			}

			var clusterInfo v202611.Cluster
			if getResp.StatusCode == http.StatusOK {
				if err := json.NewDecoder(getResp.Body).Decode(&clusterInfo); err != nil {
					getResp.Body.Close()
					errorExit("decode cluster: %v", err)
				}
				getResp.Body.Close()
			} else {
				getResp.Body.Close()
				errorExit("cluster %s not found", cluster)
			}

			listResp, err := client.ListNodes(ctx, cluster, authHeader)
			if err != nil {
				errorExit("list nodes: %v", err)
			}

			var nodes []v202611.Node
			if listResp.StatusCode == http.StatusOK {
				if err := json.NewDecoder(listResp.Body).Decode(&nodes); err != nil {
					listResp.Body.Close()
					errorExit("decode nodes: %v", err)
				}
				listResp.Body.Close()
			} else {
				nonOKStatus := listResp.StatusCode
				errMsg := v202611.ParseErrorResponse(listResp)
				listResp.Body.Close()
				errorExit("list nodes failed (status %d): %s", nonOKStatus, errMsg)
			}

			hostname, _ := os.Hostname()

			var currentFound bool
			var otherNodeNames []string
			for _, n := range nodes {
				name := ""
				if n.Metadata != nil && n.Metadata.Name != nil {
					name = *n.Metadata.Name
				}
				if name == hostname {
					currentFound = true
				} else {
					otherNodeNames = append(otherNodeNames, name)
				}
			}

			if !currentFound {
				otherStr := ""
				for i, n := range otherNodeNames {
					if i > 0 {
						otherStr += ","
					}
					otherStr += n
				}
				errorExit("delete node %s from cluster before destroy cluster.", otherStr)
			}

			if len(otherNodeNames) > 0 {
				otherStr := ""
				for i, n := range otherNodeNames {
					if i > 0 {
						otherStr += ","
					}
					otherStr += n
				}
				errorExit("cannot delete cluster while other nodes (%s) exists, you need reset those nodes first.", otherStr)
			}

			resetOpts := &kubehubcli.ResetOptions{
				ClusterName:   cluster,
				ServerURL:     cfg.Server,
				OIDCIssuerURL: cfg.Issuer,
				OIDCClientID:  cfg.ClientID,
				Token:         cfg.Token,
				Verbose:       verbose,
				DeviceMode:    deviceMode,
			}
			if err := kubehubcli.ResetNode(resetOpts); err != nil {
				errorExit("reset node: %v", err)
			}

			var clusterETag string
			if clusterInfo.Metadata != nil && clusterInfo.Metadata.Etag != nil {
				clusterETag = *clusterInfo.Metadata.Etag
			}

			slog.Info(fmt.Sprintf("--- Deleting cluster %s ---", cluster))
			deleteResp, err := client.DeleteCluster(ctx, cluster, &v202611.DeleteClusterParams{
				IfMatch: clusterETag,
			}, authHeader)
			if err != nil {
				errorExit("delete cluster request: %v", err)
			}
			deleteResp.Body.Close()
			if deleteResp.StatusCode == http.StatusOK || deleteResp.StatusCode == http.StatusNoContent {
				slog.Info("  Cluster deleted")
			} else {
				errorExit("delete cluster: %s", v202611.ParseErrorResponse(deleteResp))
			}

			slog.Info("Cluster destroyed.")
			if outputIsStructured(output) {
				result := map[string]any{"cluster": cluster, "destroyed": true}
				if dns := clusterPublicDNSOf(&clusterInfo); dns != "" {
					result["publicDns"] = dns
				}
				if err := renderDocument(cmd, result, output); err != nil {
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
