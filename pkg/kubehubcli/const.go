package kubehubcli

// Component version tracking strategy (see README "Component version
// tracking"): containerd follows the LTS 2.3.x line at its max patch;
// runc and smolvm use the previous minor at its max patch (runc's
// upstream "latest-1" support tier: security + significant fixes);
// crictl stays aligned with the mainline Kubernetes version (1.37.x);
// gVisor installs from the latest channel with the minimum-release
// floor raised at scan time.
const (
	ContainerdVersion     = "2.3.9"
	RuncVersion           = "1.5.4"
	CrictlVersion         = "v1.37.0"
	ClusterDomain         = "cluster.local"
	StaticPodPath         = "/etc/kubernetes/manifests"
	CNIBinPath            = "/opt/cni/bin"
	KubeletConfigPath     = "/var/lib/kubelet/config.yaml"
	KubeletKubeconfigPath = "/var/lib/kubelet/kubeconfig"
	KubeletServicePath    = "/etc/systemd/system/kubelet.service"
	// KubeletServiceDropInPath sorts after package-managed kubeadm/kind
	// drop-ins so kubehubcli's ExecStart always wins.
	KubeletServiceDropInPath = "/etc/systemd/system/kubelet.service.d/99-kubehubcli.conf"
	PKIPath                  = "/etc/kubernetes/pki"
	KubeletPKIPath           = "/var/lib/kubelet/pki"
	ContainerdConfigPath     = "/etc/containerd/config.toml"

	// DefaultContainerRuntimeEndpoint is the CRI socket kubehubcli manages
	// by default (containerd). Hosts with a different runtime (e.g. CRI-O
	// at unix:///var/run/crio/crio.sock) override it via
	// JoinOptions.ContainerRuntimeEndpoint.
	DefaultContainerRuntimeEndpoint = "unix:///run/containerd/containerd.sock"

	ContainerdConfigBackupPath = ContainerdConfigPath + ".kubehubcli.bak"

	// GvisorReleaseURLBase is the gVisor release bucket. The path suffix is the
	// gVisor architecture name, see gvisorArch.
	GvisorReleaseURLBase = "https://storage.googleapis.com/gvisor/releases/release/latest"
	// GvisorMinimumRelease contains the fixes for the published gVisor escape
	// chain. Install from the latest channel, and never treat an older release
	// as current.
	GvisorMinimumRelease = "release-20261225.0"

	// GvisorBinDir is where the gVisor release tarball is unpacked to. runsc
	// resolves gvisor-bin/ relative to its own binary, so these must stay
	// together.
	GvisorBinDir = "/usr/local/bin"

	RunscBinaryPath         = GvisorBinDir + "/runsc"
	RunscShimBinaryPath     = GvisorBinDir + "/containerd-shim-runsc-v1"
	RunscSentryBinaryPath   = GvisorBinDir + "/gvisor-bin/gvisor_sentry"
	RunscConfigPath         = "/etc/containerd/runsc/config.toml"
	RunscStateDir           = "/run/containerd/runsc"
	GvisorRuntimeHandler    = "runsc"
	GvisorRuntimeType       = "io.containerd.runsc.v1"
	GvisorRuntimeOptionsURL = "io.containerd.runsc.v1.options"

	// smolvm is an opt-in sandbox runtime (like gVisor but KVM-based).
	// See https://github.com/smol-machines/smolvm
	SmolvmVersion        = "1.44.3"
	SmolvmReleaseURLBase = "https://github.com/smol-machines/smolvm/releases/download"
	SmolvmHandler        = "smolvm"
	SmolvmRuntimeType    = "io.containerd.smolvm.v2"
	SmolvmShimBinaryPath = "/usr/local/bin/containerd-shim-smolvm-v2"
	SmolvmStateDir       = "/var/lib/smolvm"

	smolvmConfigBeginMarker = "# BEGIN kubehubcli smolvm"
	smolvmConfigEndMarker   = "# END kubehubcli smolvm"
	smolvmConfigRangeRegex  = "/^# BEGIN kubehubcli smolvm$/,/^# END kubehubcli smolvm$/d"

	// containerd CRI plugin names differ between containerd 1.x and 2.x.
	containerdCRICPluginV1 = "io.containerd.grpc.v1.cri"
	containerdCRICPluginV2 = "io.containerd.cri.v1.runtime"

	// Markers delimiting the block kubehubcli manages in containerdConfigPath.
	gvisorConfigBeginMarker = "# BEGIN kubehubcli gvisor"
	gvisorConfigEndMarker   = "# END kubehubcli gvisor"
	gvisorConfigRangeRegex  = "/^# BEGIN kubehubcli gvisor$/,/^# END kubehubcli gvisor$/d"
)
