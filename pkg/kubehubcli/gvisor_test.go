package kubehubcli

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestGvisorArch(t *testing.T) {
	arch, err := gvisorArch("amd64")
	require.NoError(t, err)
	require.Equal(t, "x86_64", arch)

	arch, err = gvisorArch("arm64")
	require.NoError(t, err)
	require.Equal(t, "aarch64", arch)

	_, err = gvisorArch("riscv64")
	require.Error(t, err)
}

func TestGvisorVersionAtLeast(t *testing.T) {
	tests := []struct {
		version string
		want    bool
	}{
		{"runsc version release-20261116.0", false},
		{GvisorMinimumRelease, true},
		{"runsc version " + GvisorMinimumRelease, true},
		{"unknown", false},
	}
	for _, tt := range tests {
		require.Equal(t, tt.want, gvisorVersionAtLeast(tt.version, GvisorMinimumRelease), tt.version)
	}
}

func TestContainerdMajorVersion(t *testing.T) {
	tests := []struct {
		version string
		want    int
	}{
		{"containerd github.com/containerd/containerd v2.3.6 0d4bd6d0a1b0e0e2", 2},
		{"containerd github.com/containerd/containerd v1.7.27 7c2c8a2", 1},
		{"", 0},
		{"unknown", 0},
	}

	for _, tt := range tests {
		require.Equal(t, tt.want, containerdMajorVersion(tt.version), tt.version)
	}
}

func TestContainerdCRICPlugin(t *testing.T) {
	require.Equal(t, containerdCRICPluginV2, containerdCRICPlugin(nil))
	require.Equal(t, containerdCRICPluginV2, containerdCRICPlugin(&ContainerdInfo{Version: "containerd v2.3.6"}))
	require.Equal(t, containerdCRICPluginV1, containerdCRICPlugin(&ContainerdInfo{Version: "containerd v1.7.27"}))
}

func TestRenderRunscConfig(t *testing.T) {
	systemd := renderRunscConfig(true)
	require.Contains(t, systemd, `binary_name = "/usr/local/bin/runsc"`)
	require.Contains(t, systemd, "[runsc_config]")
	require.Contains(t, systemd, `systemd-cgroup = "true"`)

	noSystemd := renderRunscConfig(false)
	require.NotContains(t, noSystemd, "[runsc_config]")
}

func TestRenderContainerdGvisorRuntime(t *testing.T) {
	out := renderContainerdGvisorRuntime(containerdCRICPluginV2)

	require.Contains(t, out, gvisorConfigBeginMarker)
	require.Contains(t, out, gvisorConfigEndMarker)
	require.Contains(t, out, "[plugins.'io.containerd.cri.v1.runtime'.containerd.runtimes.runsc]")
	require.Contains(t, out, "runtime_type = 'io.containerd.runsc.v1'")
	require.Contains(t, out, "pod_annotations = ['dev.gvisor.*']")
	require.Contains(t, out, "TypeUrl = 'io.containerd.runsc.v1.options'")
	require.Contains(t, out, "ConfigPath = '/etc/containerd/runsc/config.toml'")

	v1 := renderContainerdGvisorRuntime(containerdCRICPluginV1)
	require.Contains(t, v1, "[plugins.'io.containerd.grpc.v1.cri'.containerd.runtimes.runsc]")
}

func TestVerifySHA512(t *testing.T) {
	const sum = "b55a3d22c8e01b8cb615dcf7b10022285f998f5ffcef787f8c0b4d9268435db2641f442cb6a0aa4e33574e5b4b446bce45ec5a81a2f2e3127520bb2753153bc6"

	dir := t.TempDir()
	archivePath := filepath.Join(dir, "gvisor.tar.zstd")
	sumPath := archivePath + ".sha512"

	require.NoError(t, os.WriteFile(archivePath, []byte("hello gvisor"), 0644))
	require.NoError(t, os.WriteFile(sumPath, []byte(sum+"  gvisor.tar.zstd\n"), 0644))
	require.NoError(t, verifySHA512(archivePath, sumPath))

	require.NoError(t, os.WriteFile(archivePath, []byte("tampered"), 0644))
	require.Error(t, verifySHA512(archivePath, sumPath))

	require.NoError(t, os.WriteFile(sumPath, []byte("not-a-checksum\n"), 0644))
	require.Error(t, verifySHA512(archivePath, sumPath))

	require.NoError(t, os.WriteFile(sumPath, []byte(" \n"), 0644))
	require.Error(t, verifySHA512(archivePath, sumPath))
}

