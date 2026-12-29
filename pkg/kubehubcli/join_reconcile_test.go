package kubehubcli

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	v202611 "github.com/kubehub-io/kubehubcli/pkg/clientlib/v202611"
	"github.com/stretchr/testify/require"
)

// joinReconcileStubs records which host-side reconcile steps ran.
type joinReconcileStubs struct {
	ensureKernelSettings int
	ensureRunc           int
	refreshCrictl        int
	refreshContainerd    int
	installGvisor        int
	installSmolvm        int

	refreshConfig              int
	refreshConfigLabels        map[string]string
	refreshConfigEndpoint      string
	refreshBootstrapOnly       int
	refreshBootstrapOnlyLabels map[string]string
}

// stubJoinReconcileHost replaces the host-side seams used by the
// already-joined join reconcile path and auto-accepts the join plan,
// following the pattern of cmd/kubehubcli/reconcile_test.go.
func stubJoinReconcileHost(t *testing.T, info *HostInfo) *joinReconcileStubs {
	t.Helper()

	origDetect := detectHostForJoin
	origEnsureKernelSettings := ensureKernelSettingsForJoin
	origEnsureRunc := ensureRuncForJoin
	origRefreshContainerd := refreshContainerdForJoin
	origRefreshCrictl := refreshCrictlForJoin
	origInstallGvisor := installGvisorForJoin
	origInstallSmolvm := installSmolvmForJoin
	origRefreshConfig := refreshNodeConfigurationForJoin
	origRefreshBootstrapOnly := refreshBootstrapOnlyForJoin
	t.Cleanup(func() {
		detectHostForJoin = origDetect
		ensureKernelSettingsForJoin = origEnsureKernelSettings
		ensureRuncForJoin = origEnsureRunc
		refreshContainerdForJoin = origRefreshContainerd
		refreshCrictlForJoin = origRefreshCrictl
		installGvisorForJoin = origInstallGvisor
		installSmolvmForJoin = origInstallSmolvm
		refreshNodeConfigurationForJoin = origRefreshConfig
		refreshBootstrapOnlyForJoin = origRefreshBootstrapOnly
	})

	stubs := &joinReconcileStubs{}
	detectHostForJoin = func() (*HostInfo, error) { return info, nil }
	ensureKernelSettingsForJoin = func() error { stubs.ensureKernelSettings++; return nil }
	ensureRuncForJoin = func(*HostInfo) error { stubs.ensureRunc++; return nil }
	refreshContainerdForJoin = func(*HostInfo) error { stubs.refreshContainerd++; return nil }
	refreshCrictlForJoin = func(*HostInfo) error { stubs.refreshCrictl++; return nil }
	installGvisorForJoin = func() error { stubs.installGvisor++; return nil }
	installSmolvmForJoin = func() error { stubs.installSmolvm++; return nil }
	refreshNodeConfigurationForJoin = func(_ context.Context, _ *v202611.Client, _ v202611.RequestEditorFn, _, _ string, labels map[string]string, endpoint string) error {
		stubs.refreshConfig++
		stubs.refreshConfigLabels = labels
		stubs.refreshConfigEndpoint = endpoint
		return nil
	}
	refreshBootstrapOnlyForJoin = func(_ context.Context, _ *v202611.Client, _ v202611.RequestEditorFn, _ *JoinOptions, _ *v202611.Cluster, _ string, labels map[string]string) error {
		stubs.refreshBootstrapOnly++
		stubs.refreshBootstrapOnlyLabels = labels
		return nil
	}

	SetAutoAccept(true)
	t.Cleanup(func() { SetAutoAccept(false) })

	return stubs
}

func alreadyJoinedHostInfo() *HostInfo {
	return &HostInfo{
		HostIPs:    []string{"10.0.0.5"},
		OS:         "linux",
		Distro:     "ubuntu",
		Arch:       "amd64",
		Runc:       &BinaryInfo{Version: "runc version " + RuncVersion},
		Containerd: &ContainerdInfo{Version: "containerd v" + ContainerdVersion},
		Crictl:     &BinaryInfo{Version: "crictl version " + CrictlVersion},
		Kubelet:    &KubeletInfo{Version: "Kubernetes v1.37.3", State: "running", Bootstrap: "yes"},
	}
}

// joinReconcileServerState is the fake API server's node registration plus
// the calls it observed.
type joinReconcileServerState struct {
	nodeFound           bool
	nodeIP              string
	existingLabels      map[string]string
	existingAnnotations map[string]string

	getNodeCalls   int
	createCalls    int
	bootstrapCalls int
	putCalls       int
	putIfMatch     string
	putNode        v202611.Node
}

