package main

import (
	"fmt"
	"log/slog"

	"github.com/kubehub-io/kubehubcli/pkg/kubehubcli"
	"github.com/spf13/cobra"
)

func inspectCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:          "inspect",
		Short:        "Inspect host information",
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			output, err := validatedOutputFormat()
			if err != nil {
				return err
			}
			info, err := detectHostOnNode()
			if err != nil {
				return err
			}
			if outputIsStructured(output) {
				if info.Kubelet != nil && info.Kubelet.Bootstrap == "yes" {
					slog.Warn("This host appears to already be joined to a cluster!")
					slog.Warn("  - Found existing kubelet config or PKI at /var/lib/kubelet/")
					slog.Warn("  - Joining may cause conflicts or break existing cluster membership")
					slog.Warn("  - If you want to re-join, first clean up: systemctl stop kubelet && rm -rf /var/lib/kubelet/pki /etc/kubernetes")
				}
				return renderDocument(cmd, hostInfoDocument(info), output)
			}

			slog.Info("=== Host Information ===")
			slog.Info(fmt.Sprintf("Host IPs: %v", info.HostIPs))
			slog.Info(fmt.Sprintf("OS: %s", info.OS))
			if info.Distro != "" {
				slog.Info(fmt.Sprintf("Distro: %s", info.Distro))
			}
			slog.Info(fmt.Sprintf("Arch: %s", info.Arch))
			slog.Info(fmt.Sprintf("Kernel: %s", info.Kernel))

			slog.Info("=== Container Runtime ===")
			if info.Containerd != nil {
				slog.Info(fmt.Sprintf("Containerd: %s (%s)", info.Containerd.Version, info.Containerd.State))
			} else {
				slog.Info("Containerd: not installed")
			}

			if info.Crictl != nil {
				slog.Info(fmt.Sprintf("Crictl: %s", info.Crictl.Version))
			} else {
				slog.Info(fmt.Sprintf("Crictl: not installed (will install %s)", kubehubcli.CrictlVersion))
			}

			if info.Runc != nil {
				slog.Info(fmt.Sprintf("Runc: %s", info.Runc.Version))
			} else {
				slog.Info("Runc: not installed (usually comes with containerd)")
			}

			slog.Info("=== Kubernetes CLI ===")
			if info.Kubectl != nil {
				slog.Info(fmt.Sprintf("Kubectl: %s", info.Kubectl.Version))
			} else {
				slog.Info("Kubectl: not installed (will install)")
			}

			slog.Info("=== Kubelet ===")
			if info.Kubelet != nil {
				slog.Info(fmt.Sprintf("Kubelet: %s (state: %s)", info.Kubelet.Version, info.Kubelet.State))
				if info.Kubelet.Bootstrap == "yes" {
					slog.Warn("This host appears to already be joined to a cluster!")
					slog.Warn("  - Found existing kubelet config or PKI at /var/lib/kubelet/")
					slog.Warn("  - Joining may cause conflicts or break existing cluster membership")
					slog.Warn("  - If you want to re-join, first clean up: systemctl stop kubelet && rm -rf /var/lib/kubelet/pki /etc/kubernetes")
				}
			} else {
				slog.Info("Kubelet: not installed (will install)")
			}
			return nil
		},
	}
	addOutputFlag(cmd)
	return cmd
}

// hostInfoDocument renders HostInfo as a plain map with stable keys for
// -o json|yaml (the HostInfo structs carry no JSON tags).
func hostInfoDocument(info *kubehubcli.HostInfo) map[string]any {
	binaryDoc := func(version, path string) map[string]any {
		return map[string]any{"version": version, "path": path}
	}
	doc := map[string]any{
		"hostIPs":    info.HostIPs,
		"os":         info.OS,
		"distro":     info.Distro,
		"arch":       info.Arch,
		"kernel":     info.Kernel,
		"containerd": nil,
		"crictl":     nil,
		"runc":       nil,
		"kubelet":    nil,
		"kubectl":    nil,
		"hardware":   nil,
	}
	if info.Containerd != nil {
		doc["containerd"] = map[string]any{"version": info.Containerd.Version, "state": info.Containerd.State}
	}
	if info.Crictl != nil {
		doc["crictl"] = binaryDoc(info.Crictl.Version, info.Crictl.Path)
	}
	if info.Runc != nil {
		doc["runc"] = binaryDoc(info.Runc.Version, info.Runc.Path)
	}
	if info.Kubectl != nil {
		doc["kubectl"] = binaryDoc(info.Kubectl.Version, info.Kubectl.Path)
	}
	if info.Kubelet != nil {
		doc["kubelet"] = map[string]any{"version": info.Kubelet.Version, "state": info.Kubelet.State, "bootstrap": info.Kubelet.Bootstrap}
	}
	if info.Hardware != nil {
		doc["hardware"] = map[string]any{
			"cpuModel":  info.Hardware.CPUModel,
			"cpuCores":  info.Hardware.CPUCores,
			"memoryMB":  info.Hardware.MemoryMB,
			"isVirtual": info.Hardware.IsVirtual,
		}
	}
	return doc
}
