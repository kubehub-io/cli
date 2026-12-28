package kubehubcli

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// smolvmArch maps the Go architecture onto the architecture name used by
// smolvm Linux release archives.
func smolvmArch(goarch string) (string, error) {
	switch goarch {
	case "amd64":
		return "x86_64", nil
	case "arm64":
		return "arm64", nil
	default:
		return "", fmt.Errorf("smolvm does not publish Linux builds for %s", goarch)
	}
}

// smolvmInstalled reports whether the smolvm shim and its runtime files
// (agent rootfs and libraries under SmolvmStateDir) are present.
func smolvmInstalled() bool {
	for _, path := range []string{
		SmolvmShimBinaryPath,
		filepath.Join(SmolvmStateDir, "agent-rootfs"),
		filepath.Join(SmolvmStateDir, "lib"),
	} {
		if _, err := os.Stat(path); err != nil {
			return false
		}
	}
	return true
}

// verifySHA256 checks the file at archivePath against the sha256sum entry
// for archiveName in the checksums file at sumsPath.
func verifySHA256(archivePath, sumsPath, archiveName string) error {
	raw, err := os.ReadFile(sumsPath)
	if err != nil {
		return fmt.Errorf("read checksum: %w", err)
	}

	var want string
	for _, line := range strings.Split(string(raw), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && strings.TrimPrefix(fields[1], "*") == archiveName {
			want = fields[0]
			break
		}
	}
	if want == "" {
		return fmt.Errorf("no checksum for %s in %s", archiveName, sumsPath)
	}
	if len(want) != sha256.Size*2 {
		return fmt.Errorf("unexpected checksum %q in %s", want, sumsPath)
	}

	f, err := os.Open(archivePath)
	if err != nil {
		return fmt.Errorf("open archive: %w", err)
	}
	defer f.Close()

	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return fmt.Errorf("hash archive: %w", err)
	}

	if got := hex.EncodeToString(h.Sum(nil)); !strings.EqualFold(got, want) {
		return fmt.Errorf("sha256 mismatch for %s: got %s, want %s", archivePath, got, want)
	}

	return nil
}

