package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	v202611 "github.com/kubehub-io/kubehubcli/pkg/clientlib/v202611"
	"github.com/kubehub-io/kubehubcli/pkg/kubehubcli"
	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"
)

// clusterPollInterval is how often --wait polls for status.publicDns.
// It is a variable so tests can poll fast instead of really sleeping.
var clusterPollInterval = 10 * time.Second

const clusterOutputFlagHelp = "Output format (text|json|yaml); json/yaml emits only the Cluster document in API wire format (canonical field: status.publicDns) to stdout, logs go to stderr, e.g. 'kubehubcli cluster create -o json ... | jq -r .status.publicDns'"

const clusterWaitFlagHelp = "Wait until status.publicDns is populated, polling every 10s, e.g. 'kubehubcli cluster create --wait -o json ... | jq -r .status.publicDns'"

func validateClusterOutput(output string) error {
	switch output {
	case "text", "json", "yaml":
		return nil
	default:
		return fmt.Errorf("invalid --output %q: must be text, json, or yaml", output)
	}
}

func clusterOutputIsStructured(output string) bool {
	return output == "json" || output == "yaml"
}

func validateClusterWait(wait bool, timeout time.Duration) error {
	if wait && timeout <= 0 {
		return fmt.Errorf("--wait-timeout must be positive when --wait is set")
	}
	return nil
}

func clusterNameOf(cluster *v202611.Cluster) string {
	if cluster != nil && cluster.Metadata != nil && cluster.Metadata.Name != nil {
		return *cluster.Metadata.Name
	}
	return ""
}

func clusterPublicDNSOf(cluster *v202611.Cluster) string {
	if cluster != nil && cluster.Status != nil && cluster.Status.PublicDns != nil {
		return *cluster.Status.PublicDns
	}
	return ""
}

func clusterStateOf(cluster *v202611.Cluster) string {
	if cluster != nil && cluster.Status != nil && cluster.Status.State != nil {
		return *cluster.Status.State
	}
	return ""
}

// renderClusterObject writes cluster in json/yaml API wire format. Routing
// YAML through JSON preserves canonical wire keys such as publicDns, which
// yaml.v3 would otherwise derive from Go field names (publicdns).
func renderClusterObject(cmd *cobra.Command, cluster v202611.Cluster, output string) error {
	switch output {
	case "text":
		return nil
	case "json":
		data, err := json.MarshalIndent(cluster, "", "  ")
		if err != nil {
			return fmt.Errorf("format cluster as json: %w", err)
		}
		_, err = fmt.Fprintln(cmd.OutOrStdout(), string(data))
		return err
	case "yaml":
		data, err := json.Marshal(cluster)
		if err != nil {
			return fmt.Errorf("format cluster as yaml: %w", err)
		}
		var document any
		if err := json.Unmarshal(data, &document); err != nil {
			return fmt.Errorf("format cluster as yaml: %w", err)
		}
		data, err = yaml.Marshal(document)
		if err != nil {
			return fmt.Errorf("format cluster as yaml: %w", err)
		}
		_, err = cmd.OutOrStdout().Write(data)
		return err
	default:
		return fmt.Errorf("invalid --output %q: must be text, json, or yaml", output)
	}
}

