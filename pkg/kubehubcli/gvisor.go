package kubehubcli

import (
	"crypto/sha512"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
)

var containerdVersionRe = regexp.MustCompile(`\bv(\d+)\.(\d+)`)
var gvisorReleaseVersionRe = regexp.MustCompile(`\brelease-(\d{8})\.(\d+)\b`)

// gvisorArch maps the Go architecture onto the architecture name used by the
// gVisor release bucket.
func gvisorArch(goarch string) (string, error) {
	switch goarch {
	case "amd64":
		return "x86_64", nil
	case "arm64":
		return "aarch64", nil
	default:
		return "", fmt.Errorf("gVisor does not publish builds for %s", goarch)
	}
}

// containerdMajorVersion extracts the major version from the output of
// `containerd --version`, e.g. "containerd github.com/containerd/containerd
// v2.3.6 <sha>". It returns 0 when the version cannot be determined.
func containerdMajorVersion(version string) int {
	m := containerdVersionRe.FindStringSubmatch(version)
	if m == nil {
		return 0
	}
	major, err := strconv.Atoi(m[1])
	if err != nil {
		return 0
	}
	return major
}

// containerdCRICPlugin returns the containerd CRI plugin name for the detected
// containerd. containerd 2.x moved the runtime tables under the new CRI plugin.
func containerdCRICPlugin(info *ContainerdInfo) string {
	if info != nil && containerdMajorVersion(info.Version) == 1 {
		return containerdCRICPluginV1
	}
	return containerdCRICPluginV2
}

// installedGvisorVersion returns the release reported by runsc, or an empty
// string if runsc is missing, cannot be executed, or reports an unrecognized
// version.
func installedGvisorVersion() string {
	output, err := exec.Command(RunscBinaryPath, "--version").CombinedOutput()
	if err != nil {
		return ""
	}
	match := gvisorReleaseVersionRe.FindStringSubmatch(string(output))
	if match == nil {
		return ""
	}
	return match[0]
}

func gvisorVersionAtLeast(version, minimum string) bool {
	versionMatch := gvisorReleaseVersionRe.FindStringSubmatch(version)
	minimumMatch := gvisorReleaseVersionRe.FindStringSubmatch(minimum)
	if versionMatch == nil || minimumMatch == nil {
		return false
	}
	if versionMatch[1] != minimumMatch[1] {
		return versionMatch[1] > minimumMatch[1]
	}
	versionPoint, err := strconv.Atoi(versionMatch[2])
	if err != nil {
		return false
	}
	minimumPoint, err := strconv.Atoi(minimumMatch[2])
	if err != nil {
		return false
	}
	return versionPoint >= minimumPoint
}

// gvisorInstalled reports whether runsc, the containerd shim and the gVisor
// sidecars are present and runsc is at or above the minimum secure release.
func gvisorInstalled() bool {
	for _, path := range []string{RunscBinaryPath, RunscShimBinaryPath, RunscSentryBinaryPath} {
		if _, err := os.Stat(path); err != nil {
			return false
		}
	}
	return gvisorVersionAtLeast(installedGvisorVersion(), GvisorMinimumRelease)
}

