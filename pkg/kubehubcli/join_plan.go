package kubehubcli

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"

	v202611 "github.com/kubehub-io/kubehubcli/pkg/clientlib/v202611"
)

type JoinPlan struct {
	// Title is shown in the plan header. It defaults to "NODE JOIN PLAN" when
	// empty so existing callers keep working.
	Title    string
	Network  []JoinPlanItem
	System   []JoinPlanItem
	Config   []JoinPlanItem
	Software []JoinPlanItem
}

type JoinPlanItem struct {
	Summary     string
	Description string
}

func (p JoinPlan) writeTo(w io.Writer) error {
	sections := []struct {
		title string
		items []JoinPlanItem
	}{
		{"NETWORK SETUP", p.Network},
		{"SYSTEM SETUP", p.System},
		{"CONFIG", p.Config},
		{"SOFTWARE INSTALL", p.Software},
	}
	width := 68
	title := p.Title
	if title == "" {
		title = "NODE JOIN PLAN"
	}
	if _, err := fmt.Fprintf(w, "\n╭%s╮\n│%s│\n", repeat("─", width), center(title, width)); err != nil {
		return err
	}
	for _, section := range sections {
		if len(section.items) == 0 {
			continue
		}
		if _, err := fmt.Fprintf(w, "├%s┤\n│  %-*s│\n", repeat("─", width), width-2, section.title); err != nil {
			return err
		}
		for _, item := range section.items {
			if err := writePlanText(w, "│  • ", item.Summary, width+1); err != nil {
				return err
			}
			if item.Description != "" {
				if err := writePlanText(w, "│    ", item.Description, width+1); err != nil {
					return err
				}
			}
		}
	}
	if _, err := fmt.Fprintf(w, "╰%s╯\n", repeat("─", width)); err != nil {
		return err
	}
	return nil
}

func repeat(s string, n int) string {
	return strings.Repeat(s, n)
}

func center(s string, width int) string {
	padding := width - len([]rune(s))
	left := padding / 2
	right := padding - left
	return repeat(" ", left) + s + repeat(" ", right)
}

func writePlanText(w io.Writer, prefix, text string, width int) error {
	words := strings.Fields(text)
	line := prefix
	prefixWidth := len([]rune(prefix))
	lineWidth := prefixWidth
	continuation := "│" + strings.Repeat(" ", prefixWidth-1)
	for _, word := range words {
		wordWidth := len([]rune(word))
		if lineWidth > prefixWidth && lineWidth+1+wordWidth > width {
			if _, err := fmt.Fprintf(w, "%-*s│\n", width, line); err != nil {
				return err
			}
			line = continuation + word
			lineWidth = prefixWidth + wordWidth
			continue
		}
		if lineWidth > prefixWidth {
			line += " "
			lineWidth++
		}
		line += word
		lineWidth += wordWidth
	}
	_, err := fmt.Fprintf(w, "%-*s│\n", width, line)
	return err
}

func confirmJoinPlan(plan JoinPlan) error {
	return confirmPlan(plan, "Press Enter to apply this plan and join the cluster, or Ctrl+C to cancel: ")
}

// ConfirmReconcilePlan prints the host reconcile plan and asks the operator to
// confirm before any host changes are applied.
func ConfirmReconcilePlan(plan JoinPlan) error {
	return confirmPlan(plan, "Press Enter to apply this plan and reconcile the node, or Ctrl+C to cancel: ")
}

func confirmPlan(plan JoinPlan, prompt string) error {
	if err := plan.writeTo(os.Stdout); err != nil {
		return fmt.Errorf("print plan: %w", err)
	}
	if AutoAccept() {
		fmt.Fprintln(os.Stdout, "Proceeding (--yes).")
		return nil
	}
	fmt.Fprint(os.Stdout, prompt)
	if _, err := bufio.NewReader(os.Stdin).ReadString('\n'); err != nil {
		return fmt.Errorf("read confirmation: %w", err)
	}
	return nil
}

