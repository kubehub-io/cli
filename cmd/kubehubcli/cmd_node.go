package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"os"

	v202611 "github.com/kubehub-io/kubehubcli/pkg/clientlib/v202611"
	"github.com/kubehub-io/kubehubcli/pkg/kubehubcli"
	"github.com/spf13/cobra"
)

func nodeCmd(cfg *kubehubcli.Config) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "node",
		Short: "Node operations",
	}
	addOutputFlag(cmd)
	cmd.AddCommand(nodeJoinCmd(cfg))
	cmd.AddCommand(nodeInfoCmd(cfg))
	cmd.AddCommand(nodeReconcileCmd(cfg))
	cmd.AddCommand(nodeDeleteCmd(cfg))
	return cmd
}

func nodeJoinCmd(cfg *kubehubcli.Config) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "join",
		Short: "Join this host to a cluster",
		Run: func(cmd *cobra.Command, args []string) {
			cluster, _ := cmd.Flags().GetString("cluster")
			nodeIP, _ := cmd.Flags().GetString("node-ip")
			disableGvisor, _ := cmd.Flags().GetBool("disable-gvisor")
			bootstrapOnly, _ := cmd.Flags().GetBool("bootstrap-only")
			installSmolvm, _ := cmd.Flags().GetBool("install-smolvm")
			containerRuntimeEndpoint, _ := cmd.Flags().GetString("container-runtime-endpoint")
			if cluster == "" {
				cmd.Help()
				os.Exit(1)
			}

			opts := &kubehubcli.JoinOptions{
				ClusterName:              cluster,
				NodeIP:                   nodeIP,
				ServerURL:                cfg.Server,
				OIDCIssuerURL:            cfg.Issuer,
				OIDCClientID:             cfg.ClientID,
				Token:                    cfg.Token,
				WaitMessage:              "Waiting for node registration",
				Verbose:                  verbose,
				DeviceMode:               deviceMode,
				InstallGvisor:            !disableGvisor && !bootstrapOnly,
				InstallSmolvm:            installSmolvm && !bootstrapOnly,
				BootstrapOnly:            bootstrapOnly,
				ContainerRuntimeEndpoint: containerRuntimeEndpoint,
				Labels:                   getMapFlag(cmd, "label"),
				Annotations:              getMapFlag(cmd, "annotation"),
			}

			if err := kubehubcli.JoinCluster(opts); err != nil {
				errorExit("%v", err)
			}
		},
	}
	cmd.Flags().String("cluster", "", "Cluster name (required)")
	cmd.Flags().String("node-ip", "", "Node IP address (auto-detected if not set)")
	cmd.Flags().Bool("disable-gvisor", false, "Do not install gVisor (runsc) or register the runsc containerd runtime handler")
	cmd.Flags().Bool("bootstrap-only", false, "Minimal join for a pre-installed kubelet: write PKI, kubelet/controller-manager/scheduler kubeconfigs, kubelet config, and static pods, then restart kubelet; install no software (fails if kubelet is not installed)")
	cmd.Flags().String("container-runtime-endpoint", "", "CRI runtime endpoint written to kubelet/crictl config (default containerd unix:///run/containerd/containerd.sock), e.g. unix:///var/run/crio/crio.sock for CRI-O; a bare socket path is treated as unix")
	cmd.Flags().Bool("install-smolvm", false, "Opt-in: install the smolvm KVM sandbox runtime (containerd shim) and label the node runtime/smolvm=enabled")
	cmd.Flags().StringArray("label", nil, "Node label (key=value, can be specified multiple times)")
	cmd.Flags().StringArray("annotation", nil, "Node annotation (key=value, can be specified multiple times)")
	cmd.MarkFlagRequired("cluster")
	return cmd
}

