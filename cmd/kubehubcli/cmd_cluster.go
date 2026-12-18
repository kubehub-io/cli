package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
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

const clusterWaitFlagHelp = "Wait until status.publicDns is populated, polling every 10s, e.g. 'kubehubcli cluster create --wait -o json ... | jq -r .status.publicDns'"

// loadClusterSpecFile reads a cluster spec file and returns it as JSON
// bytes for the API. The format is detected from the file extension:
// .json is validated and passed through, .yaml/.yml is converted to
// JSON, and any other type is rejected.
func loadClusterSpecFile(path string) ([]byte, error) {
	ext := strings.ToLower(filepath.Ext(path))
	switch ext {
	case ".json", ".yaml", ".yml":
	default:
		return nil, fmt.Errorf("unsupported spec file %q: --from-spec accepts .json, .yaml, or .yml files", path)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read cluster spec file: %w", err)
	}
	if ext == ".json" {
		if !json.Valid(data) {
			return nil, fmt.Errorf("cluster spec file %q does not contain valid JSON", path)
		}
		return data, nil
	}

	var document any
	if err := yaml.Unmarshal(data, &document); err != nil {
		return nil, fmt.Errorf("cluster spec file %q does not contain valid YAML: %w", path, err)
	}
	converted, err := json.Marshal(document)
	if err != nil {
		return nil, fmt.Errorf("convert cluster spec file %q from YAML to JSON: %w", path, err)
	}
	return converted, nil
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

// renderClusterObject writes cluster in json/yaml API wire format via the
// shared renderDocument helper.
func renderClusterObject(cmd *cobra.Command, cluster v202611.Cluster, output string) error {
	return renderDocument(cmd, cluster, output)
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
	addOutputFlag(cmd)
	cmd.AddCommand(clusterCreateCmd(cfg))
	cmd.AddCommand(clusterInfoCmd(cfg))
	cmd.AddCommand(clusterDeleteCmd(cfg))
	cmd.AddCommand(clusterDownloadCACmd(cfg))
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
			output, err := validatedOutputFormat()
			if err != nil {
				return err
			}
			wait, _ := cmd.Flags().GetBool("wait")
			waitTimeout, _ := cmd.Flags().GetDuration("wait-timeout")
			if err := validateClusterWait(wait, waitTimeout); err != nil {
				return err
			}
			fromSpec, _ := cmd.Flags().GetString("from-spec")
			fromSpecProvided := cmd.Flags().Changed("from-spec")
			fromJSON, _ := cmd.Flags().GetString("from-json")
			fromJSONProvided := cmd.Flags().Changed("from-json")
			if fromSpecProvided && fromJSONProvided {
				return fmt.Errorf("--from-spec and --from-json cannot be used together")
			}
			specPath, specProvided, specFlag := fromSpec, fromSpecProvided, "--from-spec"
			if fromJSONProvided {
				// Manual warning (not pflag's MarkDeprecated, which
				// writes to stdout and would corrupt -o json output).
				slog.Warn("flag --from-json is deprecated, use --from-spec instead")
				specPath, specProvided, specFlag = fromJSON, true, "--from-json"
			}
			reconcileExisting, _ := cmd.Flags().GetBool("reconcile")
			name, _ := cmd.Flags().GetString("name")
			location, _ := cmd.Flags().GetString("location")
			cni, _ := cmd.Flags().GetString("cni")
			storage, _ := cmd.Flags().GetString("storage")
			managedControllers, _ := cmd.Flags().GetString("managed-controllers")

			parameterFlags := []string{"name", "location", "cni", "storage", "managed-controllers"}
			if specProvided {
				for _, flag := range parameterFlags {
					if cmd.Flags().Changed(flag) {
						return fmt.Errorf("%s cannot be used with --%s", specFlag, flag)
					}
				}
			}

			var requestBody []byte
			var desiredRequest v202611.ClusterRequest
			if specProvided {
				var err error
				requestBody, err = loadClusterSpecFile(specPath)
				if err != nil {
					return err
				}
				if reconcileExisting {
					if err := json.Unmarshal(requestBody, &desiredRequest); err != nil {
						return fmt.Errorf("decode cluster spec file for reconciliation: %w", err)
					}
					if desiredRequest.Metadata == nil || desiredRequest.Metadata.Name == nil || strings.TrimSpace(*desiredRequest.Metadata.Name) == "" {
						return fmt.Errorf("%s with --reconcile requires metadata.name", specFlag)
					}
				}
			} else {
				if name == "" || location == "" {
					return fmt.Errorf("--name and --location are required unless --from-spec is used")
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
				if outputIsStructured(output) || wait {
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
					if outputIsStructured(output) {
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
			if outputIsStructured(output) || wait {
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
				} else if specProvided {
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
			if outputIsStructured(output) {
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
	cmd.Flags().String("from-spec", "", "Create from a JSON (.json) or YAML (.yaml/.yml) spec file (mutually exclusive with other create flags)")
	cmd.Flags().String("from-json", "", "Create from a JSON request file (deprecated: use --from-spec)")
	cmd.Flags().Bool("reconcile", false, "If the cluster already exists, apply the requested settings and reconcile it")
	cmd.Flags().Bool("wait", false, clusterWaitFlagHelp)
	cmd.Flags().Duration("wait-timeout", 10*time.Minute, "Maximum duration to wait for status.publicDns when --wait is set")
	addOutputFlag(cmd)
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
		if desired.Spec.Authentication != nil {
			spec.Authentication = desired.Spec.Authentication
		}
		if desired.Spec.Authorization != nil {
			spec.Authorization = desired.Spec.Authorization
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
			output, err := validatedOutputFormat()
			if err != nil {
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

			if outputIsStructured(output) {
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
	cmd.Flags().Bool("wait", false, "Wait until status.publicDns is populated, polling every 10s, e.g. 'kubehubcli cluster info --wait -o json ... | jq -r .status.publicDns'")
	cmd.Flags().Duration("wait-timeout", 10*time.Minute, "Maximum duration to wait for status.publicDns when --wait is set")
	cmd.MarkFlagRequired("cluster")
	addOutputFlag(cmd)
	return cmd
}

func clusterDeleteCmd(cfg *kubehubcli.Config) *cobra.Command {
	cmd := &cobra.Command{
		Use:          "delete",
		Short:        "Delete a cluster",
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			output, err := validatedOutputFormat()
			if err != nil {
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

			var etag string
			if clusterInfo.Metadata != nil && clusterInfo.Metadata.Etag != nil {
				etag = *clusterInfo.Metadata.Etag
			}

			resp, err := client.DeleteCluster(ctx, cluster, &v202611.DeleteClusterParams{IfMatch: etag}, authHeader)
			if err != nil {
				return fmt.Errorf("delete cluster %q: %w", cluster, err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNoContent {
				return fmt.Errorf("delete cluster %q: %s", cluster, v202611.ParseErrorResponse(resp))
			}

			if outputIsStructured(output) {
				slog.Info(fmt.Sprintf("Cluster %s deleted", cluster))
				return renderClusterObject(cmd, clusterInfo, output)
			}

			slog.Info(fmt.Sprintf("Cluster %s deleted", cluster))
			return nil
		},
	}
	cmd.Flags().String("cluster", "", "Cluster name (required)")
	cmd.MarkFlagRequired("cluster")
	addOutputFlag(cmd)
	return cmd
}

func clusterDownloadCACmd(cfg *kubehubcli.Config) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "download-ca",
		Short: "Download a cluster CA certificate",
		Long: `Download a cluster CA certificate (ca.crt).

By default the PEM certificate is written to stdout. Use --out to write
it to a file instead. With -o json|yaml, stdout contains only the
ClusterCAResponse document (caCert, base64-encoded PEM) as returned by
the API; if --out is also set, the PEM is written to that file as well.`,
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			output, err := validatedOutputFormat()
			if err != nil {
				return err
			}
			cluster, _ := cmd.Flags().GetString("cluster")
			if cluster == "" {
				return fmt.Errorf("--cluster is required")
			}
			outPath, _ := cmd.Flags().GetString("out")

			ctx := context.Background()

			client, token, err := getAuthenticatedClient(ctx, cfg)
			if err != nil {
				return err
			}

			authHeader := withBearerToken(token)

			resp, err := client.DownloadCA(ctx, cluster, authHeader)
			if err != nil {
				return fmt.Errorf("download cluster CA %q: %w", cluster, err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				return fmt.Errorf("download cluster CA %q: %s", cluster, v202611.ParseErrorResponse(resp))
			}

			var caResponse v202611.ClusterCAResponse
			if err := json.NewDecoder(resp.Body).Decode(&caResponse); err != nil {
				return fmt.Errorf("decode cluster CA response: %w", err)
			}
			if caResponse.CaCert == nil || strings.TrimSpace(*caResponse.CaCert) == "" {
				return fmt.Errorf("download cluster CA %q: response missing caCert", cluster)
			}
			pem, err := base64.StdEncoding.DecodeString(*caResponse.CaCert)
			if err != nil {
				return fmt.Errorf("decode cluster CA certificate: %w", err)
			}
			if !bytes.HasPrefix(bytes.TrimSpace(pem), []byte("-----BEGIN CERTIFICATE-----")) {
				return fmt.Errorf("download cluster CA %q: response is not a PEM certificate", cluster)
			}

			if outPath != "" {
				if dir := filepath.Dir(outPath); dir != "." && dir != "" {
					if err := os.MkdirAll(dir, 0755); err != nil {
						return fmt.Errorf("create directory for CA file: %w", err)
					}
				}
				if err := os.WriteFile(outPath, pem, 0644); err != nil {
					return fmt.Errorf("write cluster CA file: %w", err)
				}
				slog.Info(fmt.Sprintf("Cluster CA certificate written to %s", outPath))
			}

			if outputIsStructured(output) {
				return renderDocument(cmd, caResponse, output)
			}
			if outPath == "" {
				_, err := cmd.OutOrStdout().Write(pem)
				return err
			}
			return nil
		},
	}
	cmd.Flags().String("cluster", "", "Cluster name (required)")
	cmd.Flags().String("out", "", "Write the PEM certificate to this file instead of stdout")
	cmd.MarkFlagRequired("cluster")
	addOutputFlag(cmd)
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