func newJoinPlan(info *HostInfo, opts *JoinOptions, preflight *PreflightResult, laptop bool, extra ...any) JoinPlan {
	var clusterInfo *v202611.Cluster
	componentVersion := ""
	for _, e := range extra {
		switch v := e.(type) {
		case *v202611.Cluster:
			clusterInfo = v
			if componentVersion == "" {
				componentVersion = ResolveClusterComponentVersion(v)
			}
		case string:
			if componentVersion == "" {
				componentVersion = v
			}
		}
	}
	if clusterInfo != nil && componentVersion == "" {
		componentVersion = ResolveClusterComponentVersion(clusterInfo)
	}

	plan := JoinPlan{}
	if preflight != nil {
		plan.Network = append(plan.Network, preflight.NetworkPlan...)
	}

	if opts != nil && opts.BootstrapOnly {
		plan.System = append(plan.System,
			JoinPlanItem{Summary: "Write kubelet and control-plane configuration", Description: "PKI under /var/lib/kubelet/pki and /etc/kubernetes/pki; kubelet, controller-manager, and scheduler kubeconfigs; kubelet config"},
			JoinPlanItem{Summary: "Create control-plane static pods", Description: "controller-manager and scheduler manifests in " + StaticPodPath},
			JoinPlanItem{Summary: "Restart pre-installed kubelet", Description: "No software will be installed or changed"},
		)
		return plan
	}

	plan.System = append(plan.System,
		JoinPlanItem{Summary: "Apply Kubernetes kernel settings", Description: "/etc/sysctl.d/98-kubernetes.conf"},
		JoinPlanItem{Summary: "Write kubelet and control-plane configuration", Description: "/var/lib/kubelet config and PKI; /etc/kubernetes kubeconfigs and manifests"},
		JoinPlanItem{Summary: "Configure containerd and CRI", Description: "/etc/containerd/config.toml and /etc/crictl.yaml"},
		JoinPlanItem{Summary: "Enable and start kubelet", Description: "/etc/systemd/system/kubelet.service; create /opt/cni/bin if needed"},
	)
	if laptop {
		plan.System = append(plan.System, JoinPlanItem{
			Summary:     "Keep the node running when the lid is closed",
			Description: "Set systemd-logind lid switch actions to ignore",
		})
	}

	if info == nil {
		return plan
	}

	plan.Software = append(plan.Software, runcPlanItem(info))

	// containerd
	if info.Containerd == nil {
		plan.Software = append(plan.Software, JoinPlanItem{Summary: "containerd " + ContainerdVersion})
	} else {
		version := containerdVersionNumber(info.Containerd.Version)
		if version != "" {
			plan.Software = append(plan.Software, JoinPlanItem{Summary: "containerd " + version + " already installed"})
		} else {
			plan.Software = append(plan.Software, JoinPlanItem{Summary: "containerd already installed"})
		}
	}

	if !hasCommand("iscsiadm") {
		plan.Software = append(plan.Software, JoinPlanItem{Summary: "iSCSI utilities (iscsiadm)", Description: "iscsiadm not detected on this host"})
	} else {
		plan.Software = append(plan.Software, JoinPlanItem{Summary: "iscsiadm already installed", Description: "No update needed"})
	}

	kubeSummary := "kubelet and kubectl"
	kubeDesc := "Kubernetes version selected by the cluster"
	if componentVersion != "" {
		kubeSummary = fmt.Sprintf("kubelet and kubectl %s", componentVersion)
	}
	plan.Software = append(plan.Software,
		JoinPlanItem{Summary: "crictl " + CrictlVersion},
		JoinPlanItem{Summary: kubeSummary, Description: kubeDesc},
	)
	if opts != nil && opts.InstallGvisor {
		plan.Software = append(plan.Software, JoinPlanItem{Summary: "gVisor runtime (runsc)"})
	}
	if opts != nil && opts.InstallSmolvm {
		plan.Software = append(plan.Software, JoinPlanItem{Summary: "smolvm runtime (containerd-shim-smolvm-v2)"})
	}
	return plan
}

