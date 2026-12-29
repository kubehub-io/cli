package kubehubcli

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/gogrlx/snack"
	"github.com/stretchr/testify/require"
)

func TestNodeConfig(t *testing.T) {
	data, err := NodeConfigs.ReadFile("configassets/98-kubernetes.conf")
	require.NoError(t, err)
	require.NotEmpty(t, data)
}

func withEUID(t *testing.T, euid int) {
	t.Helper()
	orig := currentEUID
	t.Cleanup(func() { currentEUID = orig })
	currentEUID = func() int { return euid }
}

func TestSudoArgsWhenRoot(t *testing.T) {
	withEUID(t, 0)
	require.Equal(t, []string{"mkdir", "-p", "/etc/kubernetes"}, sudoArgs("mkdir", "-p", "/etc/kubernetes"))
	require.Equal(t, []string{"mkdir"}, sudoArgs("mkdir"))
}

func TestSudoArgsWhenNonRoot(t *testing.T) {
	withEUID(t, 1000)
	require.Equal(t, []string{"sudo", "mkdir", "-p", "/etc/kubernetes"}, sudoArgs("mkdir", "-p", "/etc/kubernetes"))
	require.Equal(t, []string{"sudo", "mkdir"}, sudoArgs("mkdir"))
}

func TestSnackOptionsWhenRoot(t *testing.T) {
	withEUID(t, 0)
	require.Len(t, snackOptions(), 0)
	require.Len(t, snackOptions(snack.WithAssumeYes()), 1)
}

func TestSnackOptionsWhenNonRoot(t *testing.T) {
	withEUID(t, 1000)
	require.Len(t, snackOptions(), 1)
}

func TestIsRuncVersionSufficient(t *testing.T) {
	tests := []struct {
		version string
		want    bool
	}{
		{"runc version 1.0.0", false},
		{"runc version " + RuncVersion, true},
		{"runc version v" + RuncVersion, true},
		{"runc version 99.0.0", true},
		{"1.4", false},
		{"", false},
		{"not a version", false},
	}

	for _, tt := range tests {
		t.Run(tt.version, func(t *testing.T) {
			require.Equal(t, tt.want, isRuncVersionSufficient(tt.version))
		})
	}
}

func TestContainerdVersionNeedsUpdate(t *testing.T) {
	tests := []struct {
		name    string
		version string
		want    bool
	}{
		{name: "older minor", version: "containerd github.com/containerd/containerd/v2 2.2.0", want: true},
		{name: "same version", version: "containerd github.com/containerd/containerd/v2 " + ContainerdVersion, want: false},
		{name: "newer version", version: "containerd v99.0.0", want: false},
		{name: "unrecognized version", version: "unknown", want: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, containerdVersionNeedsUpdate(tt.version))
		})
	}
}

func TestCrictlVersionNeedsUpdate(t *testing.T) {
	tests := []struct {
		name    string
		version string
		want    bool
	}{
		{name: "older version", version: "crictl version v1.33.0", want: true},
		{name: "same version", version: "crictl version " + CrictlVersion, want: false},
		{name: "newer version", version: "crictl version v1.38.0", want: false},
		{name: "unrecognized version", version: "unknown", want: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, crictlVersionNeedsUpdate(tt.version))
		})
	}
}

func TestReloadSysctlBusyBoxFallback(t *testing.T) {
	orig := execSysctl
	t.Cleanup(func() { execSysctl = orig })

	var calls [][]string
	execSysctl = func(args ...string) error {
		calls = append(calls, args)
		if args[1] == "--system" {
			return fmt.Errorf("sysctl: unrecognized option: system")
		}
		return nil
	}

	require.NoError(t, reloadSysctl("/etc/sysctl.d/98-kubernetes.conf"))
	require.Equal(t, [][]string{
		{"sysctl", "--system"},
		{"sysctl", "-p", "/etc/sysctl.d/98-kubernetes.conf"},
		{"modprobe", "br_netfilter"},
	}, calls)
}

func TestReloadSysctlProcps(t *testing.T) {
	orig := execSysctl
	t.Cleanup(func() { execSysctl = orig })

	var calls [][]string
	execSysctl = func(args ...string) error {
		calls = append(calls, args)
		return nil
	}

	require.NoError(t, reloadSysctl("/etc/sysctl.d/98-kubernetes.conf"))
	require.Equal(t, [][]string{
		{"sysctl", "--system"},
		{"modprobe", "br_netfilter"},
	}, calls)
}

func TestReloadSysctlBusyBoxNoFiles(t *testing.T) {
	orig := execSysctl
	t.Cleanup(func() { execSysctl = orig })

	execSysctl = func(args ...string) error {
		if args[1] == "--system" {
			return fmt.Errorf("sysctl: unrecognized option: system")
		}
		return nil
	}

	require.NoError(t, reloadSysctl())
}