func newJoinReconcileServer(t *testing.T, st *joinReconcileServerState) *httptest.Server {
	t.Helper()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		parts := strings.Split(strings.Trim(path, "/"), "/")

		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(path, "/bootstrapSecret"):
			st.bootstrapCalls++
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"clusterDNS": "10.20.0.10"})
		case r.Method == http.MethodGet && strings.Contains(path, "/nodes/"):
			st.getNodeCalls++
			if !st.nodeFound {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			name := parts[len(parts)-1]
			meta := map[string]any{"ipv4": st.nodeIP}
			if st.existingLabels != nil {
				meta["labels"] = st.existingLabels
			}
			spec := map[string]any{"os": "ubuntu", "arch": "amd64", "meta": meta}
			if st.existingAnnotations != nil {
				spec["annotations"] = st.existingAnnotations
			}
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{
				"metadata": map[string]any{"name": name, "etag": `"node-etag-456"`},
				"spec":     spec,
			})
		case r.Method == http.MethodPut && strings.Contains(path, "/nodes/"):
			st.putCalls++
			st.putIfMatch = r.Header.Get("If-Match")
			if err := json.NewDecoder(r.Body).Decode(&st.putNode); err != nil {
				t.Errorf("decode node update body: %v", err)
			}
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPost && strings.HasSuffix(path, "/nodes"):
			st.createCalls++
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodGet && len(parts) >= 2 && parts[len(parts)-2] == "clusters":
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{
				"metadata": map[string]any{"name": parts[len(parts)-1]},
				"status": map[string]any{
					"controlPlaneComponents": map[string]any{
						"kubeApiserver": map[string]any{"version": "v1.37.3"},
					},
				},
			})
		default:
			t.Errorf("unexpected request %s %s", r.Method, path)
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func joinReconcileOpts(serverURL string) *JoinOptions {
	return &JoinOptions{
		ClusterName: "pp2",
		ServerURL:   serverURL,
		Token:       "test-token",
	}
}

func TestJoinAlreadyJoinedHostReconciles(t *testing.T) {
	st := &joinReconcileServerState{
		nodeFound:           true,
		nodeIP:              "10.0.0.5",
		existingLabels:      map[string]string{"zone": "a"},
		existingAnnotations: map[string]string{"keep": "1"},
	}
	srv := newJoinReconcileServer(t, st)
	stubs := stubJoinReconcileHost(t, alreadyJoinedHostInfo())

	opts := joinReconcileOpts(srv.URL)
	opts.InstallGvisor = true
	opts.InstallSmolvm = true
	opts.Labels = map[string]string{"zone": "b"}
	opts.Annotations = map[string]string{"team": "y"}
	opts.ContainerRuntimeEndpoint = "unix:///var/run/crio/crio.sock"

	require.NoError(t, JoinCluster(opts))

	require.Equal(t, 1, st.getNodeCalls)
	require.Equal(t, 0, st.createCalls, "reconcile must not re-create the node")
	require.Equal(t, 1, stubs.ensureKernelSettings)
	require.Equal(t, 1, stubs.ensureRunc)
	require.Equal(t, 1, stubs.refreshCrictl)
	require.Equal(t, 1, stubs.refreshContainerd)
	require.Equal(t, 1, stubs.installGvisor)
	require.Equal(t, 1, stubs.installSmolvm)
	require.Equal(t, 1, stubs.refreshConfig)
	require.Equal(t, 0, stubs.refreshBootstrapOnly)

	wantLabels := map[string]string{
		"zone":           "b",
		"runtime/gvisor": "enabled",
		"runtime/smolvm": "enabled",
	}
	require.Equal(t, wantLabels, stubs.refreshConfigLabels)
	require.Equal(t, "unix:///var/run/crio/crio.sock", stubs.refreshConfigEndpoint)

	require.Equal(t, 1, st.putCalls)
	require.Equal(t, `"node-etag-456"`, st.putIfMatch)
	require.NotNil(t, st.putNode.Spec)
	require.NotNil(t, st.putNode.Spec.Meta)
	require.Equal(t, "10.0.0.5", *st.putNode.Spec.Meta.Ipv4)
	require.Equal(t, wantLabels, *st.putNode.Spec.Meta.Labels)
	require.NotNil(t, st.putNode.Spec.Annotations)
	require.Equal(t, map[string]string{"keep": "1", "team": "y"}, *st.putNode.Spec.Annotations)
}