func nodeInfoCmd(cfg *kubehubcli.Config) *cobra.Command {
	cmd := &cobra.Command{
		Use:          "info",
		Short:        "Show node information",
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			output, err := validatedOutputFormat()
			if err != nil {
				return err
			}
			cluster, _ := cmd.Flags().GetString("cluster")
			node, _ := cmd.Flags().GetString("node")
			if cluster == "" {
				return fmt.Errorf("--cluster is required")
			}

			ctx := context.Background()

			client, token, err := getAuthenticatedClient(ctx, cfg)
			if err != nil {
				return err
			}

			authHeader := withBearerToken(token)

			var resp *http.Response
			if node != "" {
				resp, err = client.GetNode(ctx, cluster, node, authHeader)
			} else {
				resp, err = client.ListNodes(ctx, cluster, authHeader)
			}
			if err != nil {
				return fmt.Errorf("get node: %w", err)
			}
			defer resp.Body.Close()

			if resp.StatusCode != http.StatusOK {
				return fmt.Errorf("%s", v202611.ParseErrorResponse(resp))
			}

			if node != "" {
				var nodeInfo v202611.Node
				if err := json.NewDecoder(resp.Body).Decode(&nodeInfo); err != nil {
					return fmt.Errorf("decode response: %w", err)
				}
				if outputIsStructured(output) {
					return renderDocument(cmd, nodeInfo, output)
				}
				slog.Info("=== Node Information ===")
				if nodeInfo.Metadata != nil && nodeInfo.Metadata.Name != nil {
					slog.Info(fmt.Sprintf("Name: %s", *nodeInfo.Metadata.Name))
				}
				if nodeInfo.Spec != nil {
					if nodeInfo.Spec.Os != nil {
						slog.Info(fmt.Sprintf("OS: %s", *nodeInfo.Spec.Os))
					}
					if nodeInfo.Spec.Arch != nil {
						slog.Info(fmt.Sprintf("Arch: %s", *nodeInfo.Spec.Arch))
					}
					if nodeInfo.Spec.Meta != nil && nodeInfo.Spec.Meta.Ipv4 != nil {
						slog.Info(fmt.Sprintf("IP: %s", *nodeInfo.Spec.Meta.Ipv4))
					}
				}
			} else {
				var nodes []v202611.Node
				if err := json.NewDecoder(resp.Body).Decode(&nodes); err != nil {
					return fmt.Errorf("decode response: %w", err)
				}
				if outputIsStructured(output) {
					return renderDocument(cmd, nodes, output)
				}
				slog.Info("=== Nodes ===")
				for _, n := range nodes {
					name := ""
					osVal := ""
					arch := ""
					if n.Metadata != nil && n.Metadata.Name != nil {
						name = *n.Metadata.Name
					}
					if n.Spec != nil {
						if n.Spec.Os != nil {
							osVal = *n.Spec.Os
						}
						if n.Spec.Arch != nil {
							arch = *n.Spec.Arch
						}
					}
					slog.Info(fmt.Sprintf("- %s (OS: %s, Arch: %s)", name, osVal, arch))
				}
			}
			return nil
		},
	}
	cmd.Flags().String("cluster", "", "Cluster name (required)")
	cmd.Flags().String("node", "", "Node name (optional, lists all if not specified)")
	cmd.Flags().StringArray("label", nil, "Node label filter (key=value; can be repeated)")
	cmd.MarkFlagRequired("cluster")
	addOutputFlag(cmd)
	return cmd
}

func nodeDeleteCmd(cfg *kubehubcli.Config) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "delete",
		Short: "Delete a node from the cluster",
		Run: func(cmd *cobra.Command, args []string) {
			output, err := validatedOutputFormat()
			if err != nil {
				errorExit("%v", err)
			}
			cluster, _ := cmd.Flags().GetString("cluster")
			node, _ := cmd.Flags().GetString("node")
			if cluster == "" || node == "" {
				cmd.Help()
				os.Exit(1)
			}

			kubehubcli.PromptConfirm("Are you sure you want to delete node %q from cluster %q?", node, cluster)

			ctx := context.Background()

			client, token, err := getAuthenticatedClient(ctx, cfg)
			if err != nil {
				errorExit("%v", err)
			}

			authHeader := withBearerToken(token)

			resp, err := client.DeleteNode(ctx, cluster, node, authHeader)
			if err != nil {
				errorExit("delete node: %v", err)
			}
			defer resp.Body.Close()

			if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNoContent {
				errorExit("%s", v202611.ParseErrorResponse(resp))
			}

			slog.Info(fmt.Sprintf("Node %q deleted from cluster %q", node, cluster))
			if outputIsStructured(output) {
				if err := renderDocument(cmd, map[string]any{"cluster": cluster, "node": node, "deleted": true}, output); err != nil {
					errorExit("%v", err)
				}
			}
		},
	}
	cmd.Flags().String("cluster", "", "Cluster name (required)")
	cmd.Flags().String("node", "", "Node name (required)")
	cmd.Flags().StringArray("label", nil, "Node label (key=value to ensure, -key to remove; can be repeated)")
	cmd.MarkFlagRequired("cluster")
	cmd.MarkFlagRequired("node")
	addOutputFlag(cmd)
	return cmd
}

