package kubehubcli

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestJoinPlanWriteToFormatsSectionsAndWrapsText(t *testing.T) {
	plan := JoinPlan{
		Network: []JoinPlanItem{{
			Summary:     "Random MAC → permanent MAC on enp0s3",
			Description: "Random MAC addresses can change after reboot and are not suitable for a server.",
		}},
		System:   []JoinPlanItem{{Summary: "Apply Kubernetes kernel settings"}},
		Software: []JoinPlanItem{{Summary: "crictl v1.33.0"}},
	}

	var output strings.Builder
	require.NoError(t, plan.writeTo(&output))
	text := output.String()
	for _, expected := range []string{
		"NODE JOIN PLAN",
		"NETWORK SETUP",
		"Random MAC → permanent MAC on enp0s3",
		"suitable for a server.",
		"SYSTEM SETUP",
		"SOFTWARE INSTALL",
		"crictl v1.33.0",
	} {
		require.Contains(t, text, expected)
	}

	for _, line := range strings.Split(strings.TrimSpace(text), "\n") {
		require.Equal(t, 70, len([]rune(line)), "plan line should align with the border: %q", line)
	}
}

func TestNewReconcilePlanIncludesNeededSoftware(t *testing.T) {
	info := &HostInfo{Runc: &BinaryInfo{Version: "runc version 1.1.0"}}
	plan := NewReconcilePlan(info, false, "v1.37.3")

	var output strings.Builder
	require.NoError(t, plan.writeTo(&output))
	text := output.String()

	require.Contains(t, text, "NODE RECONCILE PLAN")
	require.Contains(t, text, "Update runc from 1.1.0 to "+RuncVersion)
	require.Contains(t, text, "Refresh config")
}

func TestNewReconcilePlanOmitsSatisfiedSoftware(t *testing.T) {
	info := &HostInfo{
		Runc:       &BinaryInfo{Version: "runc version " + RuncVersion},
		Kubelet:    &KubeletInfo{Version: "Kubernetes v1.37.3"},
		Containerd: &ContainerdInfo{Version: "containerd v" + ContainerdVersion},
		Crictl:     &BinaryInfo{Version: "crictl version " + CrictlVersion},
	}
	plan := NewReconcilePlan(info, false, "v1.37.3")

	var output strings.Builder
	require.NoError(t, plan.writeTo(&output))
	text := output.String()

	require.NotContains(t, text, "SOFTWARE INSTALL")
	require.NotContains(t, text, "runc")
	require.NotContains(t, text, "gVisor")
	require.NotContains(t, text, "NETWORK SETUP")
}

func TestNewReconcilePlanShowsContainerdUpgrade(t *testing.T) {
	info := &HostInfo{Containerd: &ContainerdInfo{Version: "containerd v2.2.0"}}
	plan := NewReconcilePlan(info, false, "v1.37.3")

	var output strings.Builder
	require.NoError(t, plan.writeTo(&output))
	require.Contains(t, output.String(), "Update containerd from 2.2.0 to "+ContainerdVersion)
}

func TestNewReconcilePlanShowsCrictlUpgrade(t *testing.T) {
	info := &HostInfo{Crictl: &BinaryInfo{Version: "crictl version v1.33.0"}}
	plan := NewReconcilePlan(info, false, "v1.37.3")

	var output strings.Builder
	require.NoError(t, plan.writeTo(&output))
	require.Contains(t, output.String(), "Update crictl from v1.33.0 to "+CrictlVersion)
}

func TestNewJoinPlanBootstrapOnlySkipsSoftware(t *testing.T) {
	info := &HostInfo{Kubelet: &KubeletInfo{Version: "Kubernetes v1.37.3"}}
	plan := newJoinPlan(info, &JoinOptions{BootstrapOnly: true}, nil, false)

	var output strings.Builder
	require.NoError(t, plan.writeTo(&output))
	text := output.String()

	require.Contains(t, text, "Restart pre-installed kubelet")
	require.Contains(t, text, "Create control-plane static pods")
	require.NotContains(t, text, "SOFTWARE INSTALL")
	require.NotContains(t, text, "Apply Kubernetes kernel settings")
	require.NotContains(t, text, "containerd")
}

func TestNewReconcilePlanShowsKubeletUpgrade(t *testing.T) {
	info := &HostInfo{
		Runc:    &BinaryInfo{Version: "runc version " + RuncVersion},
		Kubelet: &KubeletInfo{Version: "Kubernetes v1.35.4"},
	}
	plan := NewReconcilePlan(info, false, "v1.37.3")

	var output strings.Builder
	require.NoError(t, plan.writeTo(&output))
	require.Contains(t, output.String(), "Update kubelet from v1.35.4 to v1.37.3")
}

func TestNewReconcilePlanOmitsCurrentKubelet(t *testing.T) {
	info := &HostInfo{
		Runc:    &BinaryInfo{Version: "runc version " + RuncVersion},
		Kubelet: &KubeletInfo{Version: "Kubernetes v1.37.3"},
	}
	plan := NewReconcilePlan(info, false, "v1.37.3")

	var output strings.Builder
	require.NoError(t, plan.writeTo(&output))
	require.NotContains(t, output.String(), "kubelet")
}

func TestNewJoinPlanSmolvmSoftwareItem(t *testing.T) {
	info := &HostInfo{
		Runc:       &BinaryInfo{Version: "runc version " + RuncVersion},
		Containerd: &ContainerdInfo{Version: "containerd v" + ContainerdVersion},
		Kubelet:    &KubeletInfo{Version: "Kubernetes v1.37.3"},
	}
	plan := newJoinPlan(info, &JoinOptions{InstallSmolvm: true}, nil, false)

	var output strings.Builder
	require.NoError(t, plan.writeTo(&output))
	require.Contains(t, output.String(), "smolvm runtime (containerd-shim-smolvm-v2)")
}
