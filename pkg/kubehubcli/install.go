package kubehubcli

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"text/template"
	"time"

	"github.com/gogrlx/snack"
	"github.com/gogrlx/snack/detect"
	v202611 "github.com/kubehub-io/kubehubcli/pkg/clientlib/v202611"
	"golang.org/x/mod/semver"
)

var currentEUID = os.Geteuid

func sudoArgs(cmd ...string) []string {
	if currentEUID() == 0 {
		return cmd
	}
	return append([]string{"sudo"}, cmd...)
}

func snackOptions(opts ...snack.Option) []snack.Option {
	if currentEUID() != 0 {
		opts = append(opts, snack.WithSudo())
	}
	return opts
}

var execSysctl = func(args ...string) error {
	return RunCmdCapture(args[0], args[1:]...)
}

// execModprobe loads kernel modules. It delegates to execSysctl so callers
// (and tests) can mock it the same way sysctl is mocked.
var execModprobe = func(args ...string) error {
	return execSysctl(args...)
}

// reloadSysctl applies sysctl settings. procps sysctl supports --system,
// BusyBox (Alpine) only supports -p <file>.
func reloadSysctl(files ...string) error {
	if err := execSysctl("sysctl", "--system"); err == nil {
		if err := execModprobe("modprobe", "br_netfilter"); err != nil {
			slog.Error("modprobe br_netfilter failed", "error", err)
		}
		return nil
	}
	if len(files) == 0 {
		if err := execModprobe("modprobe", "br_netfilter"); err != nil {
			slog.Error("modprobe br_netfilter failed", "error", err)
		}
		return nil
	}
	args := append([]string{"sysctl", "-p"}, files...)
	if err := execSysctl(args...); err != nil {
		return err
	}
	if err := execModprobe("modprobe", "br_netfilter"); err != nil {
		slog.Error("modprobe br_netfilter failed", "error", err)
	}
	return nil
}