// Host-side seams so tests can exercise reconcile without touching the host.
var (
	installGvisorOnHost        = kubehubcli.InstallGvisor
	uninstallGvisorOnHost      = kubehubcli.UninstallGvisor
	installSmolvmOnHost        = kubehubcli.InstallSmolvm
	uninstallSmolvmOnHost      = kubehubcli.UninstallSmolvm
	detectHostOnNode           = kubehubcli.DetectHost
	ensureKernelSettingsOnNode = kubehubcli.EnsureKernelSettings
	ensureRuncOnNode           = kubehubcli.EnsureRunc
	refreshContainerdOnNode    = kubehubcli.RefreshContainerd
	refreshCrictlOnNode        = kubehubcli.RefreshCrictl
	refreshConfigOnNode        = kubehubcli.RefreshNodeConfiguration
)

// reconcileOptionsFromCmd builds the runtime toggles for `node reconcile`
// from its flags: gVisor is on by default (--disable-gvisor uninstalls it),
// smolvm is opt-in (--install-smolvm installs, --disable-smolvm uninstalls,
// neither leaves it untouched).
func reconcileOptionsFromCmd(cmd *cobra.Command) (kubehubcli.ReconcileOptions, error) {
	disableGvisor, _ := cmd.Flags().GetBool("disable-gvisor")
	installSmolvm, _ := cmd.Flags().GetBool("install-smolvm")
	disableSmolvm, _ := cmd.Flags().GetBool("disable-smolvm")

	opts := kubehubcli.ReconcileOptions{
		InstallGvisor: !disableGvisor,
		DisableGvisor: disableGvisor,
		InstallSmolvm: installSmolvm,
		DisableSmolvm: disableSmolvm,
	}
	if err := opts.Validate(); err != nil {
		return kubehubcli.ReconcileOptions{}, err
	}
	return opts, nil
}