func TestEnsureKernelSettingsSurfacesModprobeFailure(t *testing.T) {
	origSysctl := execSysctl
	origModprobe := execModprobe
	t.Cleanup(func() {
		execSysctl = origSysctl
		execModprobe = origModprobe
	})

	var calls [][]string
	execModprobe = func(args ...string) error {
		calls = append(calls, args)
		return fmt.Errorf("modprobe: FATAL: Module br_netfilter not found")
	}
	execSysctl = func(args ...string) error {
		calls = append(calls, args)
		return nil
	}

	err := EnsureKernelSettings()
	require.ErrorContains(t, err, "load kernel module br_netfilter")
	// The module load must be attempted first, and the sysctl settings
	// must not be applied (or reported as applied) when it fails.
	require.Equal(t, [][]string{{"modprobe", "br_netfilter"}}, calls)
}

func TestNormalizeContainerRuntimeEndpoint(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{name: "empty defaults to containerd", in: "", want: DefaultContainerRuntimeEndpoint},
		{name: "blank defaults to containerd", in: "   ", want: DefaultContainerRuntimeEndpoint},
		{name: "full crio endpoint kept", in: "unix:///var/run/crio/crio.sock", want: "unix:///var/run/crio/crio.sock"},
		{name: "bare socket path treated as unix", in: "/var/run/crio/crio.sock", want: "unix:///var/run/crio/crio.sock"},
		{name: "tcp endpoint kept", in: "tcp://127.0.0.1:2381", want: "tcp://127.0.0.1:2381"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, normalizeContainerRuntimeEndpoint(tt.in))
		})
	}
}

func TestRequireKubeletInstalled(t *testing.T) {
	require.Error(t, requireKubeletInstalled(nil))
	require.Error(t, requireKubeletInstalled(&HostInfo{}))
	require.NoError(t, requireKubeletInstalled(&HostInfo{Kubelet: &KubeletInfo{Version: "Kubernetes v1.37.3"}}))
}

func TestExistingContainerRuntimeEndpoint(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte("kind: KubeletConfiguration\ncontainerRuntimeEndpoint: unix:///var/run/crio/crio.sock\n"), 0644))
	require.Equal(t, "unix:///var/run/crio/crio.sock", existingContainerRuntimeEndpoint(path))
	require.Equal(t, "", existingContainerRuntimeEndpoint(filepath.Join(dir, "missing.yaml")))
}

func TestKubeletConfigTemplateWithCRIEndpointOverride(t *testing.T) {
	for _, endpoint := range []string{"unix:///var/run/crio/crio.sock", "/var/run/crio/crio.sock"} {
		rendered, err := renderTemplateFromEmbed(NodeConfigs, "configassets/kubelet-config.yaml",
			kubeletConfigTemplateData("10.20.0.10", nil, endpoint))
		require.NoError(t, err)
		require.Contains(t, string(rendered), "containerRuntimeEndpoint: unix:///var/run/crio/crio.sock")
		require.Contains(t, string(rendered), "readOnlyPort: 0")
		require.Contains(t, string(rendered), "cgroupDriver: systemd")
		require.NotContains(t, string(rendered), "containerd.sock")
	}
}

func TestCrictlConfigTemplateWithCRIEndpointOverride(t *testing.T) {
	rendered, err := renderTemplateFromEmbed(NodeConfigs, "configassets/crictl.yaml", map[string]any{
		"Endpoint": resolveCrictlEndpoint("unix:///var/run/crio/crio.sock"),
	})
	require.NoError(t, err)
	require.Contains(t, string(rendered), "runtime-endpoint: unix:///var/run/crio/crio.sock")
	require.Contains(t, string(rendered), "image-endpoint: unix:///var/run/crio/crio.sock")
}

func TestIsPackageManagerLockError(t *testing.T) {
	lockErr := fmt.Errorf("install open-iscsi: apt-get install: exit status 100: E: Could not get lock /var/lib/dpkg/lock-frontend. It is held by process 976 (apt-get)\nE: Unable to acquire the dpkg frontend lock (/var/lib/dpkg/lock-frontend), is another process using it?")
	require.True(t, isPackageManagerLockError(lockErr))

	require.True(t, isPackageManagerLockError(fmt.Errorf("E: Could not get lock /var/lib/apt/lists/lock")))
	require.True(t, isPackageManagerLockError(fmt.Errorf("Unable to acquire the dpkg frontend lock")))
	require.False(t, isPackageManagerLockError(nil))
	require.False(t, isPackageManagerLockError(fmt.Errorf("install open-iscsi: package not found")))
	require.False(t, isPackageManagerLockError(fmt.Errorf("block devices unavailable")))
}