func RunCmd(name string, args ...string) error {
	cmd := exec.Command(sudoArgs(name)[0], append(sudoArgs(name)[1:], args...)...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	return nil
}

func RunCmdCapture(name string, args ...string) error {
	cmd := exec.Command(sudoArgs(name)[0], append(sudoArgs(name)[1:], args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s: %w, output: %s", name, err, string(out))
	}
	return nil
}

func writeFileAsRoot(path string, data []byte, perm os.FileMode) error {
	cmd := exec.Command(sudoArgs("tee")[0], append(sudoArgs("tee")[1:], path)...)
	cmd.Stdin = bytes.NewReader(data)
	cmd.Stdout = io.Discard
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	if err := RunCmdCapture("chmod", fmt.Sprintf("%o", perm), path); err != nil {
		return fmt.Errorf("chmod %s: %w", path, err)
	}
	return nil
}

func appendFileAsRoot(path string, data []byte) error {
	args := sudoArgs("tee", "-a", path)
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Stdin = bytes.NewReader(data)
	cmd.Stdout = io.Discard
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("append %s: %w", path, err)
	}
	return nil
}

type JoinOptions struct {
	ClusterName   string
	NodeIP        string
	OIDCIssuerURL string
	OIDCClientID  string
	Token         string
	ServerURL     string
	WaitMessage   string
	Verbose       bool
	DeviceMode    bool
	InstallGvisor bool
	// InstallSmolvm opt-in installs the smolvm KVM sandbox runtime
	// (containerd shim + handler registration) and labels the node
	// runtime/smolvm=enabled, mirroring InstallGvisor. Disabled by
	// default; forced off in bootstrap-only mode.
	InstallSmolvm bool
	Labels        map[string]string
	Annotations   map[string]string

	// BootstrapOnly skips all software installation and host setup
	// (sysctl, containerd/runc/gVisor/crictl/iscsi, kubelet/kubectl
	// install, CNI dirs): it writes only PKI files, kubelet/
	// controller-manager/scheduler kubeconfigs, the kubelet config,
	// static pod manifests, then (re)starts kubelet. It requires a
	// pre-installed kubelet and disables gVisor installation/labels.
	BootstrapOnly bool

	// ContainerRuntimeEndpoint overrides the CRI endpoint written to the
	// kubelet config (and crictl config), e.g.
	// "unix:///var/run/crio/crio.sock" for CRI-O. A bare socket path is
	// treated as a unix socket. Empty means the containerd default, or
	// the endpoint already present in an existing kubelet config when
	// refreshing node configuration.
	ContainerRuntimeEndpoint string
}

// ReconcileOptions describes the desired optional-runtime state for
// `node reconcile`. gVisor is on by default: InstallGvisor is set unless
// DisableGvisor (--disable-gvisor) is passed, in which case gVisor is
// uninstalled. smolvm is opt-in: InstallSmolvm (--install-smolvm) installs
// it, DisableSmolvm (--disable-smolvm) uninstalls it, and both false leaves
// smolvm state (and any existing runtime/smolvm label) untouched.
type ReconcileOptions struct {
	InstallGvisor bool
	DisableGvisor bool
	InstallSmolvm bool
	DisableSmolvm bool
}

// Validate rejects contradictory runtime toggles.
func (o ReconcileOptions) Validate() error {
	if o.InstallGvisor && o.DisableGvisor {
		return fmt.Errorf("--install-gvisor and --disable-gvisor cannot both be set")
	}
	if o.InstallSmolvm && o.DisableSmolvm {
		return fmt.Errorf("--install-smolvm and --disable-smolvm cannot both be set")
	}
	return nil
}

// MergeNodeLabels applies label changes to an existing label set. A label
// argument beginning with "-" removes that label; all other arguments ensure
// the label has the requested value.
func MergeNodeLabels(existing, changes map[string]string, gvisorEnabled bool) map[string]string {
	return mergeNodeLabels(existing, changes, gvisorEnabled, false)
}

// MergeReconcileNodeLabels is the label merge for `node reconcile`: like
// MergeNodeLabels, but a disabled runtime loses its label even if it was
// previously present on the node, while a left-alone runtime (both flags
// false, only possible for smolvm) keeps any existing label.
func MergeReconcileNodeLabels(existing, changes map[string]string, opts ReconcileOptions) map[string]string {
	labels := applyNodeLabelChanges(existing, changes)
	switch {
	case opts.DisableGvisor:
		delete(labels, "runtime/gvisor")
	case opts.InstallGvisor:
		labels["runtime/gvisor"] = "enabled"
	}
	switch {
	case opts.DisableSmolvm:
		delete(labels, "runtime/smolvm")
	case opts.InstallSmolvm:
		labels["runtime/smolvm"] = "enabled"
	}
	return labels
}

// mergeNodeLabels is MergeNodeLabels plus the opt-in smolvm runtime label.
// Labels reach the node both via API registration (Node spec meta) and via
// the kubelet service --node-labels cmdline, mirroring runtime/gvisor.
func mergeNodeLabels(existing, changes map[string]string, gvisorEnabled, smolvmEnabled bool) map[string]string {
	labels := applyNodeLabelChanges(existing, changes)
	if gvisorEnabled {
		labels["runtime/gvisor"] = "enabled"
	}
	if smolvmEnabled {
		labels["runtime/smolvm"] = "enabled"
	}
	return labels
}

func applyNodeLabelChanges(existing, changes map[string]string) map[string]string {
	labels := make(map[string]string, len(existing)+len(changes)+2)
	for key, value := range existing {
		labels[key] = value
	}
	for key, value := range changes {
		if strings.HasPrefix(key, "-") {
			delete(labels, strings.TrimPrefix(key, "-"))
			continue
		}
		labels[key] = value
	}
	return labels
}

// Host-side seams for the already-joined join reconcile path, so tests can
// exercise it without touching the host. Production defaults are the real
// implementations, mirroring the var seams in cmd/kubehubcli/cmd_node.go.
var (
	detectHostForJoin               = DetectHost
	ensureKernelSettingsForJoin     = EnsureKernelSettings
	ensureRuncForJoin               = EnsureRunc
	refreshContainerdForJoin        = RefreshContainerd
	refreshCrictlForJoin            = RefreshCrictl
	installGvisorForJoin            = InstallGvisor
	installSmolvmForJoin            = InstallSmolvm
	refreshNodeConfigurationForJoin = refreshNodeConfiguration
	refreshBootstrapOnlyForJoin     = refreshBootstrapOnlyNodeConfiguration
)

func JoinCluster(opts *JoinOptions) error {
	ctx := context.Background()

	token := opts.Token
	if token == "" {
		auth := NewAuthenticator(opts.OIDCIssuerURL, opts.OIDCClientID).WithVerbose(opts.Verbose).WithDeviceMode(opts.DeviceMode)
		var err error
		token, err = auth.Authenticate(ctx)
		if err != nil {
			return fmt.Errorf("authentication: %w", err)
		}
	}

	client, err := v202611.NewClient(opts.ServerURL)
	if err != nil {
		return fmt.Errorf("create client: %w", err)
	}

	authHeader := func(ctx context.Context, req *http.Request) error {
		req.Header.Set("Authorization", "Bearer "+token)
		return nil
	}

	slog.Info("=== Checking Cluster ===")
	clusterResp, err := client.GetCluster(ctx, opts.ClusterName, authHeader)
	if err != nil {
		return fmt.Errorf("get cluster: %w", err)
	}
	if clusterResp.StatusCode != http.StatusOK {
		errMsg := v202611.ParseErrorResponse(clusterResp)
		clusterResp.Body.Close()
		return fmt.Errorf("cluster %s not found: %s", opts.ClusterName, errMsg)
	}
	var clusterInfo v202611.Cluster
	if err := json.NewDecoder(clusterResp.Body).Decode(&clusterInfo); err != nil {
		clusterResp.Body.Close()
		return fmt.Errorf("decode cluster response: %w", err)
	}
	clusterResp.Body.Close()
	slog.Info(fmt.Sprintf("Cluster %s found", opts.ClusterName))

	return joinNodeToCluster(client, authHeader, opts, &clusterInfo, true)
}

func JoinClusterWithCluster(opts *JoinOptions, clusterInfo *v202611.Cluster) error {
	token := opts.Token
	if token == "" {
		auth := NewAuthenticator(opts.OIDCIssuerURL, opts.OIDCClientID).WithVerbose(opts.Verbose).WithDeviceMode(opts.DeviceMode)
		var err error
		token, err = auth.Authenticate(context.Background())
		if err != nil {
			return fmt.Errorf("authentication: %w", err)
		}
	}

	client, err := v202611.NewClient(opts.ServerURL)
	if err != nil {
		return fmt.Errorf("create client: %w", err)
	}

	authHeader := func(ctx context.Context, req *http.Request) error {
		req.Header.Set("Authorization", "Bearer "+token)
		return nil
	}

	return joinNodeToCluster(client, authHeader, opts, clusterInfo, false)
}

// joinNodeToCluster joins this host to a cluster. reconcileIfAlreadyJoined is
// true only for `node join` (JoinCluster): a host that already joined is then
// reconciled against the target cluster instead of erroring. The setup path
// (JoinClusterWithCluster) passes false so creating a new cluster on an
// already-joined host stays an error, as before.
func joinNodeToCluster(client *v202611.Client, authHeader v202611.RequestEditorFn, opts *JoinOptions, clusterInfo *v202611.Cluster, reconcileIfAlreadyJoined bool) error {
	slog.Info("=== Joining Cluster ===")
	slog.Info(fmt.Sprintf("Cluster: %s", opts.ClusterName))

	hostname, err := os.Hostname()
	if err != nil {
		return fmt.Errorf("get hostname: %w", err)
	}
	slog.Info(fmt.Sprintf("Hostname: %s", hostname))

	info, err := detectHostForJoin()
	if err != nil {
		return fmt.Errorf("detect host: %w", err)
	}

	if info.Kubelet != nil && info.Kubelet.Bootstrap == "yes" {
		if !reconcileIfAlreadyJoined {
			return fmt.Errorf("host already joined to a cluster. Clean up first")
		}
		slog.Info("Host is already joined to a cluster; reconciling its configuration instead of joining again")
		return reconcileAlreadyJoinedNode(client, authHeader, opts, clusterInfo, info, hostname)
	}

	if opts.BootstrapOnly {
		opts.InstallGvisor = false
		opts.InstallSmolvm = false
		if err := requireKubeletInstalled(info); err != nil {
			return err
		}
		slog.Info("Bootstrap-only mode: kubelet is pre-installed; skipping network setup and all software installation")
	}

	ctx := context.Background()

	var preflight *PreflightResult
	if !opts.BootstrapOnly {
		preflight, err = RunPreflightChecks(ctx, client, authHeader, opts, clusterInfo, info)
		if err != nil {
			if errors.Is(err, ErrRebootRequested) {
				return err
			}
			slog.Warn(fmt.Sprintf("warning: preflight checks: %v", err))
		}

		if err := checkExistingNodesNetwork(ctx, client, authHeader, opts, info); err != nil {
			return fmt.Errorf("join check: %w", err)
		}
	}

	nodeIP := opts.NodeIP
	if nodeIP != "" {
		slog.Info(fmt.Sprintf("Validating IP: %s", nodeIP))
		if err := ValidateNodeIP(nodeIP); err != nil {
			return fmt.Errorf("node IP validation: %w", err)
		}
		slog.Info("IP validated successfully")
	} else if len(info.HostIPs) > 0 {
		nodeIP = info.HostIPs[0]
	}

	laptop := isLaptop()
	componentVersion := ResolveClusterComponentVersion(clusterInfo)
	plan := newJoinPlan(info, opts, preflight, laptop, clusterInfo, componentVersion)
	if err := confirmJoinPlan(plan); err != nil {
		return err
	}
	if preflight != nil {
		preflight.applyNetworkSetup()
	}

	getResp, err := client.GetNode(ctx, opts.ClusterName, hostname, authHeader)
	if err != nil {
		return fmt.Errorf("get node: %w", err)
	}

	if getResp.StatusCode == http.StatusOK {
		var existingNode v202611.Node
		if err := json.NewDecoder(getResp.Body).Decode(&existingNode); err != nil {
			getResp.Body.Close()
			return fmt.Errorf("decode existing node: %w", err)
		}
		getResp.Body.Close()

		var existingIP string
		if existingNode.Spec != nil && existingNode.Spec.Meta != nil && existingNode.Spec.Meta.Ipv4 != nil {
			existingIP = *existingNode.Spec.Meta.Ipv4
		}

		if existingIP != nodeIP {
			return fmt.Errorf("node %s already exists with IP %s, cannot join with IP %s.", hostname, existingIP, nodeIP)
		}

		slog.Info("Node already registered with matching IP, skipping registration")
	} else if getResp.StatusCode == http.StatusNotFound {
		getResp.Body.Close()

		nodeReq := v202611.Node{
			Metadata: &v202611.NodeMetadata{
				Name: &hostname,
			},
			Spec: &v202611.NodeSpec{
				Os:   &info.OS,
				Arch: &info.Arch,
				Meta: &v202611.NodeInfo{
					Ipv4:   &nodeIP,
					Labels: ptrMap(mergeNodeLabels(nil, opts.Labels, opts.InstallGvisor, opts.InstallSmolvm)),
				},
				Annotations: ptrMap(opts.Annotations),
				Hardware:    hostHardwareToV202607(info.Hardware),
			},
		}

		createResp, err := client.CreateNode(ctx, opts.ClusterName, nodeReq, authHeader)
		if err != nil {
			return fmt.Errorf("create node: %w", err)
		}

		if createResp.StatusCode != http.StatusOK {
			errMsg := v202611.ParseErrorResponse(createResp)
			createResp.Body.Close()
			return fmt.Errorf("create node failed: %s", errMsg)
		}
		createResp.Body.Close()

		slog.Info("Node created successfully!")
	} else {
		errMsg := v202611.ParseErrorResponse(getResp)
		getResp.Body.Close()
		return fmt.Errorf("get node failed: %s", errMsg)
	}

	bootstrapSecret, err := bootstrapNodeWithRetry(ctx, client, authHeader, opts.ClusterName, hostname, opts.WaitMessage)
	if err != nil {
		return err
	}

	slog.Info("Node bootstrapped successfully!")
	slog.Info(fmt.Sprintf("Cluster DNS: %s", ptrStr(bootstrapSecret.ClusterDNS)))

	podCIDR, serviceCIDR, kubeDNSDefaultIP := resolveClusterCIDRs(clusterInfo)

	componentVersion = ResolveClusterComponentVersion(clusterInfo)
	controllerImage := fmt.Sprintf("registry.k8s.io/kube-controller-manager:%s", componentVersion)
	schedulerImage := fmt.Sprintf("registry.k8s.io/kube-scheduler:%s", componentVersion)

	if err := checkConnectivity(ptrStr(bootstrapSecret.ClusterDNS)); err != nil {
		slog.Warn(fmt.Sprintf("warning: connectivity check failed: %v", err))
	}

	if err := storeCerts(bootstrapSecret); err != nil {
		return fmt.Errorf("store certs: %w", err)
	}

	if laptop && !opts.BootstrapOnly {
		if err := configureLogind(); err != nil {
			return fmt.Errorf("configure logind: %w", err)
		}
	}

	if !opts.BootstrapOnly {
		if err := applySysctl(); err != nil {
			return fmt.Errorf("apply sysctl: %w", err)
		}
	}

	if _, err := generateKubeletConfig(hostname, ptrStr(bootstrapSecret.ClusterDNS), kubeDNSDefaultIP, bootstrapSecret.ComponentConfig, opts.ContainerRuntimeEndpoint); err != nil {
		return fmt.Errorf("generate kubelet config: %w", err)
	}

	if err := generateSchedulerKubeconfig(ptrStr(bootstrapSecret.ClusterDNS)); err != nil {
		return fmt.Errorf("generate scheduler kubeconfig: %w", err)
	}

	if err := generateControllerManagerKubeconfig(ptrStr(bootstrapSecret.ClusterDNS)); err != nil {
		return fmt.Errorf("generate controller-manager kubeconfig: %w", err)
	}

	if err := createStaticPods(podCIDR, serviceCIDR, controllerImage, schedulerImage, bootstrapSecret.ComponentConfig); err != nil {
		return fmt.Errorf("create static pods: %w", err)
	}

	if opts.BootstrapOnly {
		if err := restartKubeletForBootstrap(MergeNodeLabels(nil, opts.Labels, false)); err != nil {
			return fmt.Errorf("restart kubelet: %w", err)
		}
		slog.Info("Bootstrap-only join complete: PKI, kubeconfigs, kubelet config, and static pods written; kubelet restarted. Check status with: systemctl status kubelet")
		slog.Info("=== Join Complete ===")
		return nil
	}

	if err := EnsureRunc(info); err != nil {
		return fmt.Errorf("install runc: %w", err)
	}

	if info.Containerd == nil {
		if err := installContainerd(); err != nil {
			return fmt.Errorf("install containerd: %w", err)
		}
	} else {
		slog.Info("containerd already installed, skipping installation")
	}

	if err := configureContainerd(info); err != nil {
		return fmt.Errorf("configure containerd: %w", err)
	}

	if opts.InstallGvisor {
		if err := installGvisorRuntime(info); err != nil {
			return err
		}
	}

	if opts.InstallSmolvm {
		if err := installSmolvmRuntime(info); err != nil {
			return err
		}
	}

	if err := installIscsiadm(); err != nil {
		return fmt.Errorf("install iscsiadm: %w", err)
	}

	if err := installCrictl(opts.ContainerRuntimeEndpoint); err != nil {
		return fmt.Errorf("install crictl: %w", err)
	}

	if err := ensureContainerd(); err != nil {
		return fmt.Errorf("ensure containerd: %w", err)
	}

	if err := ensureCNIBinDir(); err != nil {
		return fmt.Errorf("create CNI bin directory: %w", err)
	}

	if err := installKubelet(componentVersion, opts.Verbose); err != nil {
		return fmt.Errorf("install kubelet: %w", err)
	}

	if err := installKubectl(componentVersion, opts.Verbose); err != nil {
		return fmt.Errorf("install kubectl: %w", err)
	}

	if err := enableKubelet(mergeNodeLabels(nil, opts.Labels, opts.InstallGvisor, opts.InstallSmolvm)); err != nil {
		return fmt.Errorf("enable kubelet: %w", err)
	}

	if opts.InstallGvisor {
		GvisorRuntimeClassHint()
	}
	if opts.InstallSmolvm {
		SmolvmRuntimeClassHint()
	}
	slog.Info("Kubelet has been started. Check status with: systemctl status kubelet")
	slog.Info("=== Join Complete ===")
	return nil
}

// bootstrapNodeWithRetry fetches the node bootstrap secret, retrying while
// the node registration propagates. Shared by the fresh join path and the
// bootstrap-only already-joined reconcile path.
func bootstrapNodeWithRetry(ctx context.Context, client *v202611.Client, authHeader v202611.RequestEditorFn, clusterName, hostname, waitMessage string) (v202611.BootstrapSecretResponse, error) {
	var bootstrapSecret v202611.BootstrapSecretResponse

	const maxAttempts = 30
	var lastErr error
	waitMsg := waitMessage
	if waitMsg == "" {
		waitMsg = "Retrying bootstrap"
	}

	for attempt := 0; attempt < maxAttempts; attempt++ {
		if attempt > 0 {
			wait := time.Duration(attempt*2) * time.Second
			slog.Info(fmt.Sprintf("%s in %v (attempt %d/%d)...", waitMsg, wait, attempt+1, maxAttempts))
			time.Sleep(wait)
		}

		bootstrapResp, err := client.BootstrapNode(ctx, clusterName, hostname, authHeader)
		if err != nil {
			lastErr = fmt.Errorf("bootstrap node: %w", err)
			continue
		}

		if bootstrapResp.StatusCode != http.StatusOK {
			bootstrapResp.Body.Close()
			lastErr = fmt.Errorf("bootstrap failed: %s", v202611.ParseErrorResponse(bootstrapResp))
			continue
		}

		if err := json.NewDecoder(bootstrapResp.Body).Decode(&bootstrapSecret); err != nil {
			bootstrapResp.Body.Close()
			lastErr = fmt.Errorf("decode bootstrap response: %w", err)
			continue
		}
		bootstrapResp.Body.Close()

		lastErr = nil
		break
	}

	if lastErr != nil {
		return bootstrapSecret, lastErr
	}
	return bootstrapSecret, nil
}

// reconcileAlreadyJoinedNode handles `node join` on a host that is already
// joined to a cluster: instead of erroring, it verifies the node is registered
// in the target cluster and refreshes its configuration and software, like
// `node reconcile`. A node that is not registered in the target cluster, or
// whose registered IP differs from this host, fails rather than overwriting
// another cluster's setup blindly.
func reconcileAlreadyJoinedNode(client *v202611.Client, authHeader v202611.RequestEditorFn, opts *JoinOptions, clusterInfo *v202611.Cluster, info *HostInfo, hostname string) error {
	ctx := context.Background()

	if opts.BootstrapOnly {
		opts.InstallGvisor = false
		opts.InstallSmolvm = false
		if err := requireKubeletInstalled(info); err != nil {
			return err
		}
		slog.Info("Bootstrap-only mode: kubelet is pre-installed; skipping network setup and all software installation")
	}

	nodeIP := opts.NodeIP
	if nodeIP != "" {
		slog.Info(fmt.Sprintf("Validating IP: %s", nodeIP))
		if err := ValidateNodeIP(nodeIP); err != nil {
			return fmt.Errorf("node IP validation: %w", err)
		}
		slog.Info("IP validated successfully")
	} else if info != nil && len(info.HostIPs) > 0 {
		nodeIP = info.HostIPs[0]
	}

	getResp, err := client.GetNode(ctx, opts.ClusterName, hostname, authHeader)
	if err != nil {
		return fmt.Errorf("get node: %w", err)
	}

	var existingNode v202611.Node
	switch getResp.StatusCode {
	case http.StatusOK:
		if err := json.NewDecoder(getResp.Body).Decode(&existingNode); err != nil {
			getResp.Body.Close()
			return fmt.Errorf("decode existing node: %w", err)
		}
		getResp.Body.Close()
	case http.StatusNotFound:
		getResp.Body.Close()
		return fmt.Errorf("host is already joined to a cluster but node %s was not found in cluster %s: this host appears to be joined to a different cluster (or its registration here was removed); run 'kubehubcli reset' on this host and re-join, or join the cluster this host is already joined to", hostname, opts.ClusterName)
	default:
		errMsg := v202611.ParseErrorResponse(getResp)
		getResp.Body.Close()
		return fmt.Errorf("get node failed: %s", errMsg)
	}

	var existingIP string
	if existingNode.Spec != nil && existingNode.Spec.Meta != nil && existingNode.Spec.Meta.Ipv4 != nil {
		existingIP = *existingNode.Spec.Meta.Ipv4
	}
	if existingIP != nodeIP {
		return fmt.Errorf("node %s already exists with IP %s, cannot join with IP %s.", hostname, existingIP, nodeIP)
	}
	slog.Info("Node already registered with matching IP; reconciling its configuration")

	var existingLabels map[string]string
	if existingNode.Spec != nil && existingNode.Spec.Meta != nil && existingNode.Spec.Meta.Labels != nil {
		existingLabels = *existingNode.Spec.Meta.Labels
	}
	labels := mergeNodeLabels(existingLabels, opts.Labels, opts.InstallGvisor, opts.InstallSmolvm)

	var existingAnnotations map[string]string
	if existingNode.Spec != nil && existingNode.Spec.Annotations != nil {
		existingAnnotations = *existingNode.Spec.Annotations
	}
	// Annotations use the same merge semantics as labels, including "-key"
	// removals, just without the runtime labels mergeNodeLabels can add.
	annotations := mergeNodeLabels(existingAnnotations, opts.Annotations, false, false)

	labelsChanged := !maps.Equal(existingLabels, labels)
	annotationsChanged := !maps.Equal(existingAnnotations, annotations)

	componentVersion := ResolveClusterComponentVersion(clusterInfo)
	var plan JoinPlan
	if opts.BootstrapOnly {
		plan = newJoinPlan(info, opts, nil, false)
	} else {
		plan = NewReconcilePlan(info, opts.InstallGvisor, componentVersion)
		if opts.InstallSmolvm {
			plan.Software = append(plan.Software, JoinPlanItem{Summary: "smolvm runtime (containerd-shim-smolvm-v2)"})
		}
	}
	plan.Title = "NODE JOIN RECONCILE PLAN"
	if err := confirmJoinPlan(plan); err != nil {
		return err
	}

	if opts.BootstrapOnly {
		if err := refreshBootstrapOnlyForJoin(ctx, client, authHeader, opts, clusterInfo, hostname, labels); err != nil {
			return fmt.Errorf("refresh node configuration (bootstrap-only): %w", err)
		}
	} else {
		if err := ensureKernelSettingsForJoin(); err != nil {
			return fmt.Errorf("ensure kernel settings: %w", err)
		}
		if err := ensureRuncForJoin(info); err != nil {
			return fmt.Errorf("ensure runc: %w", err)
		}
		if err := refreshCrictlForJoin(info); err != nil {
			return fmt.Errorf("refresh crictl: %w", err)
		}
		if err := refreshContainerdForJoin(info); err != nil {
			return fmt.Errorf("refresh containerd: %w", err)
		}
		if opts.InstallGvisor {
			if err := installGvisorForJoin(); err != nil {
				return err
			}
		}
		if opts.InstallSmolvm {
			if err := installSmolvmForJoin(); err != nil {
				return err
			}
		}
		if err := refreshNodeConfigurationForJoin(ctx, client, authHeader, opts.ClusterName, hostname, labels, opts.ContainerRuntimeEndpoint); err != nil {
			return fmt.Errorf("refresh node configuration: %w", err)
		}
	}

	if labelsChanged || annotationsChanged {
		nodeMeta := &v202611.NodeInfo{Labels: &labels}
		var osName, arch *string
		var hardware *v202611.HardwareInfo
		var taints *[]v202611.Taint
		if existingNode.Spec != nil {
			osName = existingNode.Spec.Os
			arch = existingNode.Spec.Arch
			hardware = existingNode.Spec.Hardware
			taints = existingNode.Spec.Taints
			if existingNode.Spec.Meta != nil {
				nodeMeta.Ipv4 = existingNode.Spec.Meta.Ipv4
			}
		}
		nodeName := &hostname
		if existingNode.Metadata != nil && existingNode.Metadata.Name != nil {
			nodeName = existingNode.Metadata.Name
		}
		nodeRequest := v202611.Node{
			Metadata: &v202611.NodeMetadata{
				Name: nodeName,
			},
			Spec: &v202611.NodeSpec{
				Os:          osName,
				Arch:        arch,
				Hardware:    hardware,
				Taints:      taints,
				Meta:        nodeMeta,
				Annotations: ptrMap(annotations),
			},
		}

		var nodeETag string
		if existingNode.Metadata != nil && existingNode.Metadata.Etag != nil {
			nodeETag = *existingNode.Metadata.Etag
		}
		putResp, err := client.UpdateNode(ctx, opts.ClusterName, hostname, nodeRequest, authHeader, func(ctx context.Context, req *http.Request) error {
			if nodeETag != "" {
				req.Header.Set("If-Match", nodeETag)
			}
			return nil
		})
		if err != nil {
			return fmt.Errorf("update node: %w", err)
		}
		if putResp.StatusCode != http.StatusOK && putResp.StatusCode != http.StatusNoContent {
			errMsg := v202611.ParseErrorResponse(putResp)
			putResp.Body.Close()
			return fmt.Errorf("update node failed: %s", errMsg)
		}
		putResp.Body.Close()
		slog.Info("Node registration updated with reconciled labels/annotations")
	}

	if !opts.BootstrapOnly {
		if opts.InstallGvisor {
			GvisorRuntimeClassHint()
		}
		if opts.InstallSmolvm {
			SmolvmRuntimeClassHint()
		}
	}
	slog.Info(fmt.Sprintf("Node %s reconciled in cluster %s", hostname, opts.ClusterName))
	slog.Info("=== Join Complete ===")
	return nil
}

// refreshBootstrapOnlyNodeConfiguration refreshes PKI, kubelet and
// control-plane kubeconfigs, the kubelet config, and static pods for an
// already-joined host under --bootstrap-only, then restarts kubelet. It
// installs no software, mirroring the bootstrap-only fresh join path. The
// kubelet config preserves an existing container-runtime endpoint unless
// opts.ContainerRuntimeEndpoint overrides it (see
// resolveContainerRuntimeEndpoint).
func refreshBootstrapOnlyNodeConfiguration(ctx context.Context, client *v202611.Client, authHeader v202611.RequestEditorFn, opts *JoinOptions, clusterInfo *v202611.Cluster, hostname string, labels map[string]string) error {
	bootstrapSecret, err := bootstrapNodeWithRetry(ctx, client, authHeader, opts.ClusterName, hostname, opts.WaitMessage)
	if err != nil {
		return err
	}
	slog.Info("Node bootstrapped successfully!")
	slog.Info(fmt.Sprintf("Cluster DNS: %s", ptrStr(bootstrapSecret.ClusterDNS)))

	if err := storeCerts(bootstrapSecret); err != nil {
		return fmt.Errorf("store certs: %w", err)
	}

	podCIDR, serviceCIDR, kubeDNSDefaultIP := resolveClusterCIDRs(clusterInfo)
	componentVersion := ResolveClusterComponentVersion(clusterInfo)
	controllerImage := fmt.Sprintf("registry.k8s.io/kube-controller-manager:%s", componentVersion)
	schedulerImage := fmt.Sprintf("registry.k8s.io/kube-scheduler:%s", componentVersion)

	if _, err := generateKubeletConfig(hostname, ptrStr(bootstrapSecret.ClusterDNS), kubeDNSDefaultIP, bootstrapSecret.ComponentConfig, opts.ContainerRuntimeEndpoint); err != nil {
		return fmt.Errorf("generate kubelet config: %w", err)
	}

	if err := generateSchedulerKubeconfig(ptrStr(bootstrapSecret.ClusterDNS)); err != nil {
		return fmt.Errorf("generate scheduler kubeconfig: %w", err)
	}

	if err := generateControllerManagerKubeconfig(ptrStr(bootstrapSecret.ClusterDNS)); err != nil {
		return fmt.Errorf("generate controller-manager kubeconfig: %w", err)
	}

	if err := createStaticPods(podCIDR, serviceCIDR, controllerImage, schedulerImage, bootstrapSecret.ComponentConfig); err != nil {
		return fmt.Errorf("create static pods: %w", err)
	}

	if err := restartKubeletForBootstrap(labels); err != nil {
		return fmt.Errorf("restart kubelet: %w", err)
	}
	return nil
}

// ResolveClusterComponentVersion returns the Kubernetes version advertised by
// the cluster API server.
func ResolveClusterComponentVersion(clusterInfo *v202611.Cluster) string {
	if clusterInfo.Status != nil && clusterInfo.Status.ControlPlaneComponents != nil {
		for _, name := range []string{"kubeApiserver", "kube-apiserver", "kube_apiserver"} {
			apiSrv, ok := (*clusterInfo.Status.ControlPlaneComponents)[name]
			if ok && apiSrv.Version != nil && *apiSrv.Version != "" {
				return *apiSrv.Version
			}
		}
	}
	return ""
}

func resolveClusterCIDRs(clusterInfo *v202611.Cluster) (podCIDR, svcCIDR, dnsIP string) {
	podCIDR = "10.10.0.0/16"
	svcCIDR = "10.20.0.0/16"
	dnsIP = "10.20.0.10"
	if clusterInfo.Spec != nil && clusterInfo.Spec.Network != nil {
		if clusterInfo.Spec.Network.PodCIDR != nil && *clusterInfo.Spec.Network.PodCIDR != "" {
			podCIDR = *clusterInfo.Spec.Network.PodCIDR
		}
		if clusterInfo.Spec.Network.ServiceCIDR != nil && *clusterInfo.Spec.Network.ServiceCIDR != "" {
			svcCIDR = *clusterInfo.Spec.Network.ServiceCIDR
		}
		if clusterInfo.Spec.Network.KubeDNSServiceIP != nil && *clusterInfo.Spec.Network.KubeDNSServiceIP != "" {
			dnsIP = *clusterInfo.Spec.Network.KubeDNSServiceIP
		}
	}
	return
}

func storeCerts(resp v202611.BootstrapSecretResponse) error {
	slog.Info("--- Storing certificates ---")

	if err := RunCmd("mkdir", "-p", PKIPath); err != nil {
		return err
	}
	if err := RunCmd("mkdir", "-p", KubeletPKIPath); err != nil {
		return err
	}

	if resp.CaCert != nil && *resp.CaCert != "" {
		data, err := base64.StdEncoding.DecodeString(*resp.CaCert)
		if err != nil {
			return fmt.Errorf("decode ca cert: %w", err)
		}
		if err := writeFileAsRoot(filepath.Join(KubeletPKIPath, "ca.crt"), data, 0644); err != nil {
			return fmt.Errorf("write ca.crt: %w", err)
		}
		if err := writeFileAsRoot(filepath.Join(PKIPath, "ca.crt"), data, 0644); err != nil {
			return fmt.Errorf("write ca.crt to pki: %w", err)
		}
	}

	if resp.CertPairs != nil {
		saveCertPair := func(name string, pair *v202611.CertPair) error {
			if pair == nil {
				return nil
			}
			if pair.TlsCrt != nil {
				data, err := base64.StdEncoding.DecodeString(*pair.TlsCrt)
				if err != nil {
					return fmt.Errorf("decode %s crt: %w", name, err)
				}
				crtPath := filepath.Join(KubeletPKIPath, name+".crt")
				if err := writeFileAsRoot(crtPath, data, 0644); err != nil {
					return fmt.Errorf("write %s.crt: %w", name, err)
				}
			}
			if pair.TlsKey != nil {
				data, err := base64.StdEncoding.DecodeString(*pair.TlsKey)
				if err != nil {
					return fmt.Errorf("decode %s key: %w", name, err)
				}
				keyPath := filepath.Join(KubeletPKIPath, name+".key")
				if err := writeFileAsRoot(keyPath, data, 0600); err != nil {
					return fmt.Errorf("write %s.key: %w", name, err)
				}
			}
			return nil
		}

		for _, pair := range []struct {
			name   string
			cert   *v202611.CertPair
			pkiDir bool
		}{
			{"kubelet", resp.CertPairs.Kubelet, false},
			{"kube-scheduler", resp.CertPairs.Scheduler, true},
			{"kube-controller-manager", resp.CertPairs.ControllerManager, true},
		} {
			if err := saveCertPair(pair.name, pair.cert); err != nil {
				return err
			}
			if pair.pkiDir {
				if pair.cert != nil {
					if err := copyFile(filepath.Join(KubeletPKIPath, pair.name+".crt"), filepath.Join(PKIPath, pair.name+".crt")); err != nil {
						return fmt.Errorf("copy cert: %w", err)
					}
					if err := copyFile(filepath.Join(KubeletPKIPath, pair.name+".key"), filepath.Join(PKIPath, pair.name+".key")); err != nil {
						return fmt.Errorf("copy key: %w", err)
					}
					if err := RunCmdCapture("chmod", "600", filepath.Join(PKIPath, pair.name+".key")); err != nil {
						return fmt.Errorf("chmod key: %w", err)
					}
				}
			}
		}
	}

	return nil
}

func applySysctl() error {
	slog.Info("--- Applying sysctl settings ---")

	data, err := NodeConfigs.ReadFile("configassets/98-kubernetes.conf")
	if err != nil {
		return fmt.Errorf("read sysctl config: %w", err)
	}

	if err := writeFileAsRoot("/etc/sysctl.d/98-kubernetes.conf", data, 0644); err != nil {
		return err
	}

	if err := reloadSysctl("/etc/sysctl.d/98-kubernetes.conf"); err != nil {
		return err
	}

	slog.Info("sysctl settings applied")
	return nil
}

// EnsureKernelSettings ensures the kernel module and sysctl settings a
// fresh join applies (see applySysctl and reloadSysctl): it loads
// br_netfilter first — the net.bridge.bridge-nf-call-* sysctls only exist
// once the module is loaded — then writes and applies
// /etc/sysctl.d/98-kubernetes.conf. It is idempotent, and a failure to
// load the module or apply the settings is returned as an error so
// `node reconcile` fails instead of reporting success on a broken node.
// Persistence matches join: the sysctl file survives reboot, while join
// loads the module at join time and writes no modules-load.d entry.
func EnsureKernelSettings() error {
	slog.Info("--- Ensuring Kubernetes kernel settings ---")
	if err := execModprobe("modprobe", "br_netfilter"); err != nil {
		return fmt.Errorf("load kernel module br_netfilter: %w", err)
	}
	if err := applySysctl(); err != nil {
		return fmt.Errorf("apply sysctl: %w", err)
	}
	return nil
}

// normalizeContainerRuntimeEndpoint returns a full CRI endpoint: explicit
// endpoints are kept as-is, a bare socket path is treated as a unix socket,
// and empty means the managed default (containerd).
func normalizeContainerRuntimeEndpoint(endpoint string) string {
	endpoint = strings.TrimSpace(endpoint)
	if endpoint == "" {
		return DefaultContainerRuntimeEndpoint
	}
	if strings.Contains(endpoint, "://") {
		return endpoint
	}
	return "unix://" + endpoint
}

// resolveContainerRuntimeEndpoint picks the effective endpoint: an explicit
// override wins; otherwise an endpoint already recorded in the existing
// kubelet config is preserved (so refreshes don't clobber a CRI-O socket
// back to containerd); otherwise the default.
func resolveContainerRuntimeEndpoint(endpoint string) string {
	if strings.TrimSpace(endpoint) != "" {
		return normalizeContainerRuntimeEndpoint(endpoint)
	}
	if existing := existingContainerRuntimeEndpoint(KubeletConfigPath); existing != "" {
		return normalizeContainerRuntimeEndpoint(existing)
	}
	return DefaultContainerRuntimeEndpoint
}

// resolveCrictlEndpoint mirrors resolveContainerRuntimeEndpoint for
// /etc/crictl.yaml: explicit override wins, otherwise preserve the
// endpoint in an existing crictl config, otherwise the default.
func resolveCrictlEndpoint(endpoint string) string {
	if strings.TrimSpace(endpoint) != "" {
		return normalizeContainerRuntimeEndpoint(endpoint)
	}
	if existing := existingCrictlRuntimeEndpoint("/etc/crictl.yaml"); existing != "" {
		return normalizeContainerRuntimeEndpoint(existing)
	}
	if existing := existingContainerRuntimeEndpoint(KubeletConfigPath); existing != "" {
		return normalizeContainerRuntimeEndpoint(existing)
	}
	return DefaultContainerRuntimeEndpoint
}

func existingCrictlRuntimeEndpoint(configPath string) string {
	data, err := os.ReadFile(configPath)
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, "runtime-endpoint:") {
			return strings.TrimSpace(strings.TrimPrefix(line, "runtime-endpoint:"))
		}
	}
	return ""
}