// installSmolvm downloads the pinned smolvm release, verifies its
// checksum, runs the bundled Kubernetes runtime installer, and adds the
// agent-rootfs/lib symlinks beside the shim that the release expects.
// See https://github.com/smol-machines/smolvm/releases/tag/v1.42.0
func installSmolvm() error {
	slog.Info("--- Installing smolvm ---")

	if smolvmInstalled() {
		slog.Info(fmt.Sprintf("smolvm %s already installed, skipping installation", SmolvmVersion))
		return nil
	}

	arch, err := smolvmArch(runtime.GOARCH)
	if err != nil {
		return err
	}

	archiveName := fmt.Sprintf("smolvm-%s-linux-%s.tar.gz", SmolvmVersion, arch)
	releaseBaseURL := fmt.Sprintf("%s/v%s", SmolvmReleaseURLBase, SmolvmVersion)

	tmpDir, err := os.MkdirTemp("", "kubehubcli-smolvm-*")
	if err != nil {
		return fmt.Errorf("create smolvm temp dir: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	archivePath := filepath.Join(tmpDir, archiveName)
	checksumsPath := filepath.Join(tmpDir, "checksums.sha256")

	slog.Info(fmt.Sprintf("Downloading %s from %s", archiveName, releaseBaseURL))

	if err := RunCmdCapture("curl", "-fsSL", releaseBaseURL+"/"+archiveName, "-o", archivePath); err != nil {
		return fmt.Errorf("download smolvm: %w", err)
	}

	if err := RunCmdCapture("curl", "-fsSL", releaseBaseURL+"/checksums.sha256", "-o", checksumsPath); err != nil {
		return fmt.Errorf("download smolvm checksum: %w", err)
	}

	if err := verifySHA256(archivePath, checksumsPath, archiveName); err != nil {
		return fmt.Errorf("verify smolvm archive: %w", err)
	}

	if err := RunCmdCapture("tar", "-xzf", archivePath, "-C", tmpDir); err != nil {
		return fmt.Errorf("extract smolvm: %w", err)
	}

	extractDir := filepath.Join(tmpDir, fmt.Sprintf("smolvm-%s-linux-%s", SmolvmVersion, arch))
	installer := filepath.Join(extractDir, "kubernetes", "install-k8s-runtime.sh")
	if _, err := os.Stat(installer); err != nil {
		return fmt.Errorf("smolvm archive does not contain kubernetes/install-k8s-runtime.sh: %w", err)
	}

	if err := RunCmdCapture("bash", "-lc", fmt.Sprintf("cd %s && ./kubernetes/install-k8s-runtime.sh --runtime-dir %s", extractDir, extractDir)); err != nil {
		return fmt.Errorf("install smolvm runtime: %w", err)
	}

	// The shim resolves its rootfs and libraries beside the shim
	// executable; the installer places them under SmolvmStateDir.
	for _, name := range []string{"agent-rootfs", "lib"} {
		linkPath := filepath.Join(GvisorBinDir, name)
		if err := RunCmdCapture("ln", "-sfn", filepath.Join(SmolvmStateDir, name), linkPath); err != nil {
			return fmt.Errorf("link smolvm %s: %w", name, err)
		}
	}

	if _, err := os.Stat(SmolvmShimBinaryPath); err != nil {
		return fmt.Errorf("verify smolvm shim: %w", err)
	}

	if _, err := os.Stat("/dev/kvm"); err != nil {
		slog.Warn("warning: /dev/kvm not found; smolvm guests require KVM (nested virtualization may be needed on cloud VMs)")
	}

	slog.Info(fmt.Sprintf("smolvm %s installed: %s", SmolvmVersion, SmolvmShimBinaryPath))

	return nil
}

// installSmolvmRuntime installs smolvm and registers the smolvm runtime
// handler with containerd. It does not restart containerd; callers that
// need the change live must call ensureContainerd afterwards.
func installSmolvmRuntime(info *HostInfo) error {
	if err := installSmolvm(); err != nil {
		return fmt.Errorf("install smolvm: %w", err)
	}

	if err := configureContainerdSmolvm(info); err != nil {
		return fmt.Errorf("configure smolvm: %w", err)
	}

	return nil
}

// InstallSmolvm installs smolvm on this host and registers the smolvm
// runtime handler with containerd, restarting containerd so the handler
// is live. It is the day-2 entry point used when a node is already
// joined to a cluster.
func InstallSmolvm() error {
	info, err := DetectHost()
	if err != nil {
		return fmt.Errorf("detect host: %w", err)
	}

	if info.Containerd == nil {
		return fmt.Errorf("containerd is not installed on this host, cannot register the smolvm runtime handler")
	}

	if err := installSmolvmRuntime(info); err != nil {
		return err
	}

	if err := ensureContainerd(); err != nil {
		return fmt.Errorf("ensure containerd: %w", err)
	}

	return nil
}

// smolvmUninstallPaths lists the files installSmolvm places on the host:
// the containerd shim, the agent-rootfs/lib symlinks beside the shim (in
// GvisorBinDir, where the shim resolves them), and the smolvm state dir.
func smolvmUninstallPaths() []string {
	return []string{
		SmolvmShimBinaryPath,
		filepath.Join(GvisorBinDir, "agent-rootfs"),
		filepath.Join(GvisorBinDir, "lib"),
		SmolvmStateDir,
	}
}

func removeSmolvmFiles() error {
	return removePaths(smolvmUninstallPaths()...)
}

// uninstallSmolvmRuntime removes the smolvm containerd handler block and
// the smolvm files from this host. It does not restart containerd; callers
// that need the handler gone live must call ensureContainerd afterwards.
func uninstallSmolvmRuntime() error {
	slog.Info("--- Uninstalling smolvm ---")

	if err := removeContainerdRuntimeBlock(ContainerdConfigPath, smolvmConfigRangeRegex, "smolvm"); err != nil {
		return err
	}
	if err := removeSmolvmFiles(); err != nil {
		return err
	}
	slog.Info("smolvm uninstalled")
	return nil
}

// UninstallSmolvm removes smolvm from this host: it deletes the smolvm
// containerd handler block, the shim, the agent-rootfs/lib symlinks beside
// the shim and the smolvm state, then restarts containerd so the handler
// is gone. It is the day-2 entry point mirroring InstallSmolvm, used by
// `node reconcile --disable-smolvm`. It is idempotent when smolvm is absent.
func UninstallSmolvm() error {
	info, err := DetectHost()
	if err != nil {
		return fmt.Errorf("detect host: %w", err)
	}

	if info.Containerd == nil {
		return fmt.Errorf("containerd is not installed on this host, cannot remove the smolvm runtime handler")
	}

	if err := uninstallSmolvmRuntime(); err != nil {
		return err
	}

	if err := ensureContainerd(); err != nil {
		return fmt.Errorf("ensure containerd: %w", err)
	}

	return nil
}

// SmolvmRuntimeClassHint logs how to opt workloads into the smolvm runtime.
func SmolvmRuntimeClassHint() {
	slog.Info("smolvm is installed. Enable it per workload with a RuntimeClass:")
	slog.Info(fmt.Sprintf("  handler: %s, shim: %s", SmolvmHandler, SmolvmShimBinaryPath))
}

// configureContainerdSmolvm registers the smolvm runtime handler with
// containerd in a kubehubcli-managed config block.
func configureContainerdSmolvm(info *HostInfo) error {
	slog.Info("--- Configuring smolvm runtime in containerd ---")

	plugin := containerdCRICPlugin(info.Containerd)

	// Drop a previously managed block so re-running join stays idempotent.
	if err := removeContainerdRuntimeBlock(ContainerdConfigPath, smolvmConfigRangeRegex, "smolvm"); err != nil {
		return err
	}

	section := renderContainerdSmolvmRuntime(plugin)
	if err := appendFileAsRoot(ContainerdConfigPath, []byte(section)); err != nil {
		return fmt.Errorf("append smolvm config: %w", err)
	}

	slog.Info(fmt.Sprintf("containerd runtime handler %q configured via %s", SmolvmHandler, plugin))

	return nil
}

// renderContainerdSmolvmRuntime builds the containerd config block that
// makes smolvm available to Kubernetes through the RuntimeClass handler.
func renderContainerdSmolvmRuntime(plugin string) string {
	runtimePath := fmt.Sprintf("plugins.'%s'.containerd.runtimes.%s", plugin, SmolvmHandler)

	var b strings.Builder

	b.WriteString("\n")
	b.WriteString(smolvmConfigBeginMarker + "\n")
	fmt.Fprintf(&b, "# smolvm sandbox runtime, see %s/v%s\n", SmolvmReleaseURLBase, SmolvmVersion)
	fmt.Fprintf(&b, "[%s]\n", runtimePath)
	fmt.Fprintf(&b, "  runtime_type = '%s'\n", SmolvmRuntimeType)
	b.WriteString("  sandboxer = 'podsandbox'\n")
	b.WriteString(smolvmConfigEndMarker + "\n")

	return b.String()
}