// Host-side seams so reconcile plan tests can run without the real
// runtimes on the test host.
var (
	gvisorInstalledForPlan = gvisorInstalled
	smolvmInstalledForPlan = smolvmInstalled
)

// NewReconcilePlan describes the host-side changes that `node reconcile`
// applies with the pre-smolvm-toggle semantics: gVisor is installed or
// upgraded when installGvisor is set, and smolvm is left alone. Callers
// that need uninstall/smolvm toggles should use
// NewReconcilePlanWithOptions. A node that has already joined only needs
// its software refreshed, so the plan mirrors the software section of the
// join plan instead of repeating the one-time network and kubelet
// configuration. The one-time kernel settings a fresh join applies are
// repeated: reconcile re-ensures them idempotently so a node whose module
// or sysctls drifted (or were never applied) gets fixed.
func NewReconcilePlan(info *HostInfo, installGvisor bool, targetKubeletVersion string) JoinPlan {
	return NewReconcilePlanWithOptions(info, ReconcileOptions{InstallGvisor: installGvisor}, targetKubeletVersion)
}

// NewReconcilePlanWithOptions is NewReconcilePlan driven by ReconcileOptions:
// enabling a runtime shows an install/update item, disabling one shows an
// explicit uninstall item warning that workloads using its RuntimeClass
// will fail after removal. Callers must Validate the options first; the
// plan itself cannot return an error.
func NewReconcilePlanWithOptions(info *HostInfo, opts ReconcileOptions, targetKubeletVersion string) JoinPlan {
	plan := JoinPlan{Title: "NODE RECONCILE PLAN"}
	plan.System = append(plan.System,
		JoinPlanItem{Summary: "Apply Kubernetes kernel settings", Description: "/etc/sysctl.d/98-kubernetes.conf"},
	)
	runc := runcPlanItem(info)
	if runc.Description != "No update needed" {
		plan.Software = append(plan.Software, runc)
	}
	if info == nil || info.Containerd == nil {
		plan.Software = append(plan.Software, JoinPlanItem{
			Summary:     "Install containerd " + ContainerdVersion,
			Description: "Container runtime not detected on this host",
		})
	} else if containerdVersionNeedsUpdate(info.Containerd.Version) {
		current := containerdVersionNumber(info.Containerd.Version)
		if current == "" {
			plan.Software = append(plan.Software, JoinPlanItem{
				Summary:     "Update containerd to " + ContainerdVersion,
				Description: "Installed version could not be determined",
			})
		} else {
			plan.Software = append(plan.Software, JoinPlanItem{
				Summary:     fmt.Sprintf("Update containerd from %s to %s", current, ContainerdVersion),
				Description: "Installed version is older than the kubehubcli-managed version",
			})
		}
	}
	if info == nil || info.Crictl == nil {
		plan.Software = append(plan.Software, JoinPlanItem{
			Summary:     "Install crictl " + CrictlVersion,
			Description: "CRI client not detected on this host",
		})
	} else if crictlVersionNeedsUpdate(info.Crictl.Version) {
		current := kubernetesVersionNumber(info.Crictl.Version)
		if current == "" {
			plan.Software = append(plan.Software, JoinPlanItem{
				Summary:     "Update crictl to " + CrictlVersion,
				Description: "Installed version could not be determined",
			})
		} else {
			plan.Software = append(plan.Software, JoinPlanItem{
				Summary:     fmt.Sprintf("Update crictl from %s to %s", current, CrictlVersion),
				Description: "Installed version is older than the kubehubcli-managed version",
			})
		}
	}
	if targetKubeletVersion != "" {
		target := kubernetesVersionNumber(targetKubeletVersion)
		current := ""
		if info != nil && info.Kubelet != nil {
			current = kubernetesVersionNumber(info.Kubelet.Version)
		}
		switch {
		case current == "":
			plan.Software = append(plan.Software, JoinPlanItem{
				Summary:     "Install kubelet " + target,
				Description: "Kubernetes version selected by the cluster API server",
			})
		case current != target:
			plan.Software = append(plan.Software, JoinPlanItem{
				Summary:     fmt.Sprintf("Update kubelet from %s to %s", current, target),
				Description: "Kubernetes version selected by the cluster API server",
			})
		}
	}
	if opts.DisableGvisor {
		plan.Software = append(plan.Software, JoinPlanItem{
			Summary:     "Uninstall gVisor runtime (runsc)",
			Description: "Remove the kubehubcli-managed runsc containerd handler, runsc binaries and sidecars, and runsc config; restart containerd and remove the runtime/gvisor label. Workloads using the gVisor RuntimeClass will fail after removal",
		})
	} else if opts.InstallGvisor && !gvisorInstalledForPlan() {
		currentVersion := installedGvisorVersion()
		summary := "Install gVisor runtime (runsc)"
		if currentVersion != "" {
			summary = fmt.Sprintf("Update gVisor runtime from %s", currentVersion)
		}
		plan.Software = append(plan.Software, JoinPlanItem{
			Summary:     summary,
			Description: fmt.Sprintf("Download the latest runsc, containerd shim and sidecars (minimum %s)", GvisorMinimumRelease),
		})
	}
	if opts.DisableSmolvm {
		plan.Software = append(plan.Software, JoinPlanItem{
			Summary:     "Uninstall smolvm runtime (containerd-shim-smolvm-v2)",
			Description: "Remove the kubehubcli-managed smolvm containerd handler, the containerd-shim-smolvm-v2 shim, the agent-rootfs/lib symlinks beside it, and " + SmolvmStateDir + " state; restart containerd and remove the runtime/smolvm label. Workloads using the smolvm RuntimeClass will fail after removal",
		})
	} else if opts.InstallSmolvm && !smolvmInstalledForPlan() {
		plan.Software = append(plan.Software, JoinPlanItem{
			Summary:     "Install smolvm runtime (containerd-shim-smolvm-v2)",
			Description: fmt.Sprintf("Install smolvm %s KVM sandbox runtime, register its containerd handler, and label the node runtime/smolvm=enabled", SmolvmVersion),
		})
	}
	plan.Config = append(plan.Config, JoinPlanItem{
		Summary:     "Refresh config",
		Description: "Apply requested node labels, update the node registration if labels changed, and remove labels of disabled runtimes",
	})

	return plan
}