func existingContainerRuntimeEndpoint(configPath string) string {
	data, err := os.ReadFile(configPath)
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, "containerRuntimeEndpoint:") {
			return strings.TrimSpace(strings.TrimPrefix(line, "containerRuntimeEndpoint:"))
		}
	}
	return ""
}

// requireKubeletInstalled fails bootstrap-only joins on hosts without a
// pre-installed kubelet binary.
func requireKubeletInstalled(info *HostInfo) error {
	if info == nil || info.Kubelet == nil {
		return fmt.Errorf("kubelet is not installed: --bootstrap-only requires a pre-installed kubelet binary")
	}
	return nil
}

func kubeletConfigTemplateData(kubeDNSIP string, componentConfig *v202611.ComponentConfigCollection, endpoint string) map[string]any {
	return map[string]any{
		"KubeDNSIP":                kubeDNSIP,
		"ClusterDomain":            ClusterDomain,
		"StaticPodPath":            StaticPodPath,
		"ContainerRuntimeEndpoint": resolveContainerRuntimeEndpoint(endpoint),
		"CAFile":                   filepath.Join(KubeletPKIPath, "ca.crt"),
		"KubeletCertFile":          filepath.Join(KubeletPKIPath, "kubelet.crt"),
		"KubeletKeyFile":           filepath.Join(KubeletPKIPath, "kubelet.key"),
		"ResolvConfFile":           DetectResolvConfFile(),
		"FeatureGates":             componentFeatureGates(componentConfig, "kubelet"),
	}
}