// installGvisor downloads the latest gVisor release and installs runsc, the
// containerd shim and the gvisor-bin/ sidecars into /usr/local/bin.
// See https://gvisor.dev/docs/user_guide/install/
func installGvisor() error {
	slog.Info("--- Installing gVisor ---")

	currentVersion := installedGvisorVersion()
	if gvisorInstalled() {
		slog.Info(fmt.Sprintf("gVisor %s already installed, skipping installation", currentVersion))
		return nil
	}
	if currentVersion != "" {
		slog.Info(fmt.Sprintf("Updating gVisor %s to the latest release (minimum required: %s)", currentVersion, GvisorMinimumRelease))
	}

	arch, err := gvisorArch(runtime.GOARCH)
	if err != nil {
		return err
	}

	archive := "gvisor.tar.zstd"
	tarFilter := "--zstd"
	if _, err := exec.LookPath("zstd"); err != nil {
		slog.Warn("warning: zstd not found, falling back to gvisor.tar.bz2")
		archive = "gvisor.tar.bz2"
		tarFilter = "-j"
	}

	baseURL := fmt.Sprintf("%s/%s", GvisorReleaseURLBase, arch)
	archivePath := filepath.Join("/tmp", archive)
	checksumPath := archivePath + ".sha512"

	slog.Info(fmt.Sprintf("Downloading %s from %s", archive, baseURL))

	if err := RunCmdCapture("curl", "-fsSL", baseURL+"/"+archive, "-o", archivePath); err != nil {
		return fmt.Errorf("download gvisor: %w", err)
	}

	if err := RunCmdCapture("curl", "-fsSL", baseURL+"/"+archive+".sha512", "-o", checksumPath); err != nil {
		return fmt.Errorf("download gvisor checksum: %w", err)
	}

	if err := verifySHA512(archivePath, checksumPath); err != nil {
		return fmt.Errorf("verify gvisor archive: %w", err)
	}

	if err := RunCmd("mkdir", "-p", GvisorBinDir); err != nil {
		return fmt.Errorf("create %s: %w", GvisorBinDir, err)
	}

	// The tarball unpacks runsc, containerd-shim-runsc-v1 and gvisor-bin/
	// sidecars at the top level. They have to land in the same directory:
	// runsc resolves gvisor-bin/ relative to its own binary.
	if err := RunCmdCapture("tar", tarFilter, "-xf", archivePath, "-C", GvisorBinDir); err != nil {
		return fmt.Errorf("extract gvisor: %w", err)
	}

	for _, path := range []string{RunscBinaryPath, RunscShimBinaryPath, filepath.Join(GvisorBinDir, "gvisor-bin")} {
		if err := RunCmdCapture("chmod", "-R", "0755", path); err != nil {
			return fmt.Errorf("chmod %s: %w", path, err)
		}
	}

	for _, path := range []string{archivePath, checksumPath} {
		if err := os.Remove(path); err != nil {
			slog.Warn(fmt.Sprintf("warning: remove %s: %v", path, err))
		}
	}

	output, err := exec.Command(RunscBinaryPath, "--version").CombinedOutput()
	if err != nil {
		return fmt.Errorf("verify runsc: %w", err)
	}
	installedVersion := strings.TrimSpace(string(output))
	if !gvisorVersionAtLeast(installedVersion, GvisorMinimumRelease) {
		return fmt.Errorf("installed gVisor version %q is below the required minimum %s", installedVersion, GvisorMinimumRelease)
	}
	slog.Info(fmt.Sprintf("gVisor installed: %s", installedVersion))

	return nil
}

// verifySHA512 checks the file at archivePath against the checksum published in
// the `sha512sum` formatted file at sumPath.
func verifySHA512(archivePath, sumPath string) error {
	raw, err := os.ReadFile(sumPath)
	if err != nil {
		return fmt.Errorf("read checksum: %w", err)
	}

	fields := strings.Fields(string(raw))
	if len(fields) == 0 {
		return fmt.Errorf("empty checksum file %s", sumPath)
	}

	want := fields[0]
	if len(want) != sha512.Size*2 {
		return fmt.Errorf("unexpected checksum %q in %s", want, sumPath)
	}

	f, err := os.Open(archivePath)
	if err != nil {
		return fmt.Errorf("open archive: %w", err)
	}
	defer f.Close()

	h := sha512.New()
	if _, err := io.Copy(h, f); err != nil {
		return fmt.Errorf("hash archive: %w", err)
	}

	if got := hex.EncodeToString(h.Sum(nil)); !strings.EqualFold(got, want) {
		return fmt.Errorf("sha512 mismatch for %s: got %s, want %s", archivePath, got, want)
	}

	return nil
}