func TestJoinAlreadyJoinedBootstrapOnlyReconcilesWithoutInstalls(t *testing.T) {
	st := &joinReconcileServerState{
		nodeFound:      true,
		nodeIP:         "10.0.0.5",
		existingLabels: map[string]string{"zone": "a"},
	}
	srv := newJoinReconcileServer(t, st)
	stubs := stubJoinReconcileHost(t, alreadyJoinedHostInfo())

	opts := joinReconcileOpts(srv.URL)
	opts.BootstrapOnly = true
	opts.InstallGvisor = true
	opts.InstallSmolvm = true

	require.NoError(t, JoinCluster(opts))

	require.False(t, opts.InstallGvisor, "bootstrap-only forces gVisor off")
	require.False(t, opts.InstallSmolvm, "bootstrap-only forces smolvm off")
	require.Equal(t, 0, stubs.ensureKernelSettings)
	require.Equal(t, 0, stubs.ensureRunc)
	require.Equal(t, 0, stubs.refreshCrictl)
	require.Equal(t, 0, stubs.refreshContainerd)
	require.Equal(t, 0, stubs.installGvisor)
	require.Equal(t, 0, stubs.installSmolvm)
	require.Equal(t, 0, stubs.refreshConfig)
	require.Equal(t, 1, stubs.refreshBootstrapOnly)
	require.Equal(t, map[string]string{"zone": "a"}, stubs.refreshBootstrapOnlyLabels)
	require.Equal(t, 0, st.putCalls, "unchanged labels/annotations must not update the registration")
	require.Equal(t, 0, st.createCalls)
}

func TestJoinAlreadyJoinedUnchangedRegistrationIsNotUpdated(t *testing.T) {
	st := &joinReconcileServerState{
		nodeFound:           true,
		nodeIP:              "10.0.0.5",
		existingLabels:      map[string]string{"zone": "a", "runtime/gvisor": "enabled"},
		existingAnnotations: map[string]string{"team": "x"},
	}
	srv := newJoinReconcileServer(t, st)
	stubs := stubJoinReconcileHost(t, alreadyJoinedHostInfo())

	opts := joinReconcileOpts(srv.URL)
	opts.InstallGvisor = true

	require.NoError(t, JoinCluster(opts))

	require.Equal(t, 1, stubs.refreshConfig)
	require.Equal(t, st.existingLabels, stubs.refreshConfigLabels)
	require.Equal(t, 0, st.putCalls)
}

func TestJoinAlreadyJoinedNodeNotFoundInClusterFails(t *testing.T) {
	st := &joinReconcileServerState{nodeFound: false}
	srv := newJoinReconcileServer(t, st)
	stubs := stubJoinReconcileHost(t, alreadyJoinedHostInfo())

	err := JoinCluster(joinReconcileOpts(srv.URL))
	require.Error(t, err)
	require.Contains(t, err.Error(), "was not found in cluster")
	require.Contains(t, err.Error(), "different cluster")
	require.Contains(t, err.Error(), "kubehubcli reset")
	require.NotContains(t, err.Error(), "host already joined to a cluster. Clean up first")

	require.Equal(t, 0, stubs.ensureRunc)
	require.Equal(t, 0, stubs.refreshConfig)
	require.Equal(t, 0, stubs.refreshBootstrapOnly)
	require.Equal(t, 0, st.createCalls)
	require.Equal(t, 0, st.putCalls)
	require.Equal(t, 0, st.bootstrapCalls)
}

func TestJoinAlreadyJoinedIPMismatchFails(t *testing.T) {
	st := &joinReconcileServerState{
		nodeFound: true,
		nodeIP:    "10.0.0.99",
	}
	srv := newJoinReconcileServer(t, st)
	stubs := stubJoinReconcileHost(t, alreadyJoinedHostInfo())

	err := JoinCluster(joinReconcileOpts(srv.URL))
	require.Error(t, err)
	require.Contains(t, err.Error(), "already exists with IP 10.0.0.99, cannot join with IP 10.0.0.5")

	require.Equal(t, 0, stubs.ensureRunc)
	require.Equal(t, 0, stubs.refreshConfig)
	require.Equal(t, 0, stubs.refreshBootstrapOnly)
	require.Equal(t, 0, st.createCalls)
	require.Equal(t, 0, st.putCalls)
}

func TestJoinClusterWithClusterAlreadyJoinedStillErrors(t *testing.T) {
	st := &joinReconcileServerState{
		nodeFound: true,
		nodeIP:    "10.0.0.5",
	}
	srv := newJoinReconcileServer(t, st)
	stubs := stubJoinReconcileHost(t, alreadyJoinedHostInfo())

	// JoinClusterWithCluster is the setup-only entry point: creating a new
	// cluster on an already-joined host must keep erroring.
	err := JoinClusterWithCluster(joinReconcileOpts(srv.URL), &v202611.Cluster{})
	require.Error(t, err)
	require.Contains(t, err.Error(), "host already joined to a cluster. Clean up first")

	require.Equal(t, 0, st.getNodeCalls)
	require.Equal(t, 0, stubs.ensureRunc)
	require.Equal(t, 0, stubs.refreshConfig)
	require.Equal(t, 0, stubs.refreshBootstrapOnly)
}