func generateKubeletConfig(hostname, clusterFQDN, kubeDNSIP string, componentConfig *v202611.ComponentConfigCollection, endpoint string) (bool, error) {
	slog.Info("--- Generating kubelet config ---")

	if err := RunCmd("mkdir", "-p", KubeletPKIPath); err != nil {
		return false, err
	}

	data := kubeletConfigTemplateData(kubeDNSIP, componentConfig, endpoint)

	rendered, err := renderTemplateFromEmbed(NodeConfigs, "configassets/kubelet-config.yaml", data)
	if err != nil {
		return false, fmt.Errorf("render kubelet.conf: %w", err)
	}
	changed, err := writeFileAsRootIfChangedWithBackup(KubeletConfigPath, rendered, 0644, true)
	if err != nil {
		return false, fmt.Errorf("write kubelet.conf: %w", err)
	}

	kubeconfigData := struct {
		ClusterName string
		Server      string
		CAFile      string
		CertFile    string
		KeyFile     string
	}{
		ClusterName: "local",
		Server:      fmt.Sprintf("https://%s:6443", clusterFQDN),
		CAFile:      filepath.Join(KubeletPKIPath, "ca.crt"),
		CertFile:    filepath.Join(KubeletPKIPath, "kubelet.crt"),
		KeyFile:     filepath.Join(KubeletPKIPath, "kubelet.key"),
	}

	if err := executeTemplateFromEmbed(NodeConfigs, "configassets/kubelet.kubeconfig", KubeletKubeconfigPath, kubeconfigData); err != nil {
		return false, fmt.Errorf("write kubelet.kubeconfig: %w", err)
	}

	return changed, nil
}