func getClusterByName(ctx context.Context, client *v202611.Client, name string, authHeader v202611.RequestEditorFn) (v202611.Cluster, error) {
	resp, err := client.GetCluster(ctx, name, authHeader)
	if err != nil {
		return v202611.Cluster{}, fmt.Errorf("get cluster %q: %w", name, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return v202611.Cluster{}, fmt.Errorf("get cluster %q: %s", name, v202611.ParseErrorResponse(resp))
	}
	var cluster v202611.Cluster
	if err := json.NewDecoder(resp.Body).Decode(&cluster); err != nil {
		return v202611.Cluster{}, fmt.Errorf("decode cluster %q: %w", name, err)
	}
	return cluster, nil
}

func waitForClusterPublicDNS(ctx context.Context, client *v202611.Client, name string, initial v202611.Cluster, timeout time.Duration, authHeader v202611.RequestEditorFn) (v202611.Cluster, error) {
	if timeout <= 0 {
		return initial, fmt.Errorf("--wait-timeout must be positive when --wait is set")
	}
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	timeoutErr := func(current *v202611.Cluster) error {
		return fmt.Errorf("timed out waiting for cluster %q public DNS after %s: last known state=%q publicDns=%q", name, timeout, clusterStateOf(current), clusterPublicDNSOf(current))
	}

	current := initial
	attempt := 0
	for clusterPublicDNSOf(&current) == "" {
		attempt++
		slog.Info("waiting for cluster public DNS", "cluster", name, "attempt", attempt, "state", clusterStateOf(&current), "publicDns", clusterPublicDNSOf(&current))
		select {
		case <-waitCtx.Done():
			return current, timeoutErr(&current)
		default:
		}

		next, err := getClusterByName(waitCtx, client, name, authHeader)
		if err != nil {
			if waitCtx.Err() != nil {
				return current, timeoutErr(&current)
			}
			slog.Warn("failed to get cluster while waiting for public DNS", "cluster", name, "attempt", attempt, "error", err)
		} else {
			current = next
			if clusterPublicDNSOf(&current) != "" {
				slog.Info("cluster public DNS is ready", "cluster", name, "publicDns", clusterPublicDNSOf(&current))
				break
			}
		}

		timer := time.NewTimer(clusterPollInterval)
		select {
		case <-waitCtx.Done():
			timer.Stop()
			return current, timeoutErr(&current)
		case <-timer.C:
		}
	}
	return current, nil
}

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
		// Keep stdout clean for -o json/yaml pipelines even on error:
		// cobra would otherwise print usage to stdout.
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			output, _ := cmd.Flags().GetString("output")
			if err := validateClusterOutput(output); err != nil {
				return err
			}
			wait, _ := cmd.Flags().GetBool("wait")
			waitTimeout, _ := cmd.Flags().GetDuration("wait-timeout")
			if err := validateClusterWait(wait, waitTimeout); err != nil {
				return err
			}
			fromJSON, _ := cmd.Flags().GetString("from-json")
			fromJSONProvided := cmd.Flags().Changed("from-json")
			reconcileExisting, _ := cmd.Flags().GetBool("reconcile")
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
			var desiredRequest v202611.ClusterRequest
			if fromJSONProvided {
				var err error
				requestBody, err = os.ReadFile(fromJSON)
				if err != nil {
					return fmt.Errorf("read cluster JSON file: %w", err)
				}
				if !json.Valid(requestBody) {
					return fmt.Errorf("cluster JSON file %q does not contain valid JSON", fromJSON)
				}
				if reconcileExisting {
					if err := json.Unmarshal(requestBody, &desiredRequest); err != nil {
						return fmt.Errorf("decode cluster JSON file for reconciliation: %w", err)
					}
					if desiredRequest.Metadata == nil || desiredRequest.Metadata.Name == nil || strings.TrimSpace(*desiredRequest.Metadata.Name) == "" {
						return fmt.Errorf("--from-json with --reconcile requires metadata.name")
					}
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

				desiredRequest = v202611.ClusterRequest{
					Metadata: &v202611.ClusterMetadata{Name: &name},
					Spec:     spec,
				}
				var err error
				requestBody, err = json.Marshal(desiredRequest)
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
			authHeader := withBearerToken(token)
			if resp.StatusCode == http.StatusConflict && reconcileExisting {
				if name == "" && desiredRequest.Metadata != nil && desiredRequest.Metadata.Name != nil {
					name = *desiredRequest.Metadata.Name
				}
				if strings.TrimSpace(name) == "" {
					return fmt.Errorf("cannot reconcile existing cluster: cluster name is missing")
				}
				resp.Body.Close()
				if err := reconcileExistingCluster(ctx, client, name, desiredRequest, authHeader); err != nil {
					return err
				}
				if clusterOutputIsStructured(output) || wait {
					reconciled, err := getClusterByName(ctx, client, name, authHeader)
					if err != nil {
						return err
					}
					if wait {
						reconciled, err = waitForClusterPublicDNS(ctx, client, name, reconciled, waitTimeout, authHeader)
						if err != nil {
							return err
						}
					}
					if clusterOutputIsStructured(output) {
						slog.Info(fmt.Sprintf("Cluster %s already existed; reconciled successfully", name))
						return renderClusterObject(cmd, reconciled, output)
					}
				}
				_, err = fmt.Fprintf(cmd.OutOrStdout(), "Cluster %s already existed; reconciled successfully\n", name)
				return err
			}
			if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
				return fmt.Errorf("create cluster: %s", v202611.ParseErrorResponse(resp))
			}

			var created v202611.Cluster
			if clusterOutputIsStructured(output) || wait {
				if err := json.NewDecoder(resp.Body).Decode(&created); err != nil && !errors.Is(err, io.EOF) {
					return fmt.Errorf("decode create cluster response: %w", err)
				}
			}

			if responseName := clusterNameOf(&created); responseName != "" {
				name = responseName
			}
			if name == "" {
				if desiredRequest.Metadata != nil && desiredRequest.Metadata.Name != nil {
					name = *desiredRequest.Metadata.Name
				} else if fromJSONProvided {
					var request v202611.ClusterRequest
					_ = json.Unmarshal(requestBody, &request)
					if request.Metadata != nil && request.Metadata.Name != nil {
						name = *request.Metadata.Name
					}
				}
			}
			if wait {
				if strings.TrimSpace(name) == "" {
					return fmt.Errorf("cannot wait for cluster public DNS: cluster name is missing")
				}
				var err error
				created, err = waitForClusterPublicDNS(ctx, client, name, created, waitTimeout, authHeader)
				if err != nil {
					return err
				}
			}
			if clusterOutputIsStructured(output) {
				if name == "" {
					slog.Info("Cluster created successfully")
				} else {
					slog.Info(fmt.Sprintf("Cluster %s created successfully", name))
				}
				return renderClusterObject(cmd, created, output)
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
	cmd.Flags().Bool("reconcile", false, "If the cluster already exists, apply the requested settings and reconcile it")
	cmd.Flags().StringP("output", "o", "text", clusterOutputFlagHelp)
	cmd.Flags().Bool("wait", false, clusterWaitFlagHelp)
	cmd.Flags().Duration("wait-timeout", 10*time.Minute, "Maximum duration to wait for status.publicDns when --wait is set")
	return cmd
}

func reconcileExistingCluster(ctx context.Context, client *v202611.Client, name string, desired v202611.ClusterRequest, authHeader v202611.RequestEditorFn) error {
	getResp, err := client.GetCluster(ctx, name, authHeader)
	if err != nil {
		return fmt.Errorf("get existing cluster %q: %w", name, err)
	}
	defer getResp.Body.Close()
	if getResp.StatusCode != http.StatusOK {
		return fmt.Errorf("get existing cluster %q: %s", name, v202611.ParseErrorResponse(getResp))
	}

	var existing v202611.Cluster
	if err := json.NewDecoder(getResp.Body).Decode(&existing); err != nil {
		return fmt.Errorf("decode existing cluster %q: %w", name, err)
	}
	request := mergeClusterRequest(existing, desired)

	updateResp, err := client.UpdateCluster(ctx, name, request, authHeader, func(ctx context.Context, req *http.Request) error {
		if existing.Metadata != nil && existing.Metadata.Etag != nil && *existing.Metadata.Etag != "" {
			req.Header.Set("If-Match", *existing.Metadata.Etag)
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("reconcile existing cluster %q: %w", name, err)
	}
	defer updateResp.Body.Close()
	if updateResp.StatusCode != http.StatusOK && updateResp.StatusCode != http.StatusNoContent {
		return fmt.Errorf("reconcile existing cluster %q: %s", name, v202611.ParseErrorResponse(updateResp))
	}
	return nil
}

func mergeClusterRequest(existing v202611.Cluster, desired v202611.ClusterRequest) v202611.ClusterRequest {
	metadata := existing.Metadata
	if metadata == nil {
		metadata = &v202611.ClusterMetadata{}
	}
	if desired.Metadata != nil && desired.Metadata.Name != nil {
		metadata.Name = desired.Metadata.Name
	}

	spec := existing.Spec
	if spec == nil {
		spec = &v202611.ClusterSpec{}
	}
	if desired.Spec != nil {
		if desired.Spec.Region != nil {
			spec.Region = desired.Spec.Region
		}
		if desired.Spec.Network != nil {
			if spec.Network == nil {
				spec.Network = &v202611.Network{}
			}
			if desired.Spec.Network.Cni != nil {
				spec.Network.Cni = desired.Spec.Network.Cni
			}
			if desired.Spec.Network.KubeDNSServiceIP != nil {
				spec.Network.KubeDNSServiceIP = desired.Spec.Network.KubeDNSServiceIP
			}
			if desired.Spec.Network.PodCIDR != nil {
				spec.Network.PodCIDR = desired.Spec.Network.PodCIDR
			}
			if desired.Spec.Network.ServiceCIDR != nil {
				spec.Network.ServiceCIDR = desired.Spec.Network.ServiceCIDR
			}
		}
		if desired.Spec.StorageProfile != nil {
			if spec.StorageProfile == nil {
				spec.StorageProfile = &v202611.StorageProfile{}
			}
			if desired.Spec.StorageProfile.Backend != nil {
				spec.StorageProfile.Backend = desired.Spec.StorageProfile.Backend
			}
		}
		if desired.Spec.MonitoringProfile != nil {
			if spec.MonitoringProfile == nil {
				spec.MonitoringProfile = &v202611.MonitoringProfile{}
			}
			if desired.Spec.MonitoringProfile.Enabled != nil {
				spec.MonitoringProfile.Enabled = desired.Spec.MonitoringProfile.Enabled
			}
		}
		if desired.Spec.ManagedControllerProfile != nil {
			if spec.ManagedControllerProfile == nil {
				spec.ManagedControllerProfile = &v202611.ManagedControllerProfile{}
			}
			if desired.Spec.ManagedControllerProfile.EnabledControllers != nil {
				spec.ManagedControllerProfile.EnabledControllers = desired.Spec.ManagedControllerProfile.EnabledControllers
			}
		}
	}
	return v202611.ClusterRequest{Metadata: metadata, Spec: spec}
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
		// Keep stdout clean for -o json/yaml pipelines even on error:
		// cobra would otherwise print usage to stdout.
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			output, _ := cmd.Flags().GetString("output")
			if err := validateClusterOutput(output); err != nil {
				return err
			}
			wait, _ := cmd.Flags().GetBool("wait")
			waitTimeout, _ := cmd.Flags().GetDuration("wait-timeout")
			if err := validateClusterWait(wait, waitTimeout); err != nil {
				return err
			}

			cluster, _ := cmd.Flags().GetString("cluster")
			if cluster == "" {
				return fmt.Errorf("--cluster is required")
			}

			ctx := context.Background()

			client, token, err := getAuthenticatedClient(ctx, cfg)
			if err != nil {
				return err
			}

			authHeader := withBearerToken(token)

			clusterInfo, err := getClusterByName(ctx, client, cluster, authHeader)
			if err != nil {
				return err
			}

			if wait {
				clusterInfo, err = waitForClusterPublicDNS(ctx, client, cluster, clusterInfo, waitTimeout, authHeader)
				if err != nil {
					return err
				}
			}

			if clusterOutputIsStructured(output) {
				return renderClusterObject(cmd, clusterInfo, output)
			}

			slog.Info("=== Cluster Information ===")
			if clusterInfo.Metadata != nil && clusterInfo.Metadata.Name != nil {
				slog.Info(fmt.Sprintf("Name: %s", *clusterInfo.Metadata.Name))
			}

			if clusterInfo.Spec != nil && clusterInfo.Spec.Region != nil {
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
			return nil
		},
	}
	cmd.Flags().String("cluster", "", "Cluster name (required)")
	cmd.Flags().StringP("output", "o", "text", "Output format (text|json|yaml); json/yaml emits only the Cluster document in API wire format (canonical field: status.publicDns) to stdout, logs go to stderr, e.g. 'kubehubcli cluster info -o json ... | jq -r .status.publicDns'")
	cmd.Flags().Bool("wait", false, "Wait until status.publicDns is populated, polling every 10s, e.g. 'kubehubcli cluster info --wait -o json ... | jq -r .status.publicDns'")
	cmd.Flags().Duration("wait-timeout", 10*time.Minute, "Maximum duration to wait for status.publicDns when --wait is set")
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
