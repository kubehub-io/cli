package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strings"

	v202611 "github.com/kubehub-io/kubehubcli/pkg/clientlib/v202611"
	"github.com/kubehub-io/kubehubcli/pkg/kubehubcli"
	"github.com/spf13/cobra"
)

func clusterCmd(cfg *kubehubcli.Config) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "cluster",
		Short: "Cluster operations",
	}
	cmd.AddCommand(clusterCreateCmd(cfg))
	cmd.AddCommand(clusterInfoCmd(cfg))
	cmd.AddCommand(clusterReconcileCmd(cfg))
	return cmd
}

func clusterCreateCmd(cfg *kubehubcli.Config) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "create",
		Short: "Create a cluster",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			fromJSON, _ := cmd.Flags().GetString("from-json")
			fromJSONProvided := cmd.Flags().Changed("from-json")
			name, _ := cmd.Flags().GetString("name")
			location, _ := cmd.Flags().GetString("location")
			cni, _ := cmd.Flags().GetString("cni")
			storage, _ := cmd.Flags().GetString("storage")
			managedControllers, _ := cmd.Flags().GetString("managed-controllers")

			parameterFlags := []string{"name", "location", "cni", "storage", "managed-controllers"}
			if fromJSONProvided {
				for _, flag := range parameterFlags {
					if cmd.Flags().Changed(flag) {
						return fmt.Errorf("--from-json cannot be used with --%s", flag)
					}
				}
			}

			var requestBody []byte
			if fromJSONProvided {
				var err error
				requestBody, err = os.ReadFile(fromJSON)
				if err != nil {
					return fmt.Errorf("read cluster JSON file: %w", err)
				}
				if !json.Valid(requestBody) {
					return fmt.Errorf("cluster JSON file %q does not contain valid JSON", fromJSON)
				}
			} else {
				if name == "" || location == "" {
					return fmt.Errorf("--name and --location are required unless --from-json is used")
				}
				if cni != "cilium" && cni != "flannel" {
					return fmt.Errorf("invalid --cni %q: must be cilium or flannel", cni)
				}
				if storage != "longhorn" && storage != "local-path-provisioner" {
					return fmt.Errorf("invalid --storage %q: must be longhorn or local-path-provisioner", storage)
				}

				spec := &v202611.ClusterSpec{
					Region: &location,
					Network: &v202611.Network{
						Cni: &cni,
					},
				}
				backend := v202611.StorageBackend(storage)
				spec.StorageProfile = &v202611.StorageProfile{Backend: &backend}
				if cmd.Flags().Changed("managed-controllers") {
					controllers, err := parseManagedControllerList(managedControllers)
					if err != nil {
						return fmt.Errorf("invalid --managed-controllers: %w", err)
					}
					spec.ManagedControllerProfile = &v202611.ManagedControllerProfile{
						EnabledControllers: &controllers,
					}
				}

				request := v202611.ClusterRequest{
					Metadata: &v202611.ClusterMetadata{Name: &name},
					Spec:     spec,
				}
				var err error
				requestBody, err = json.Marshal(request)
				if err != nil {
					return fmt.Errorf("encode cluster request: %w", err)
				}
			}

			ctx := context.Background()
			client, token, err := getAuthenticatedClient(ctx, cfg)
			if err != nil {
				return fmt.Errorf("authenticate: %w", err)
			}
			resp, err := client.CreateClusterWithBody(ctx, "application/json", bytes.NewReader(requestBody), withBearerToken(token))
			if err != nil {
				return fmt.Errorf("create cluster: %w", err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
				return fmt.Errorf("create cluster: %s", v202611.ParseErrorResponse(resp))
			}

			if name == "" {
				var request v202611.ClusterRequest
				_ = json.Unmarshal(requestBody, &request)
				if request.Metadata != nil && request.Metadata.Name != nil {
					name = *request.Metadata.Name
				}
			}
			if name == "" {
				_, err = fmt.Fprintln(cmd.OutOrStdout(), "Cluster created successfully")
			} else {
				_, err = fmt.Fprintf(cmd.OutOrStdout(), "Cluster %s created successfully\n", name)
			}
			return err
		},
	}
	cmd.Flags().String("name", "", "Cluster name")
	cmd.Flags().String("location", "", "Cluster location/region")
	cmd.Flags().String("cni", "cilium", "CNI plugin (cilium or flannel)")
	cmd.Flags().String("storage", "local-path-provisioner", "Storage backend (longhorn or local-path-provisioner)")
	cmd.Flags().String("managed-controllers", "", "Comma-separated managed controllers to enable")
	cmd.Flags().String("from-json", "", "Create from a JSON request file (mutually exclusive with other create flags)")
	return cmd
}