func generateComponentKubeconfig(name, clusterFQDN string) error {
	slog.Info(fmt.Sprintf("--- Generating %s kubeconfig ---", name))

	data := struct {
		ClusterName string
		Server      string
		CAFile      string
		CertFile    string
		KeyFile     string
	}{
		ClusterName: "local",
		Server:      fmt.Sprintf("https://%s:6443", clusterFQDN),
		CAFile:      filepath.Join(PKIPath, "ca.crt"),
		CertFile:    filepath.Join(PKIPath, fmt.Sprintf("kube-%s.crt", name)),
		KeyFile:     filepath.Join(PKIPath, fmt.Sprintf("kube-%s.key", name)),
	}

	tmpl := fmt.Sprintf("configassets/%s.kubeconfig", name)
	dest := fmt.Sprintf("/etc/kubernetes/%s.conf", name)

	if err := executeTemplateFromEmbed(NodeConfigs, tmpl, dest, data); err != nil {
		return fmt.Errorf("write %s.conf: %w", name, err)
	}

	return nil
}

func generateSchedulerKubeconfig(clusterFQDN string) error {
	return generateComponentKubeconfig("scheduler", clusterFQDN)
}

func generateControllerManagerKubeconfig(clusterFQDN string) error {
	return generateComponentKubeconfig("controller-manager", clusterFQDN)
}

func createStaticPods(podCIDR, serviceCIDR, controllerImage, schedulerImage string, componentConfig *v202611.ComponentConfigCollection) error {
	slog.Info("--- Creating static pods ---")

	if err := RunCmd("mkdir", "-p", StaticPodPath); err != nil {
		return err
	}

	cmData := map[string]any{
		"Image":              controllerImage,
		"KubeconfigPath":     "/etc/kubernetes/controller-manager.conf",
		"RootCAFile":         filepath.Join(PKIPath, "ca.crt"),
		"ClusterSigningCert": filepath.Join(PKIPath, "ca.crt"),
		"ClusterSigningKey":  filepath.Join(PKIPath, "ca.key"),
		"cluster": map[string]any{
			"network": map[string]any{
				"podCIDR":     podCIDR,
				"serviceCIDR": serviceCIDR,
			},
		},
		"FeatureGateArgLine": featureGateArgLine(componentConfig, "controller-manager"),
	}

	if err := executeTemplateFromEmbed(StaticPods, "podassets/controller-manager.yaml", filepath.Join(StaticPodPath, "controller-manager.yaml"), cmData); err != nil {
		return fmt.Errorf("write controller-manager.yaml: %w", err)
	}

	schedData := struct {
		Image              string
		KubeconfigPath     string
		FeatureGateArgLine string
	}{
		Image:              schedulerImage,
		KubeconfigPath:     "/etc/kubernetes/scheduler.conf",
		FeatureGateArgLine: featureGateArgLine(componentConfig, "scheduler"),
	}

	if err := executeTemplateFromEmbed(StaticPods, "podassets/scheduler.yaml", filepath.Join(StaticPodPath, "scheduler.yaml"), schedData); err != nil {
		return fmt.Errorf("write scheduler.yaml: %w", err)
	}

	return nil
}

// RefreshNodeConfiguration regenerates node-local kubelet and control-plane
// configuration from the current cluster bootstrap data. It preserves the
// container-runtime endpoint already recorded in the kubelet config.
func RefreshNodeConfiguration(ctx context.Context, client *v202611.Client, authHeader v202611.RequestEditorFn, clusterName, nodeName string, labels map[string]string) error {
	return refreshNodeConfiguration(ctx, client, authHeader, clusterName, nodeName, labels, "")
}

// refreshNodeConfiguration is RefreshNodeConfiguration with an explicit
// container-runtime endpoint override: empty preserves the endpoint already
// in the kubelet config (see resolveContainerRuntimeEndpoint), a set value
// (e.g. from `node join --container-runtime-endpoint`) is written through.
func refreshNodeConfiguration(ctx context.Context, client *v202611.Client, authHeader v202611.RequestEditorFn, clusterName, nodeName string, labels map[string]string, containerRuntimeEndpoint string) error {
	clusterResp, err := client.GetCluster(ctx, clusterName, authHeader)
	if err != nil {
		return fmt.Errorf("get cluster for config refresh: %w", err)
	}
	if clusterResp.StatusCode != http.StatusOK {
		errMsg := v202611.ParseErrorResponse(clusterResp)
		clusterResp.Body.Close()
		return fmt.Errorf("get cluster for config refresh failed: %s", errMsg)
	}
	var clusterInfo v202611.Cluster
	if err := json.NewDecoder(clusterResp.Body).Decode(&clusterInfo); err != nil {
		clusterResp.Body.Close()
		return fmt.Errorf("decode cluster for config refresh: %w", err)
	}
	clusterResp.Body.Close()

	bootstrapResp, err := client.BootstrapNode(ctx, clusterName, nodeName, authHeader)
	if err != nil {
		return fmt.Errorf("bootstrap node for config refresh: %w", err)
	}
	if bootstrapResp.StatusCode != http.StatusOK {
		errMsg := v202611.ParseErrorResponse(bootstrapResp)
		bootstrapResp.Body.Close()
		return fmt.Errorf("bootstrap node for config refresh failed: %s", errMsg)
	}
	var bootstrapSecret v202611.BootstrapSecretResponse
	if err := json.NewDecoder(bootstrapResp.Body).Decode(&bootstrapSecret); err != nil {
		bootstrapResp.Body.Close()
		return fmt.Errorf("decode bootstrap data for config refresh: %w", err)
	}
	bootstrapResp.Body.Close()

	if err := storeCerts(bootstrapSecret); err != nil {
		return fmt.Errorf("store refreshed certs: %w", err)
	}

	podCIDR, serviceCIDR, kubeDNSIP := resolveClusterCIDRs(&clusterInfo)
	componentVersion := ResolveClusterComponentVersion(&clusterInfo)
	if componentVersion == "" {
		return fmt.Errorf("cluster component version is unavailable")
	}
	kubeletBinaryChanged, err := ensureKubeletVersion(componentVersion)
	if err != nil {
		return fmt.Errorf("refresh kubelet version: %w", err)
	}
	controllerImage := fmt.Sprintf("registry.k8s.io/kube-controller-manager:%s", componentVersion)
	schedulerImage := fmt.Sprintf("registry.k8s.io/kube-scheduler:%s", componentVersion)

	kubeletChanged, err := generateKubeletConfig(nodeName, ptrStr(bootstrapSecret.ClusterDNS), kubeDNSIP, bootstrapSecret.ComponentConfig, containerRuntimeEndpoint)
	if err != nil {
		return fmt.Errorf("refresh kubelet config: %w", err)
	}
	if err := generateSchedulerKubeconfig(ptrStr(bootstrapSecret.ClusterDNS)); err != nil {
		return fmt.Errorf("refresh scheduler kubeconfig: %w", err)
	}
	if err := generateControllerManagerKubeconfig(ptrStr(bootstrapSecret.ClusterDNS)); err != nil {
		return fmt.Errorf("refresh controller-manager kubeconfig: %w", err)
	}
	if err := createStaticPods(podCIDR, serviceCIDR, controllerImage, schedulerImage, bootstrapSecret.ComponentConfig); err != nil {
		return fmt.Errorf("refresh static pods: %w", err)
	}
	serviceChanged, err := writeKubeletService(labels)
	if err != nil {
		return fmt.Errorf("refresh kubelet service: %w", err)
	}
	if serviceChanged {
		if err := RunCmdCapture("systemctl", "daemon-reload"); err != nil {
			return fmt.Errorf("reload systemd after kubelet service change: %w", err)
		}
	}
	if kubeletBinaryChanged || kubeletChanged || serviceChanged {
		slog.Info("kubelet binary or config changed; restarting kubelet")
		if err := RunCmdCapture("systemctl", "restart", "kubelet"); err != nil {
			return fmt.Errorf("restart kubelet: %w", err)
		}
	}
	return nil
}