func kubernetesVersionNumber(version string) string {
	re := regexp.MustCompile(`v?\d+\.\d+\.\d+`)
	match := re.FindString(version)
	if match == "" {
		return ""
	}
	return "v" + strings.TrimPrefix(match, "v")
}

// runcPlanItem describes what has to happen for runc on this host.
func runcPlanItem(info *HostInfo) JoinPlanItem {
	if info == nil || info.Runc == nil {
		return JoinPlanItem{
			Summary:     "Install runc " + RuncVersion,
			Description: "runc not detected on this host",
		}
	}

	version := runcVersionNumber(info.Runc.Version)
	if isRuncVersionSufficient(version) {
		return JoinPlanItem{
			Summary:     fmt.Sprintf("runc %s already installed (sufficient)", version),
			Description: "No update needed",
		}
	}
	if version != "" {
		return JoinPlanItem{
			Summary:     fmt.Sprintf("Update runc from %s to %s", version, RuncVersion),
			Description: "Installed version is too old",
		}
	}
	return JoinPlanItem{
		Summary:     "Ensure runc is installed and up to date",
		Description: "Install or update only if the host version is missing or too old",
	}
}

func runcVersionNumber(version string) string {
	re := regexp.MustCompile(`\d+\.\d+(?:\.\d+)?`)
	if m := re.FindString(version); m != "" {
		return m
	}
	return strings.TrimSpace(version)
}

func containerdVersionNumber(version string) string {
	re := regexp.MustCompile(`\bv?(\d+\.\d+\.\d+)`)
	m := re.FindStringSubmatch(version)
	if len(m) >= 2 {
		return m[1]
	}
	re2 := regexp.MustCompile(`\d+\.\d+(?:\.\d+)?`)
	if m := re2.FindString(version); m != "" {
		return m
	}
	return ""
}