func parseManagedControllerList(value string) ([]string, error) {
	parts := strings.Split(value, ",")
	controllers := make([]string, 0, len(parts))
	for _, part := range parts {
		controller := strings.TrimSpace(part)
		if controller == "" {
			return nil, fmt.Errorf("controller names must be non-empty and comma-separated")
		}
		controllers = append(controllers, controller)
	}
	return controllers, nil
}

func clusterInfoCmd(cfg *kubehubcli.Config) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "info",
		Short: "Show cluster information",
		Run: func(cmd *cobra.Command, args []string) {
			cluster, _ := cmd.Flags().GetString("cluster")
			if cluster == "" {
				cmd.Help()
				os.Exit(1)
			}

			ctx := context.Background()

			client, token, err := getAuthenticatedClient(ctx, cfg)
			if err != nil {
				errorExit("%v", err)
			}

			authHeader := withBearerToken(token)

			resp, err := client.GetCluster(ctx, cluster, authHeader)
			if err != nil {
				errorExit("get cluster: %v", err)
			}
			defer resp.Body.Close()

			if resp.StatusCode != http.StatusOK {
				errorExit("%s", v202611.ParseErrorResponse(resp))
			}

			var clusterInfo v202611.Cluster
			if err := json.NewDecoder(resp.Body).Decode(&clusterInfo); err != nil {
				errorExit("decode response: %v", err)
			}

			slog.Info("=== Cluster Information ===")
			if clusterInfo.Metadata.Name != nil {
				slog.Info(fmt.Sprintf("Name: %s", *clusterInfo.Metadata.Name))
			}

			if clusterInfo.Spec.Region != nil {
				slog.Info(fmt.Sprintf("Region: %s", *clusterInfo.Spec.Region))
			}
			if clusterInfo.Status != nil && clusterInfo.Status.PublicDns != nil {
				slog.Info(fmt.Sprintf("Public DNS: %s", *clusterInfo.Status.PublicDns))
			}

			if clusterInfo.Spec != nil && clusterInfo.Spec.Network != nil {
				slog.Info("=== Network ===")
				if clusterInfo.Spec.Network.PodCIDR != nil {
					slog.Info(fmt.Sprintf("Pod CIDR: %s", *clusterInfo.Spec.Network.PodCIDR))
				}
				if clusterInfo.Spec.Network.ServiceCIDR != nil {
					slog.Info(fmt.Sprintf("Service CIDR: %s", *clusterInfo.Spec.Network.ServiceCIDR))
				}
			}
		},
	}
	cmd.Flags().String("cluster", "", "Cluster name (required)")
	cmd.MarkFlagRequired("cluster")
	return cmd
}

func clusterReconcileCmd(cfg *kubehubcli.Config) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "reconcile",
		Short: "Reconcile cluster state",
		Run: func(cmd *cobra.Command, args []string) {
			cluster, _ := cmd.Flags().GetString("cluster")
			if cluster == "" {
				cmd.Help()
				os.Exit(1)
			}

			ctx := context.Background()

			client, token, err := getAuthenticatedClient(ctx, cfg)
			if err != nil {
				errorExit("%v", err)
			}

			authHeader := withBearerToken(token)

			resp, err := client.GetCluster(ctx, cluster, authHeader)
			if err != nil {
				errorExit("get cluster: %v", err)
			}
			defer resp.Body.Close()

			if resp.StatusCode != http.StatusOK {
				errorExit("%s", v202611.ParseErrorResponse(resp))
			}

			var clusterInfo v202611.Cluster
			if err := json.NewDecoder(resp.Body).Decode(&clusterInfo); err != nil {
				errorExit("decode response: %v", err)
			}

			clusterRequest := v202611.ClusterRequest{
				Metadata: clusterInfo.Metadata,
				Spec:     clusterInfo.Spec,
			}

			var clusterETag string
			if clusterInfo.Metadata != nil && clusterInfo.Metadata.Etag != nil {
				clusterETag = *clusterInfo.Metadata.Etag
			}

			putResp, err := client.UpdateCluster(ctx, cluster, clusterRequest, authHeader, func(ctx context.Context, req *http.Request) error {
				if clusterETag != "" {
					req.Header.Set("If-Match", clusterETag)
				}
				return nil
			})
			if err != nil {
				errorExit("put cluster: %v", err)
			}
			defer putResp.Body.Close()

			if putResp.StatusCode != http.StatusOK && putResp.StatusCode != http.StatusNoContent {
				errorExit("%s", v202611.ParseErrorResponse(putResp))
			}

			slog.Info(fmt.Sprintf("Cluster %s reconciled successfully", cluster))
		},
	}
	cmd.Flags().String("cluster", "", "Cluster name (required)")
	cmd.MarkFlagRequired("cluster")
	return cmd
}