// RefreshContainerd upgrades containerd when the installed version is older
// than the version managed by kubehubcli.
func RefreshContainerd(info *HostInfo) error {
	currentVersion := ""
	if info != nil && info.Containerd != nil {
		currentVersion = info.Containerd.Version
	}
	if !containerdVersionNeedsUpdate(currentVersion) {
		return nil
	}

	if err := installContainerd(); err != nil {
		return fmt.Errorf("install containerd %s: %w", ContainerdVersion, err)
	}
	if err := ensureContainerd(); err != nil {
		return fmt.Errorf("restart containerd after upgrade: %w", err)
	}
	return nil
}

// RefreshCrictl upgrades crictl when the installed version is older than the
// version managed by kubehubcli.
func RefreshCrictl(info *HostInfo) error {
	currentVersion := ""
	if info != nil && info.Crictl != nil {
		currentVersion = info.Crictl.Version
	}
	if !crictlVersionNeedsUpdate(currentVersion) {
		return nil
	}

	slog.Info(fmt.Sprintf("Refreshing crictl to %s", CrictlVersion))
	if err := installCrictl(""); err != nil {
		return fmt.Errorf("install crictl %s: %w", CrictlVersion, err)
	}
	return nil
}

func containerdVersionNeedsUpdate(currentVersion string) bool {
	current := containerdVersionNumber(currentVersion)
	if current == "" {
		return true
	}
	return semver.Compare("v"+current, "v"+ContainerdVersion) < 0
}

func crictlVersionNeedsUpdate(currentVersion string) bool {
	current, ok := normalizeSemver(kubernetesVersionNumber(currentVersion))
	if !ok {
		return true
	}
	required, ok := normalizeSemver(CrictlVersion)
	if !ok {
		return true
	}
	return semver.Compare(current, required) < 0
}

func ensureKubeletVersion(targetVersion string) (bool, error) {
	target := kubernetesVersionNumber(targetVersion)
	if target == "" {
		return false, fmt.Errorf("invalid target version %q", targetVersion)
	}

	output, err := exec.Command("/usr/local/bin/kubelet", "--version").Output()
	if err == nil && kubernetesVersionNumber(string(output)) == target {
		return false, nil
	}

	slog.Info(fmt.Sprintf("Installing kubelet %s", target))
	if err := installKubelet(target, false); err != nil {
		return false, err
	}
	return true, nil
}

func writeKubeletService(labels map[string]string) (bool, error) {
	return writeKubeletServiceForBinary(labels, "/usr/local/bin/kubelet")
}

func writeKubeletServiceForBinary(labels map[string]string, binary string) (bool, error) {
	execStart := kubeletExecStartForBinary(labels, binary)
	rendered, err := renderTemplateFromEmbed(NodeConfigs, "configassets/kubelet.service", map[string]string{
		"ExecStart": execStart,
	})
	if err != nil {
		return false, err
	}
	serviceChanged, err := writeFileAsRootIfChangedWithBackup(KubeletServicePath, rendered, 0644, true)
	if err != nil {
		return false, err
	}
	if err := RunCmd("mkdir", "-p", filepath.Dir(KubeletServiceDropInPath)); err != nil {
		return false, err
	}
	dropInChanged, err := writeFileAsRootIfChanged(KubeletServiceDropInPath, []byte(renderKubeletDropIn(execStart)), 0644)
	if err != nil {
		return false, err
	}
	return serviceChanged || dropInChanged, nil
}

func kubeletExecStart(labels map[string]string) string {
	return kubeletExecStartForBinary(labels, "/usr/local/bin/kubelet")
}

func kubeletExecStartForBinary(labels map[string]string, binary string) string {
	args := []string{
		binary,
		"--kubeconfig=" + KubeletKubeconfigPath,
		"--config=" + KubeletConfigPath,
		"--fail-swap-on=false",
	}
	if nodeLabels := renderNodeLabels(labels); nodeLabels != "" {
		args = append(args, "--node-labels="+nodeLabels)
	}
	return strings.Join(args, " ")
}

// renderKubeletDropIn overrides package-managed kubeadm/kind drop-ins. Those
// drop-ins replace ExecStart with /usr/bin/kubelet and pass kubeadm bootstrap
// arguments, which fails when /etc/kubernetes/bootstrap-kubelet.conf is absent.
func renderKubeletDropIn(execStart string) string {
	return fmt.Sprintf(`[Service]
# Managed by kubehubcli. Keep this drop-in after kubeadm/kind drop-ins.
Environment=KUBELET_KUBECONFIG_ARGS=
Environment=KUBELET_CONFIG_ARGS=
Environment=KUBELET_KUBEADM_ARGS=
Environment=KUBELET_EXTRA_ARGS=
EnvironmentFile=
ExecStart=
ExecStart=%s
`, execStart)
}

func componentFeatureGates(componentConfig *v202611.ComponentConfigCollection, component string) map[string]bool {
	if componentConfig == nil {
		return nil
	}
	config, ok := (*componentConfig)[component]
	if !ok || config.FeatureGates == nil {
		return nil
	}
	return *config.FeatureGates
}

func featureGateArgLine(componentConfig *v202611.ComponentConfigCollection, component string) string {
	featureGates := componentFeatureGates(componentConfig, component)
	names := make([]string, 0, len(featureGates))
	for name := range featureGates {
		names = append(names, name)
	}
	sort.Strings(names)

	values := make([]string, 0, len(names))
	for _, name := range names {
		values = append(values, fmt.Sprintf("%s=%t", name, featureGates[name]))
	}
	return "--feature-gates=" + strings.Join(values, ",")
}

func installBinary(name, version string, verbose bool) error {
	slog.Info(fmt.Sprintf("--- Installing %s ---", name))

	versions := map[string]string{
		"linux/amd64": version,
		"linux/arm64": version,
	}

	key := fmt.Sprintf("%s/%s", runtime.GOOS, runtime.GOARCH)
	v, ok := versions[key]
	if !ok {
		return fmt.Errorf("no %s version for %s", name, key)
	}

	url := fmt.Sprintf("https://dl.k8s.io/%s/bin/linux/%s/%s", v, runtime.GOARCH, name)
	dest := fmt.Sprintf("/usr/local/bin/%s", name)

	if verbose {
		slog.Info(fmt.Sprintf("Downloading %s from: %s", name, url))
	}

	download, err := os.CreateTemp("", "kubehubcli-"+name+"-")
	if err != nil {
		return fmt.Errorf("create temporary download for %s: %w", name, err)
	}
	tempPath := download.Name()
	if err := download.Close(); err != nil {
		os.Remove(tempPath)
		return fmt.Errorf("close temporary download for %s: %w", name, err)
	}
	defer os.Remove(tempPath)

	if err := RunCmdCapture("curl", "-fsSL", url, "-o", tempPath); err != nil {
		return fmt.Errorf("downloading %s from %s: %w", name, url, err)
	}

	// Stage beside the destination, then rename atomically. In particular,
	// kubelet may still be running from the old binary, which cannot safely be
	// truncated in place.
	stagedDest := dest + "." + filepath.Base(tempPath)
	if err := RunCmdCapture("install", "-m", "0755", tempPath, stagedDest); err != nil {
		return fmt.Errorf("stage %s: %w", name, err)
	}
	defer RunCmdCapture("rm", "-f", stagedDest)
	if err := RunCmdCapture("mv", "-f", stagedDest, dest); err != nil {
		return fmt.Errorf("replace %s: %w", name, err)
	}

	return nil
}

func installKubelet(version string, verbose bool) error {
	return installBinary("kubelet", version, verbose)
}

func installKubectl(version string, verbose bool) error {
	return installBinary("kubectl", version, verbose)
}

func ensureContainerd() error {
	slog.Info("--- Ensuring containerd is enabled and started ---")

	if err := RunCmdCapture("systemctl", "enable", "containerd"); err != nil {
		return err
	}

	if err := RunCmdCapture("systemctl", "restart", "containerd"); err != nil {
		return err
	}

	if err := RunCmdCapture("systemctl", "is-active", "containerd"); err != nil {
		return fmt.Errorf("containerd not running: %w", err)
	}

	slog.Info("containerd is enabled and running")
	return nil
}

// Package-manager lock contention (e.g. apt-daily/unattended-upgrades
// holding the dpkg frontend lock on a freshly booted host) is transient:
// iscsiadm installation retries refresh+install while the error looks
// like a lock conflict. Variables so tests can poll fast.
var (
	iscsiInstallMaxAttempts   = 36
	iscsiInstallRetryInterval = 5 * time.Second
)

func isPackageManagerLockError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "could not get lock") ||
		strings.Contains(msg, "unable to acquire") ||
		strings.Contains(msg, "dpkg frontend lock") ||
		strings.Contains(msg, "lock-frontend") ||
		strings.Contains(msg, "held by process")
}

func installIscsiadm() error {
	slog.Info("--- Installing iscsiadm ---")

	if _, err := exec.LookPath("iscsiadm"); err == nil {
		slog.Info("iscsiadm already installed, skipping")
		return nil
	}

	mgr, err := detect.Default()
	if err != nil {
		return fmt.Errorf("detect package manager: %w", err)
	}

	slog.Info(fmt.Sprintf("Detected package manager: %s", mgr.Name()))

	pkgName := "open-iscsi"
	switch mgr.Name() {
	case "dnf", "yum", "rpm":
		pkgName = "iscsi-initiator-utils"
	}

	for attempt := 1; ; attempt++ {
		if err := refreshPackageIndex(context.Background(), mgr); err != nil {
			if !isPackageManagerLockError(err) || attempt >= iscsiInstallMaxAttempts {
				return err
			}
			slog.Warn(fmt.Sprintf("package manager lock held while refreshing %s index (attempt %d/%d), retrying in %s: %v", mgr.Name(), attempt, iscsiInstallMaxAttempts, iscsiInstallRetryInterval, err))
			time.Sleep(iscsiInstallRetryInterval)
			continue
		}

		if _, err := mgr.Install(context.Background(), snack.Targets(pkgName), snackOptions(snack.WithAssumeYes())...); err != nil {
			if !isPackageManagerLockError(err) || attempt >= iscsiInstallMaxAttempts {
				return fmt.Errorf("install %s: %w", pkgName, err)
			}
			slog.Warn(fmt.Sprintf("package manager lock held while installing %s (attempt %d/%d), retrying in %s: %v", pkgName, attempt, iscsiInstallMaxAttempts, iscsiInstallRetryInterval, err))
			time.Sleep(iscsiInstallRetryInterval)
			continue
		}
		break
	}

	slog.Info("iscsiadm installed successfully")
	return nil
}