// installGvisorRuntime installs gVisor and registers the runsc runtime handler
// with containerd. It does not restart containerd; callers that need the change
// live must call ensureContainerd afterwards.
func installGvisorRuntime(info *HostInfo) error {
	if err := installGvisor(); err != nil {
		return fmt.Errorf("install gvisor: %w", err)
	}

	if err := configureContainerdGvisor(info); err != nil {
		return fmt.Errorf("configure gvisor: %w", err)
	}

	return nil
}

// InstallGvisor installs gVisor on this host and registers the runsc runtime
// handler with containerd, restarting containerd so the handler is live. It is
// the day-2 entry point used when a node is already joined to a cluster.
func InstallGvisor() error {
	info, err := DetectHost()
	if err != nil {
		return fmt.Errorf("detect host: %w", err)
	}

	if info.Containerd == nil {
		return fmt.Errorf("containerd is not installed on this host, cannot register the runsc runtime handler")
	}

	if err := installGvisorRuntime(info); err != nil {
		return err
	}

	if err := ensureContainerd(); err != nil {
		return fmt.Errorf("ensure containerd: %w", err)
	}

	return nil
}

// GvisorRuntimeClassHint logs how to opt workloads into the runsc runtime.
// Callers emit it at the end of a successful run so it lands directly above
// that command's completion message.
func GvisorRuntimeClassHint() {
	slog.Info("gVisor is installed. Enable it per workload with a RuntimeClass:")
	slog.Info(fmt.Sprintf("  handler: %s, runsc: %s", GvisorRuntimeHandler, RunscBinaryPath))
}

// configureContainerdGvisor registers the runsc runtime handler with containerd
// and writes the runsc shim configuration it points at.
// See https://gvisor.dev/docs/user_guide/containerd/quick_start/
func configureContainerdGvisor(info *HostInfo) error {
	slog.Info("--- Configuring gVisor runtime in containerd ---")

	plugin := containerdCRICPlugin(info.Containerd)

	if err := RunCmd("mkdir", "-p", filepath.Dir(RunscConfigPath)); err != nil {
		return fmt.Errorf("create runsc config dir: %w", err)
	}

	if err := writeFileAsRoot(RunscConfigPath, []byte(renderRunscConfig(IsSystemdManaged())), 0644); err != nil {
		return fmt.Errorf("write runsc config: %w", err)
	}
	slog.Info(fmt.Sprintf("runsc configuration written to %s", RunscConfigPath))

	// Drop a previously managed block so re-running join stays idempotent.
	if err := removeContainerdRuntimeBlock(ContainerdConfigPath, gvisorConfigRangeRegex, "gvisor"); err != nil {
		return err
	}

	section := renderContainerdGvisorRuntime(plugin)
	if err := appendFileAsRoot(ContainerdConfigPath, []byte(section)); err != nil {
		return fmt.Errorf("append gvisor config: %w", err)
	}

	slog.Info(fmt.Sprintf("containerd runtime handler %q configured via %s", GvisorRuntimeHandler, plugin))

	return nil
}

// renderRunscConfig builds the shim configuration read by
// containerd-shim-runsc-v1. Values under [runsc_config] are passed to runsc as
// --flag=value, see https://gvisor.dev/docs/user_guide/containerd/configuration/
func renderRunscConfig(systemdManaged bool) string {
	var b strings.Builder

	b.WriteString("# Managed by kubehubcli, do not edit.\n")
	fmt.Fprintf(&b, "binary_name = %q\n", RunscBinaryPath)
	fmt.Fprintf(&b, "root = %q\n", RunscStateDir)
	b.WriteString("log_level = \"info\"\n")

	if systemdManaged {
		b.WriteString("\n[runsc_config]\n  systemd-cgroup = \"true\"\n")
	}

	return b.String()
}