func TestGvisorInstalled(t *testing.T) {
	require.False(t, gvisorInstalled())
}

func TestGvisorUninstallPaths(t *testing.T) {
	require.Equal(t, []string{
		RunscBinaryPath,
		RunscShimBinaryPath,
		filepath.Join(GvisorBinDir, "gvisor-bin"),
		RunscConfigPath,
	}, gvisorUninstallPaths())
}

func TestRemoveContainerdRuntimeBlock(t *testing.T) {
	withEUID(t, 0)

	configPath := filepath.Join(t.TempDir(), "config.toml")
	content := "# base containerd config\n" +
		renderContainerdGvisorRuntime(containerdCRICPluginV2) +
		renderContainerdSmolvmRuntime(containerdCRICPluginV2)
	require.NoError(t, os.WriteFile(configPath, []byte(content), 0o644))

	// Removing the gVisor block leaves the base config and smolvm block.
	require.NoError(t, removeContainerdRuntimeBlock(configPath, gvisorConfigRangeRegex, "gvisor"))
	data, err := os.ReadFile(configPath)
	require.NoError(t, err)
	require.NotContains(t, string(data), gvisorConfigBeginMarker)
	require.NotContains(t, string(data), "runtimes.runsc")
	require.Contains(t, string(data), "# base containerd config")
	require.Contains(t, string(data), smolvmConfigBeginMarker)
	require.Contains(t, string(data), "runtimes.smolvm")

	// Idempotent: removing an absent block succeeds and changes nothing,
	// and the once-per-day backup still holds the original content.
	require.NoError(t, removeContainerdRuntimeBlock(configPath, gvisorConfigRangeRegex, "gvisor"))
	dataAgain, err := os.ReadFile(configPath)
	require.NoError(t, err)
	require.Equal(t, string(data), string(dataAgain))

	backups, err := filepath.Glob(configPath + ".*.bak")
	require.NoError(t, err)
	require.Len(t, backups, 1)
	backup, err := os.ReadFile(backups[0])
	require.NoError(t, err)
	require.Contains(t, string(backup), gvisorConfigBeginMarker)
	require.Contains(t, string(backup), smolvmConfigBeginMarker)

	// A missing config file is a no-op, not an error.
	missingPath := filepath.Join(t.TempDir(), "config.toml")
	require.NoError(t, removeContainerdRuntimeBlock(missingPath, gvisorConfigRangeRegex, "gvisor"))

	// Removing the smolvm block leaves only the base config.
	require.NoError(t, removeContainerdRuntimeBlock(configPath, smolvmConfigRangeRegex, "smolvm"))
	data, err = os.ReadFile(configPath)
	require.NoError(t, err)
	require.NotContains(t, string(data), smolvmConfigBeginMarker)
	require.Contains(t, string(data), "# base containerd config")
}

func TestRemovePaths(t *testing.T) {
	withEUID(t, 0)

	dir := t.TempDir()
	file := filepath.Join(dir, "runsc")
	require.NoError(t, os.WriteFile(file, []byte("binary"), 0o755))
	tree := filepath.Join(dir, "gvisor-bin")
	require.NoError(t, os.MkdirAll(tree, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(tree, "gvisor_sentry"), []byte("sentry"), 0o755))
	// A symlink beside a shim, like smolvm's agent-rootfs/lib links: the
	// link must go, its target must survive (state is removed separately).
	target := filepath.Join(dir, "state", "lib")
	require.NoError(t, os.MkdirAll(target, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(target, "libfoo.so"), []byte("lib"), 0o644))
	link := filepath.Join(dir, "lib")
	require.NoError(t, os.Symlink(target, link))
	missing := filepath.Join(dir, "does-not-exist")

	require.NoError(t, removePaths(file, tree, link, missing))

	for _, path := range []string{file, tree, link} {
		_, err := os.Lstat(path)
		require.ErrorIs(t, err, os.ErrNotExist, path)
	}
	_, err := os.Stat(filepath.Join(target, "libfoo.so"))
	require.NoError(t, err, "symlink target must survive link removal")

	// Idempotent on already-removed paths.
	require.NoError(t, removePaths(file, tree, link, missing))
}