// refreshPackageIndex updates the package manager's index before installing
// packages. snack's Update does not accept options (and therefore cannot run
// with sudo), so fall back to the manager's native command when it fails.
func refreshPackageIndex(ctx context.Context, mgr snack.Manager) error {
	slog.Info(fmt.Sprintf("--- Refreshing %s package index ---", mgr.Name()))

	if err := mgr.Update(ctx); err == nil {
		return nil
	} else {
		slog.Warn(fmt.Sprintf("warning: %s package index update failed: %v, trying fallback", mgr.Name(), err))
	}

	var name string
	var args []string
	switch mgr.Name() {
	case "apt":
		name, args = "apt-get", []string{"update"}
	case "dnf", "yum":
		name, args = mgr.Name(), []string{"makecache"}
	case "apk":
		name, args = "apk", []string{"update"}
	case "pacman":
		name, args = "pacman", []string{"-Sy", "--noconfirm"}
	default:
		return fmt.Errorf("refresh %s package index: unsupported package manager", mgr.Name())
	}

	if err := RunCmdCapture(name, args...); err != nil {
		return fmt.Errorf("refresh %s package index: %w", mgr.Name(), err)
	}
	return nil
}

func ensureCNIBinDir() error {
	if _, err := os.Stat(CNIBinPath); err == nil {
		return nil
	} else if !os.IsNotExist(err) {
		return err
	}

	slog.Info(fmt.Sprintf("--- Creating %s ---", CNIBinPath))
	return RunCmd("mkdir", "-p", CNIBinPath)
}

func installRunc() error {
	slog.Info("--- Installing runc ---")

	mgr, err := detect.Default()
	if err != nil {
		slog.Warn(fmt.Sprintf("warning: detect package manager: %v, will install manually", err))
		return installRuncManual()
	}

	slog.Info(fmt.Sprintf("Detected package manager: %s", mgr.Name()))

	installed, err := mgr.IsInstalled(context.Background(), "runc")
	if err != nil {
		slog.Warn(fmt.Sprintf("warning: check runc installation: %v", err))
	}
	if installed {
		version, err := mgr.Version(context.Background(), "runc")
		if err == nil {
			slog.Info(fmt.Sprintf("runc %s installed via package manager", version))
			if isRuncVersionSufficient(version) {
				slog.Info("runc version is sufficient")
				return nil
			}
			slog.Warn(fmt.Sprintf("runc %s is too old, removing and installing manually", version))
			if _, err := mgr.Remove(context.Background(), snack.Targets("runc"), snackOptions(snack.WithAssumeYes())...); err != nil {
				slog.Warn(fmt.Sprintf("warning: remove old runc: %v", err))
			}
			return installRuncManual()
		}
	}

	slog.Info("runc not installed, installing manually")
	return installRuncManual()
}

// EnsureRunc installs runc when it is missing and upgrades it when the
// installed version is older than RuncVersion. Day-2 reconcile and day-1 join
// share this so both paths converge on the same host state.
func EnsureRunc(info *HostInfo) error {
	if info != nil && info.Runc != nil {
		version := runcVersionNumber(info.Runc.Version)
		if isRuncVersionSufficient(version) {
			slog.Info(fmt.Sprintf("runc %s already installed, skipping installation", version))
			return nil
		}
		if version == "" {
			slog.Info(fmt.Sprintf("runc version unknown, ensuring %s is installed", RuncVersion))
		} else {
			slog.Info(fmt.Sprintf("runc %s is older than %s, updating", version, RuncVersion))
		}
	}
	return installRunc()
}

// isRuncVersionSufficient reports whether version is at least the version
// kubehubcli installs. Older hosts are upgraded so they match the rest of the
// cluster.
func isRuncVersionSufficient(version string) bool {
	installed, ok := normalizeSemver(runcVersionNumber(version))
	if !ok {
		return false
	}
	required, ok := normalizeSemver(RuncVersion)
	if !ok {
		return false
	}
	return semver.Compare(installed, required) >= 0
}

// normalizeSemver returns v in canonical "vX.Y.Z" form.
func normalizeSemver(v string) (string, bool) {
	v = strings.TrimSpace(v)
	if v == "" {
		return "", false
	}
	if !strings.HasPrefix(v, "v") {
		v = "v" + v
	}
	if !semver.IsValid(v) {
		return "", false
	}
	return semver.Canonical(v), true
}

func installRuncManual() error {
	slog.Info("--- Installing runc manually ---")

	runcVersion := RuncVersion
	url := fmt.Sprintf("https://github.com/opencontainers/runc/releases/download/v%s/runc.%s", runcVersion, runtime.GOARCH)

	slog.Info(fmt.Sprintf("Downloading runc %s", runcVersion))

	if err := RunCmdCapture("curl", "-fL", url, "-o", "/tmp/runc"); err != nil {
		return fmt.Errorf("download runc: %w", err)
	}

	if err := RunCmdCapture("install", "-m", "0755", "/tmp/runc", "/usr/local/sbin/runc"); err != nil {
		return fmt.Errorf("install runc binary: %w", err)
	}

	if err := os.Remove("/tmp/runc"); err != nil {
		slog.Warn(fmt.Sprintf("warning: remove /tmp/runc: %v", err))
	}

	cmd := exec.Command("runc", "--version")
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("verify runc: %w", err)
	}
	slog.Info(fmt.Sprintf("runc installed: %s", string(output)))

	return nil
}

func installContainerd() error {
	slog.Info("--- Installing containerd ---")

	version := ContainerdVersion
	arch := runtime.GOARCH

	tarball := fmt.Sprintf("containerd-%s-linux-%s.tar.gz", version, arch)
	url := fmt.Sprintf("https://github.com/containerd/containerd/releases/download/v%s/%s", version, tarball)

	slog.Info(fmt.Sprintf("Downloading containerd %s", version))

	archive, err := os.CreateTemp("", "kubehubcli-containerd-")
	if err != nil {
		return fmt.Errorf("create temporary containerd archive: %w", err)
	}
	archivePath := archive.Name()
	if err := archive.Close(); err != nil {
		os.Remove(archivePath)
		return fmt.Errorf("close temporary containerd archive: %w", err)
	}
	defer os.Remove(archivePath)

	if err := RunCmdCapture("curl", "-fsSL", url, "-o", archivePath); err != nil {
		return fmt.Errorf("download containerd: %w", err)
	}

	stageMarker, err := os.CreateTemp("", "kubehubcli-containerd-stage-")
	if err != nil {
		return fmt.Errorf("create temporary containerd staging name: %w", err)
	}
	stageName := filepath.Base(stageMarker.Name())
	if err := stageMarker.Close(); err != nil {
		os.Remove(stageMarker.Name())
		return fmt.Errorf("close temporary containerd staging name: %w", err)
	}
	if err := os.Remove(stageMarker.Name()); err != nil {
		return fmt.Errorf("remove temporary containerd staging name: %w", err)
	}
	containerdBinDir := "/usr/local/bin"
	if err := RunCmdCapture("mkdir", "-p", containerdBinDir); err != nil {
		return fmt.Errorf("create containerd binary directory: %w", err)
	}
	stageDir := filepath.Join(containerdBinDir, "."+stageName)
	if err := RunCmdCapture("mkdir", "-p", stageDir); err != nil {
		return fmt.Errorf("create containerd staging directory: %w", err)
	}
	defer RunCmdCapture("rm", "-rf", stageDir)

	if err := RunCmdCapture("tar", "-C", stageDir, "-xzf", archivePath); err != nil {
		return fmt.Errorf("extract containerd: %w", err)
	}

	binDir := filepath.Join(stageDir, "bin")
	binaries, err := os.ReadDir(binDir)
	if err != nil {
		return fmt.Errorf("read extracted containerd binaries: %w", err)
	}
	for _, binary := range binaries {
		if binary.IsDir() {
			continue
		}
		src := filepath.Join(binDir, binary.Name())
		dest := filepath.Join(containerdBinDir, binary.Name())
		// Rename on the same filesystem to replace binaries atomically. This
		// avoids truncating containerd while its running process uses the file.
		if err := RunCmdCapture("mv", "-f", src, dest); err != nil {
			return fmt.Errorf("install containerd binary %s: %w", binary.Name(), err)
		}
	}

	serviceURL := fmt.Sprintf("https://raw.githubusercontent.com/containerd/containerd/v%s/containerd.service", version)

	if err := RunCmdCapture("mkdir", "-p", "/usr/local/lib/systemd/system"); err != nil {
		return fmt.Errorf("create systemd directory: %w", err)
	}

	if err := RunCmdCapture("curl", "-fsSL", serviceURL, "-o", "/usr/local/lib/systemd/system/containerd.service"); err != nil {
		return fmt.Errorf("download containerd.service: %w", err)
	}

	if err := RunCmdCapture("systemctl", "daemon-reload"); err != nil {
		return fmt.Errorf("daemon-reload: %w", err)
	}

	if err := RunCmdCapture("systemctl", "enable", "--now", "containerd"); err != nil {
		return fmt.Errorf("enable containerd: %w", err)
	}

	return nil
}