// renderContainerdGvisorRuntime builds the containerd config block that makes
// runsc available to Kubernetes through the RuntimeClass handler.
func renderContainerdGvisorRuntime(plugin string) string {
	runtimePath := fmt.Sprintf("plugins.'%s'.containerd.runtimes.%s", plugin, GvisorRuntimeHandler)

	var b strings.Builder

	b.WriteString("\n")
	b.WriteString(gvisorConfigBeginMarker + "\n")
	b.WriteString("# gVisor sandbox runtime, see https://gvisor.dev/docs/user_guide/containerd/quick_start/\n")
	fmt.Fprintf(&b, "[%s]\n", runtimePath)
	fmt.Fprintf(&b, "  runtime_type = '%s'\n", GvisorRuntimeType)
	b.WriteString("  pod_annotations = ['dev.gvisor.*']\n")
	fmt.Fprintf(&b, "  [%s.options]\n", runtimePath)
	fmt.Fprintf(&b, "    TypeUrl = '%s'\n", GvisorRuntimeOptionsURL)
	fmt.Fprintf(&b, "    ConfigPath = '%s'\n", RunscConfigPath)
	b.WriteString(gvisorConfigEndMarker + "\n")

	return b.String()
}

// removeContainerdRuntimeBlock drops the kubehubcli-managed marker block
// for a runtime (e.g. gVisor, smolvm) from the containerd config at
// configPath. The config is backed up first (once per day, so repeated
// runs cannot overwrite the original), then the marker-range is deleted
// with sed. It is idempotent: a config without the block is left unchanged.
func removeContainerdRuntimeBlock(configPath, rangeRegex, name string) error {
	if err := backupFileAsRoot(configPath); err != nil {
		return err
	}
	if _, err := os.Stat(configPath); err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("stat %s: %w", configPath, err)
	}
	if err := RunCmdCapture("sed", "-i", rangeRegex, configPath); err != nil {
		return fmt.Errorf("remove %s config block: %w", name, err)
	}
	return nil
}

// removePaths removes each path (file, symlink or directory tree) with
// rm -rf, so missing paths are not an error. A symlink argument removes
// the link itself, not its target.
func removePaths(paths ...string) error {
	for _, path := range paths {
		if err := RunCmdCapture("rm", "-rf", path); err != nil {
			return fmt.Errorf("remove %s: %w", path, err)
		}
	}
	return nil
}

// gvisorUninstallPaths lists the files installGvisor places on the host:
// the runsc binary, the containerd shim, the gvisor-bin sidecar directory
// (resolved relative to runsc), and the runsc shim config.
func gvisorUninstallPaths() []string {
	return []string{
		RunscBinaryPath,
		RunscShimBinaryPath,
		filepath.Join(GvisorBinDir, "gvisor-bin"),
		RunscConfigPath,
	}
}

func removeGvisorFiles() error {
	return removePaths(gvisorUninstallPaths()...)
}

// uninstallGvisorRuntime removes the runsc containerd handler block and
// the gVisor files from this host. It does not restart containerd; callers
// that need the handler gone live must call ensureContainerd afterwards.
func uninstallGvisorRuntime() error {
	slog.Info("--- Uninstalling gVisor ---")

	if err := removeContainerdRuntimeBlock(ContainerdConfigPath, gvisorConfigRangeRegex, "gvisor"); err != nil {
		return err
	}
	if err := removeGvisorFiles(); err != nil {
		return err
	}
	slog.Info("gVisor uninstalled")
	return nil
}

// UninstallGvisor removes gVisor from this host: it deletes the runsc
// containerd handler block, the runsc binaries/sidecars and the runsc
// config, then restarts containerd so the handler is gone. It is the
// day-2 entry point mirroring InstallGvisor, used by `node reconcile
// --disable-gvisor`. It is idempotent when gVisor is absent.
func UninstallGvisor() error {
	info, err := DetectHost()
	if err != nil {
		return fmt.Errorf("detect host: %w", err)
	}

	if info.Containerd == nil {
		return fmt.Errorf("containerd is not installed on this host, cannot remove the runsc runtime handler")
	}

	if err := uninstallGvisorRuntime(); err != nil {
		return err
	}

	if err := ensureContainerd(); err != nil {
		return fmt.Errorf("ensure containerd: %w", err)
	}

	return nil
}