func nodeReconcileCmd(cfg *kubehubcli.Config) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "reconcile",
		Short: "Reconcile node software and state",
		Run: func(cmd *cobra.Command, args []string) {
			cluster, _ := cmd.Flags().GetString("cluster")
			node, _ := cmd.Flags().GetString("node")
			reconcileOpts, err := reconcileOptionsFromCmd(cmd)
			if err != nil {
				errorExit("%v", err)
			}
			labelChanges := getMapFlag(cmd, "label")
			if cluster == "" || node == "" {
				cmd.Help()
				os.Exit(1)
			}

			ctx := context.Background()

			client, token, err := getAuthenticatedClient(ctx, cfg)
			if err != nil {
				errorExit("%v", err)
			}

			authHeader := withBearerToken(token)

			resp, err := client.GetNode(ctx, cluster, node, authHeader)
			if err != nil {
				errorExit("get node: %v", err)
			}
			defer resp.Body.Close()

			if resp.StatusCode != http.StatusOK {
				errorExit("%s", v202611.ParseErrorResponse(resp))
			}

			var nodeInfo v202611.Node
			if err := json.NewDecoder(resp.Body).Decode(&nodeInfo); err != nil {
				errorExit("decode response: %v", err)
			}

			clusterResp, err := client.GetCluster(ctx, cluster, authHeader)
			if err != nil {
				errorExit("get cluster: %v", err)
			}
			defer clusterResp.Body.Close()
			if clusterResp.StatusCode != http.StatusOK {
				errorExit("%s", v202611.ParseErrorResponse(clusterResp))
			}
			var clusterInfo v202611.Cluster
			if err := json.NewDecoder(clusterResp.Body).Decode(&clusterInfo); err != nil {
				errorExit("decode cluster response: %v", err)
			}
			kubeletVersion := kubehubcli.ResolveClusterComponentVersion(&clusterInfo)
			if kubeletVersion == "" {
				errorExit("cluster API server version is unavailable")
			}

			info, err := detectHostOnNode()
			if err != nil {
				errorExit("detect host: %v", err)
			}
			plan := kubehubcli.NewReconcilePlanWithOptions(info, reconcileOpts, kubeletVersion)
			if err := kubehubcli.ConfirmReconcilePlan(plan); err != nil {
				errorExit("%v", err)
			}

			if err := ensureKernelSettingsOnNode(); err != nil {
				errorExit("ensure kernel settings: %v", err)
			}
			if err := ensureRuncOnNode(info); err != nil {
				errorExit("ensure runc: %v", err)
			}
			if err := refreshCrictlOnNode(info); err != nil {
				errorExit("refresh crictl: %v", err)
			}
			if err := refreshContainerdOnNode(info); err != nil {
				errorExit("refresh containerd: %v", err)
			}
			if reconcileOpts.DisableGvisor {
				if err := uninstallGvisorOnHost(); err != nil {
					errorExit("uninstall gvisor: %v", err)
				}
			} else if reconcileOpts.InstallGvisor {
				if err := installGvisorOnHost(); err != nil {
					errorExit("%v", err)
				}
			}
			if reconcileOpts.InstallSmolvm {
				if err := installSmolvmOnHost(); err != nil {
					errorExit("install smolvm: %v", err)
				}
			} else if reconcileOpts.DisableSmolvm {
				if err := uninstallSmolvmOnHost(); err != nil {
					errorExit("uninstall smolvm: %v", err)
				}
			}

			var existingLabels map[string]string
			if nodeInfo.Spec != nil && nodeInfo.Spec.Meta != nil && nodeInfo.Spec.Meta.Labels != nil {
				existingLabels = *nodeInfo.Spec.Meta.Labels
			}
			labels := kubehubcli.MergeReconcileNodeLabels(existingLabels, labelChanges, reconcileOpts)
			if err := refreshConfigOnNode(ctx, client, authHeader, cluster, node, labels); err != nil {
				errorExit("refresh config: %v", err)
			}
			// Only update the node registration (etag-guarded) when the
			// merged labels actually changed, e.g. a disabled runtime's
			// label being removed. The kubelet --node-labels already
			// reflects the merged labels via RefreshNodeConfiguration.
			if !maps.Equal(existingLabels, labels) {
				var nodeMeta *v202611.NodeInfo
				if nodeInfo.Spec != nil && nodeInfo.Spec.Meta != nil {
					nodeMeta = &v202611.NodeInfo{Ipv4: nodeInfo.Spec.Meta.Ipv4, Labels: &labels}
				} else {
					nodeMeta = &v202611.NodeInfo{Labels: &labels}
				}
				nodeRequest := v202611.Node{
					Metadata: &v202611.NodeMetadata{
						Name: nodeInfo.Metadata.Name,
					},
					Spec: &v202611.NodeSpec{
						Os:   nodeInfo.Spec.Os,
						Arch: nodeInfo.Spec.Arch,
						Meta: nodeMeta,
					},
				}

				var nodeETag string
				if nodeInfo.Metadata != nil && nodeInfo.Metadata.Etag != nil {
					nodeETag = *nodeInfo.Metadata.Etag
				}

				putResp, err := client.UpdateNode(ctx, cluster, node, nodeRequest, authHeader, func(ctx context.Context, req *http.Request) error {
					if nodeETag != "" {
						req.Header.Set("If-Match", nodeETag)
					}
					return nil
				})
				if err != nil {
					errorExit("put node: %v", err)
				}
				defer putResp.Body.Close()

				if putResp.StatusCode != http.StatusOK && putResp.StatusCode != http.StatusNoContent {
					errorExit("%s", v202611.ParseErrorResponse(putResp))
				}
			}

			slog.Info(fmt.Sprintf("Node %s reconciled successfully", node))
		},
	}
	cmd.Flags().String("cluster", "", "Cluster name (required)")
	cmd.Flags().String("node", "", "Node name (required)")
	cmd.Flags().Bool("disable-gvisor", false, "Uninstall gVisor (runsc) from this host: remove its containerd handler, binaries, sidecars and config, and the runtime/gvisor label (day-2; default is to install/upgrade gVisor)")
	cmd.Flags().Bool("install-smolvm", false, "Opt-in: install the smolvm KVM sandbox runtime (containerd shim) on this host, register its containerd handler, and label the node runtime/smolvm=enabled (day-2)")
	cmd.Flags().Bool("disable-smolvm", false, "Uninstall the smolvm KVM sandbox runtime from this host: remove its containerd handler, shim and state, and the runtime/smolvm label (day-2)")
	cmd.Flags().StringArray("label", nil, "Node label (key=value to ensure, -key to remove; can be repeated)")
	cmd.MarkFlagRequired("cluster")
	cmd.MarkFlagRequired("node")
	return cmd
}