func findContainerdBinary() (string, error) {
	if binary, err := exec.LookPath("containerd"); err == nil {
		return binary, nil
	}
	for _, candidate := range []string{"/usr/local/bin/containerd", "/usr/bin/containerd"} {
		if _, err := os.Stat(candidate); err == nil {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("containerd binary not found")
}

func dumpDefaultContainerdConfig(path string) error {
	binary, err := findContainerdBinary()
	if err != nil {
		return err
	}
	out, err := exec.Command(binary, "config", "default").Output()
	if err != nil {
		return fmt.Errorf("%s config default: %w", binary, err)
	}
	return writeFileAsRoot(path, out, 0644)
}

func configureContainerd(info *HostInfo, configPaths ...string) error {
	configPath := ContainerdConfigPath
	if len(configPaths) > 0 && configPaths[0] != "" {
		configPath = configPaths[0]
	}

	slog.Info("--- Configuring containerd ---")

	if err := RunCmd("mkdir", "-p", filepath.Dir(configPath)); err != nil {
		return fmt.Errorf("create containerd config directory: %w", err)
	}
	if err := backupFileAsRoot(configPath); err != nil {
		return err
	}
	if err := dumpDefaultContainerdConfig(configPath); err != nil {
		return fmt.Errorf("dump default containerd config: %w", err)
	}

	if info != nil {
		osConfig := DetectOSConfigurator(info.Distro)
		dataRoot := osConfig.DataRoot()
		containerdRoot := dataRoot + "/containerd"

		if containerdRoot != "/var/lib/containerd" {
			if err := RunCmd("mkdir", "-p", containerdRoot); err != nil {
				return fmt.Errorf("create containerd root: %w", err)
			}
			pattern := fmt.Sprintf(`s|root = "/var/lib/containerd"|root = %q|`, containerdRoot)
			if err := RunCmdCapture("sed", "-i", pattern, configPath); err != nil {
				return fmt.Errorf("set containerd root: %w", err)
			}
			slog.Info(fmt.Sprintf("containerd root set to %s", containerdRoot))
		}
	}

	if IsSystemdManaged() {
		if err := RunCmdCapture("sed", "-i", "s/SystemdCgroup = false/SystemdCgroup = true/", configPath); err != nil {
			return fmt.Errorf("set SystemdCgroup: %w", err)
		}
		slog.Info("systemd detected, SystemdCgroup set to true")
	}

	// Some pre-installed containerd configs (e.g. those shipped with Docker)
	// disable the CRI plugin. Remove that disable so kubelet can use containerd.
	if err := removeDisabledCRIPluginPath(configPath); err != nil {
		slog.Warn(fmt.Sprintf("warning: could not remove disabled CRI plugin from containerd config: %v", err))
	} else {
		slog.Info("CRI plugin enabled in containerd config")
	}

	return nil
}

func installCrictl(runtimeEndpoint string) error {
	slog.Info("--- Installing crictl ---")

	versions := map[string]string{
		"linux/amd64": CrictlVersion,
		"linux/arm64": CrictlVersion,
	}

	key := fmt.Sprintf("%s/%s", runtime.GOOS, runtime.GOARCH)
	version, ok := versions[key]
	if !ok {
		return fmt.Errorf("no crictl version for %s", key)
	}

	url := fmt.Sprintf("https://github.com/kubernetes-sigs/cri-tools/releases/download/%s/crictl-%s-%s-%s.tar.gz",
		version, version, runtime.GOOS, runtime.GOARCH)

	archive, err := os.CreateTemp("", "kubehubcli-crictl-")
	if err != nil {
		return fmt.Errorf("create temporary crictl archive: %w", err)
	}
	archivePath := archive.Name()
	if err := archive.Close(); err != nil {
		os.Remove(archivePath)
		return fmt.Errorf("close temporary crictl archive: %w", err)
	}
	defer os.Remove(archivePath)

	if err := RunCmdCapture("curl", "-fsSL", url, "-o", archivePath); err != nil {
		return fmt.Errorf("download crictl: %w", err)
	}

	stageMarker, err := os.CreateTemp("", "kubehubcli-crictl-stage-")
	if err != nil {
		return fmt.Errorf("create temporary crictl staging name: %w", err)
	}
	stageName := filepath.Base(stageMarker.Name())
	if err := stageMarker.Close(); err != nil {
		os.Remove(stageMarker.Name())
		return fmt.Errorf("close temporary crictl staging name: %w", err)
	}
	if err := os.Remove(stageMarker.Name()); err != nil {
		return fmt.Errorf("remove temporary crictl staging name: %w", err)
	}
	binDir := "/usr/local/bin"
	if err := RunCmdCapture("mkdir", "-p", binDir); err != nil {
		return fmt.Errorf("create crictl binary directory: %w", err)
	}
	stageDir := filepath.Join(binDir, "."+stageName)
	if err := RunCmdCapture("mkdir", "-p", stageDir); err != nil {
		return fmt.Errorf("create crictl staging directory: %w", err)
	}
	defer RunCmdCapture("rm", "-rf", stageDir)

	if err := RunCmdCapture("tar", "-xzf", archivePath, "-C", stageDir); err != nil {
		return fmt.Errorf("extract crictl: %w", err)
	}
	if err := RunCmdCapture("mv", "-f", filepath.Join(stageDir, "crictl"), filepath.Join(binDir, "crictl")); err != nil {
		return fmt.Errorf("install crictl binary: %w", err)
	}

	data, err := renderTemplateFromEmbed(NodeConfigs, "configassets/crictl.yaml", map[string]any{
		"Endpoint": resolveCrictlEndpoint(runtimeEndpoint),
	})
	if err != nil {
		return fmt.Errorf("render crictl config: %w", err)
	}

	if err := writeFileAsRoot("/etc/crictl.yaml", data, 0644); err != nil {
		return err
	}

	return nil
}

func enableKubelet(labels map[string]string) error {
	slog.Info("--- Enabling and starting kubelet ---")

	if _, err := writeKubeletService(labels); err != nil {
		return fmt.Errorf("write kubelet service: %w", err)
	}

	if err := RunCmdCapture("systemctl", "daemon-reload"); err != nil {
		return err
	}

	if err := RunCmdCapture("systemctl", "enable", "kubelet"); err != nil {
		return err
	}

	if err := RunCmdCapture("systemctl", "start", "kubelet"); err != nil {
		return err
	}

	return nil
}

// detectedKubeletBinary returns the pre-installed kubelet path for
// bootstrap-only joins, falling back to the kubehubcli-managed location.
func detectedKubeletBinary() string {
	if path, err := exec.LookPath("kubelet"); err == nil && path != "" {
		return path
	}
	return "/usr/local/bin/kubelet"
}

// restartKubeletForBootstrap points the kubelet service at the detected
// pre-installed binary with kubehubcli's kubeconfig/config, then enables
// and restarts it. Used by --bootstrap-only, which installs nothing.
func restartKubeletForBootstrap(labels map[string]string) error {
	slog.Info("--- Restarting kubelet (bootstrap-only) ---")

	if _, err := writeKubeletServiceForBinary(labels, detectedKubeletBinary()); err != nil {
		return fmt.Errorf("write kubelet service: %w", err)
	}

	if err := RunCmdCapture("systemctl", "daemon-reload"); err != nil {
		return err
	}

	if err := RunCmdCapture("systemctl", "enable", "kubelet"); err != nil {
		return err
	}

	if err := RunCmdCapture("systemctl", "restart", "kubelet"); err != nil {
		return err
	}

	return nil
}

func renderNodeLabels(labels map[string]string) string {
	names := make([]string, 0, len(labels))
	for name := range labels {
		names = append(names, name)
	}
	sort.Strings(names)
	values := make([]string, 0, len(names))
	for _, name := range names {
		values = append(values, name+"="+labels[name])
	}
	return strings.Join(values, ",")
}

func executeTemplateFromEmbed(fsys any, templatePath, outputPath string, data interface{}) error {
	rendered, err := renderTemplateFromEmbed(fsys, templatePath, data)
	if err != nil {
		return err
	}
	return writeFileAsRoot(outputPath, rendered, 0644)
}

func renderTemplateFromEmbed(fsys any, templatePath string, data interface{}) ([]byte, error) {
	tmplData, err := fsys.(interface{ ReadFile(string) ([]byte, error) }).ReadFile(templatePath)
	if err != nil {
		return nil, fmt.Errorf("read template %s: %w", templatePath, err)
	}

	tmpl, err := template.New("").Parse(string(tmplData))
	if err != nil {
		return nil, fmt.Errorf("parse template: %w", err)
	}

	var buf bytes.Buffer
	if err := tmpl.Execute(&buf, data); err != nil {
		return nil, fmt.Errorf("execute template: %w", err)
	}

	return buf.Bytes(), nil
}

func writeFileAsRootIfChanged(path string, data []byte, mode os.FileMode) (bool, error) {
	return writeFileAsRootIfChangedWithBackup(path, data, mode, false)
}

func writeFileAsRootIfChangedWithBackup(path string, data []byte, mode os.FileMode, backup bool) (bool, error) {
	if existing, err := os.ReadFile(path); err == nil && bytes.Equal(existing, data) {
		return false, nil
	}
	if _, err := os.Stat(path); err == nil && backup {
		if err := backupFileAsRoot(path); err != nil {
			return false, err
		}
	}
	if err := writeFileAsRoot(path, data, mode); err != nil {
		return false, err
	}
	return true, nil
}

func backupFilePath(path string, now time.Time) string {
	return fmt.Sprintf("%s.%s.bak", path, now.Format("2006-01-02"))
}

// backupFileAsRoot copies an existing file next to itself as
// "<name>.<YYYY-MM-DD>.bak". The first backup for a given day is kept so
// repeated reconciliation never replaces the original configuration.
func backupFileAsRoot(path string) error {
	return backupFileAsRootAt(path, time.Now())
}

func backupFileAsRootAt(path string, now time.Time) error {
	if _, err := os.Stat(path); err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("stat %s: %w", path, err)
	}

	backupPath := backupFilePath(path, now)
	if _, err := os.Stat(backupPath); err == nil {
		return nil
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("stat backup %s: %w", backupPath, err)
	}

	if err := RunCmdCapture("cp", "-a", path, backupPath); err != nil {
		return fmt.Errorf("backup %s: %w", path, err)
	}
	slog.Info(fmt.Sprintf("%s backed up to %s", path, backupPath))
	return nil
}

func ptrStr(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func copyFile(src, dst string) error {
	return RunCmdCapture("cp", src, dst)
}

func checkConnectivity(clusterDNS string) error {
	if clusterDNS == "" {
		return nil
	}

	slog.Info("--- Checking connectivity ---")

	target := net.JoinHostPort(clusterDNS, "6443")
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	conn, err := dialer.Dial("tcp", target)
	if err != nil {
		return fmt.Errorf("cannot reach cluster API at %s: %w", target, err)
	}
	conn.Close()
	slog.Info(fmt.Sprintf("Cluster API at %s is reachable", target))

	return nil
}

func ptrMap(m map[string]string) *map[string]string {
	if len(m) == 0 {
		return nil
	}
	return &m
}

func hostHardwareToV202607(hw *HostHardware) *v202611.HardwareInfo {
	if hw == nil {
		return nil
	}

	cpuModel := hw.CPUModel
	cores := hw.CPUCores
	memMB := int(hw.MemoryMB)
	isVirtual := hw.IsVirtual

	return &v202611.HardwareInfo{
		Cpus: &[]v202611.CPU{{
			Model: &cpuModel,
			Cores: &cores,
		}},
		Memory: &v202611.Memory{
			TotalInMb: &memMB,
		},
		IsVirtual: &isVirtual,
	}
}
