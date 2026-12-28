package kubehubcli

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSmolvmArch(t *testing.T) {
	arch, err := smolvmArch("amd64")
	require.NoError(t, err)
	require.Equal(t, "x86_64", arch)

	arch, err = smolvmArch("arm64")
	require.NoError(t, err)
	require.Equal(t, "arm64", arch)

	_, err = smolvmArch("riscv64")
	require.Error(t, err)
}

func TestVerifySHA256(t *testing.T) {
	dir := t.TempDir()
	archivePath := filepath.Join(dir, "smolvm.tar.gz")
	content := []byte("fake smolvm archive bytes")
	require.NoError(t, os.WriteFile(archivePath, content, 0644))

	sum := sha256.Sum256(content)
	otherSum := sha256.Sum256([]byte("other"))
	sumsPath := filepath.Join(dir, "checksums.sha256")
	good := fmt.Sprintf("%s  other-file.tar.gz\n%s  smolvm.tar.gz\n", hex.EncodeToString(otherSum[:]), hex.EncodeToString(sum[:]))
	require.NoError(t, os.WriteFile(sumsPath, []byte(good), 0644))
	require.NoError(t, verifySHA256(archivePath, sumsPath, "smolvm.tar.gz"))

	badPath := filepath.Join(dir, "bad.sha256")
	require.NoError(t, os.WriteFile(badPath, []byte("0000000000000000000000000000000000000000000000000000000000000000  smolvm.tar.gz\n"), 0644))
	require.Error(t, verifySHA256(archivePath, badPath, "smolvm.tar.gz"))

	require.Error(t, verifySHA256(archivePath, sumsPath, "missing.tar.gz"))
}

func TestRenderContainerdSmolvmRuntime(t *testing.T) {
	rendered := renderContainerdSmolvmRuntime(containerdCRICPluginV2)
	require.Contains(t, rendered, smolvmConfigBeginMarker)
	require.Contains(t, rendered, smolvmConfigEndMarker)
	require.Contains(t, rendered, "[plugins.'io.containerd.cri.v1.runtime'.containerd.runtimes.smolvm]")
	require.Contains(t, rendered, "runtime_type = 'io.containerd.smolvm.v2'")
	require.Contains(t, rendered, "sandboxer = 'podsandbox'")

	renderedV1 := renderContainerdSmolvmRuntime(containerdCRICPluginV1)
	require.Contains(t, renderedV1, "[plugins.'io.containerd.grpc.v1.cri'.containerd.runtimes.smolvm]")
}

func TestMergeNodeLabelsSmolvm(t *testing.T) {
	labels := mergeNodeLabels(nil, nil, false, true)
	require.Equal(t, "enabled", labels["runtime/smolvm"])
	require.NotContains(t, labels, "runtime/gvisor")

	labels = MergeNodeLabels(nil, nil, true)
	require.Equal(t, "enabled", labels["runtime/gvisor"])
	require.NotContains(t, labels, "runtime/smolvm")

	// Reconcile path: an existing smolvm label is preserved when the
	// merge runs without the smolvm flag.
	labels = MergeNodeLabels(map[string]string{"runtime/smolvm": "enabled"}, nil, true)
	require.Equal(t, "enabled", labels["runtime/smolvm"])
}

func TestMergeReconcileNodeLabels(t *testing.T) {
	existing := map[string]string{
		"zone":           "a",
		"runtime/gvisor": "enabled",
		"runtime/smolvm": "enabled",
	}

	// Disabling a runtime removes its label even when previously present.
	labels := MergeReconcileNodeLabels(existing, nil, ReconcileOptions{DisableGvisor: true, DisableSmolvm: true})
	require.NotContains(t, labels, "runtime/gvisor")
	require.NotContains(t, labels, "runtime/smolvm")
	require.Equal(t, "a", labels["zone"])

	// Enabling a runtime sets its label.
	labels = MergeReconcileNodeLabels(nil, nil, ReconcileOptions{InstallGvisor: true, InstallSmolvm: true})
	require.Equal(t, "enabled", labels["runtime/gvisor"])
	require.Equal(t, "enabled", labels["runtime/smolvm"])

	// Leaving smolvm alone (both false) preserves its existing label,
	// while the gVisor default-on toggle still applies.
	labels = MergeReconcileNodeLabels(existing, nil, ReconcileOptions{InstallGvisor: true})
	require.Equal(t, "enabled", labels["runtime/smolvm"])
	require.Equal(t, "enabled", labels["runtime/gvisor"])

	// Leaving both alone preserves both existing labels.
	labels = MergeReconcileNodeLabels(existing, nil, ReconcileOptions{})
	require.Equal(t, "enabled", labels["runtime/gvisor"])
	require.Equal(t, "enabled", labels["runtime/smolvm"])

	// A disable wins over an explicit label change for the same runtime,
	// and ordinary -key removals still apply.
	labels = MergeReconcileNodeLabels(existing,
		map[string]string{"runtime/gvisor": "enabled", "-zone": ""},
		ReconcileOptions{DisableGvisor: true})
	require.NotContains(t, labels, "runtime/gvisor")
	require.NotContains(t, labels, "zone")
	require.Equal(t, "enabled", labels["runtime/smolvm"])
}

func TestSmolvmUninstallPaths(t *testing.T) {
	require.Equal(t, []string{
		SmolvmShimBinaryPath,
		filepath.Join(GvisorBinDir, "agent-rootfs"),
		filepath.Join(GvisorBinDir, "lib"),
		SmolvmStateDir,
	}, smolvmUninstallPaths())
}
