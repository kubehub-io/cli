package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	v202611 "github.com/kubehub-io/kubehubcli/pkg/clientlib/v202611"
	"github.com/kubehub-io/kubehubcli/pkg/kubehubcli"
)

func withTestHome(t *testing.T) string {
	t.Helper()
	oldHome := os.Getenv("HOME")
	dir := t.TempDir()
	if err := os.Setenv("HOME", dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Setenv("HOME", oldHome) })
	return dir
}

func writeCachedToken(t *testing.T) {
	t.Helper()
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(home, ".config", "kubehubcli")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(map[string]any{
		"access_token":  "test-access-token",
		"token_type":    "Bearer",
		"refresh_token": "test-refresh-token",
		"expiry":        time.Now().Add(24 * time.Hour).UTC().Format(time.RFC3339),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "token.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestClusterReconcileSendsETagHeader(t *testing.T) {
	withTestHome(t)
	writeCachedToken(t)

	const etag = `W/"cluster-etag-123"`

	var gotIfMatch string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{
				"metadata": map[string]any{"name": "pp2", "etag": etag},
				"spec":     map[string]any{"region": "us-east"},
			})
		case http.MethodPut:
			gotIfMatch = r.Header.Get("If-Match")
			w.WriteHeader(http.StatusOK)
		default:
			http.Error(w, "unexpected method", http.StatusMethodNotAllowed)
		}
	}))
	defer srv.Close()

	cmd := clusterReconcileCmd(&kubehubcli.Config{Server: srv.URL})
	cmd.SetArgs([]string{"--cluster", "pp2"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}

	if gotIfMatch != etag {
		t.Fatalf("If-Match header = %q, want %q", gotIfMatch, etag)
	}
}

func TestNodeReconcileSendsETagHeader(t *testing.T) {
	withTestHome(t)
	writeCachedToken(t)
	stubReconcileHost(t)

	const etag = `"node-etag-456"`
	var gotIfMatch string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			w.Header().Set("Content-Type", "application/json")
			if strings.HasSuffix(r.URL.Path, "/clusters/pp2") {
				json.NewEncoder(w).Encode(testClusterWithKubeletVersion("v1.37.3"))
				return
			}
			json.NewEncoder(w).Encode(map[string]any{
				"metadata": map[string]any{"name": "node1", "etag": etag},
				"spec": map[string]any{
					"os":   "ubuntu",
					"arch": "amd64",
					"meta": map[string]any{
						"labels": map[string]string{"runtime/gvisor": "enabled"},
					},
				},
			})
		case http.MethodPut:
			gotIfMatch = r.Header.Get("If-Match")
			w.WriteHeader(http.StatusOK)
		default:
			http.Error(w, "unexpected method", http.StatusMethodNotAllowed)
		}
	}))
	defer srv.Close()

	cmd := nodeReconcileCmd(&kubehubcli.Config{Server: srv.URL})
	cmd.SetArgs([]string{"--cluster", "pp2", "--node", "node1", "--disable-gvisor"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}

	if gotIfMatch != etag {
		t.Fatalf("If-Match header = %q, want %q", gotIfMatch, etag)
	}
}

func stubGvisorInstall(t *testing.T, calls *int) {
	t.Helper()
	orig := installGvisorOnHost
	t.Cleanup(func() { installGvisorOnHost = orig })
	installGvisorOnHost = func() error {
		*calls++
		return nil
	}
}

func stubGvisorUninstall(t *testing.T, calls *int) {
	t.Helper()
	orig := uninstallGvisorOnHost
	t.Cleanup(func() { uninstallGvisorOnHost = orig })
	uninstallGvisorOnHost = func() error {
		*calls++
		return nil
	}
}

func stubKernelSettings(t *testing.T, calls *int) {
	t.Helper()
	orig := ensureKernelSettingsOnNode
	t.Cleanup(func() { ensureKernelSettingsOnNode = orig })
	ensureKernelSettingsOnNode = func() error {
		*calls++
		return nil
	}
}

func stubSmolvmInstall(t *testing.T, calls *int) {
	t.Helper()
	orig := installSmolvmOnHost
	t.Cleanup(func() { installSmolvmOnHost = orig })
	installSmolvmOnHost = func() error {
		*calls++
		return nil
	}
}

func stubSmolvmUninstall(t *testing.T, calls *int) {
	t.Helper()
	orig := uninstallSmolvmOnHost
	t.Cleanup(func() { uninstallSmolvmOnHost = orig })
	uninstallSmolvmOnHost = func() error {
		*calls++
		return nil
	}
}

// captureRefreshConfigLabels records the labels handed to the kubelet
// config refresh (the kubelet --node-labels source). Call it after
// stubReconcileHost.
func captureRefreshConfigLabels(t *testing.T, labels *map[string]string) {
	t.Helper()
	orig := refreshConfigOnNode
	t.Cleanup(func() { refreshConfigOnNode = orig })
	refreshConfigOnNode = func(_ context.Context, _ *v202611.Client, _ v202611.RequestEditorFn, _, _ string, lbl map[string]string) error {
		*labels = lbl
		return nil
	}
}

// stubReconcileHost avoids touching the real host and auto-accepts the plan.
// It returns a counter that tracks how often the runc reconcile step ran.
func stubReconcileHost(t *testing.T) *int {
	t.Helper()

	origDetect := detectHostOnNode
	origEnsureKernelSettings := ensureKernelSettingsOnNode
	origEnsureRunc := ensureRuncOnNode
	origRefreshContainerd := refreshContainerdOnNode
	origRefreshCrictl := refreshCrictlOnNode
	origRefreshConfig := refreshConfigOnNode
	origInstallSmolvm := installSmolvmOnHost
	origUninstallGvisor := uninstallGvisorOnHost
	origUninstallSmolvm := uninstallSmolvmOnHost
	t.Cleanup(func() {
		detectHostOnNode = origDetect
		ensureKernelSettingsOnNode = origEnsureKernelSettings
		ensureRuncOnNode = origEnsureRunc
		refreshContainerdOnNode = origRefreshContainerd
		refreshCrictlOnNode = origRefreshCrictl
		refreshConfigOnNode = origRefreshConfig
		installSmolvmOnHost = origInstallSmolvm
		uninstallGvisorOnHost = origUninstallGvisor
		uninstallSmolvmOnHost = origUninstallSmolvm
	})

	runcCalls := 0
	detectHostOnNode = func() (*kubehubcli.HostInfo, error) {
		return &kubehubcli.HostInfo{
			Runc: &kubehubcli.BinaryInfo{Version: "runc version " + kubehubcli.RuncVersion},
		}, nil
	}
	ensureKernelSettingsOnNode = func() error { return nil }
	ensureRuncOnNode = func(info *kubehubcli.HostInfo) error {
		runcCalls++
		return nil
	}
	refreshContainerdOnNode = func(*kubehubcli.HostInfo) error { return nil }
	refreshCrictlOnNode = func(*kubehubcli.HostInfo) error { return nil }
	refreshConfigOnNode = func(context.Context, *v202611.Client, v202611.RequestEditorFn, string, string, map[string]string) error {
		return nil
	}
	// The smolvm and uninstall seams default to no-ops here; tests that
	// count calls override them (after this stub) with the stub* helpers
	// above. installGvisorOnHost is deliberately left alone so
	// stubGvisorInstall callers keep working in either order.
	installSmolvmOnHost = func() error { return nil }
	uninstallGvisorOnHost = func() error { return nil }
	uninstallSmolvmOnHost = func() error { return nil }

	kubehubcli.SetAutoAccept(true)
	t.Cleanup(func() { kubehubcli.SetAutoAccept(false) })

	return &runcCalls
}

func nodeReconcileServer(t *testing.T, putCalls *int) *httptest.Server {
	t.Helper()
	return nodeReconcileServerWithLabels(t, nil, putCalls, nil)
}

// nodeReconcileServerWithLabels is nodeReconcileServer with preset node
// labels on the GET response and optional capture of the PUT body.
func nodeReconcileServerWithLabels(t *testing.T, existingLabels map[string]string, putCalls *int, putNode *v202611.Node) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			w.Header().Set("Content-Type", "application/json")
			if strings.HasSuffix(r.URL.Path, "/clusters/pp2") {
				json.NewEncoder(w).Encode(testClusterWithKubeletVersion("v1.37.3"))
				return
			}
			spec := map[string]any{"os": "ubuntu", "arch": "amd64"}
			if existingLabels != nil {
				spec["meta"] = map[string]any{"labels": existingLabels}
			}
			json.NewEncoder(w).Encode(map[string]any{
				"metadata": map[string]any{"name": "node1", "etag": `"node-etag-456"`},
				"spec":     spec,
			})
		case http.MethodPut:
			*putCalls++
			if putNode != nil {
				if err := json.NewDecoder(r.Body).Decode(putNode); err != nil {
					t.Errorf("decode node update body: %v", err)
				}
			}
			w.WriteHeader(http.StatusOK)
		default:
			http.Error(w, "unexpected method", http.StatusMethodNotAllowed)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func testClusterWithKubeletVersion(version string) map[string]any {
	return map[string]any{
		"status": map[string]any{
			"controlPlaneComponents": map[string]any{
				"kubeApiserver": map[string]any{"version": version},
			},
		},
	}
}

func TestNodeReconcileInstallsSoftwareByDefault(t *testing.T) {
	withTestHome(t)
	writeCachedToken(t)

	var gvisorCalls, putCalls int
	stubGvisorInstall(t, &gvisorCalls)
	runcCalls := stubReconcileHost(t)

	srv := nodeReconcileServer(t, &putCalls)

	cmd := nodeReconcileCmd(&kubehubcli.Config{Server: srv.URL})
	cmd.SetArgs([]string{"--cluster", "pp2", "--node", "node1"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}

	if gvisorCalls != 1 {
		t.Fatalf("gVisor install calls = %d, want 1", gvisorCalls)
	}
	if *runcCalls != 1 {
		t.Fatalf("runc reconcile calls = %d, want 1", *runcCalls)
	}
	if putCalls != 1 {
		t.Fatalf("node update calls = %d, want 1", putCalls)
	}
}

func TestNodeReconcileEnsuresKernelSettings(t *testing.T) {
	withTestHome(t)
	writeCachedToken(t)

	var gvisorCalls, putCalls, kernelCalls int
	stubGvisorInstall(t, &gvisorCalls)
	stubReconcileHost(t)
	stubKernelSettings(t, &kernelCalls)

	srv := nodeReconcileServer(t, &putCalls)

	cmd := nodeReconcileCmd(&kubehubcli.Config{Server: srv.URL})
	cmd.SetArgs([]string{"--cluster", "pp2", "--node", "node1"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}

	if kernelCalls != 1 {
		t.Fatalf("kernel settings reconcile calls = %d, want 1", kernelCalls)
	}
	if gvisorCalls != 1 {
		t.Fatalf("gVisor install calls = %d, want 1", gvisorCalls)
	}
}

func TestNodeReconcileDisableGvisor(t *testing.T) {
	withTestHome(t)
	writeCachedToken(t)

	var gvisorCalls, putCalls int
	stubGvisorInstall(t, &gvisorCalls)
	runcCalls := stubReconcileHost(t)
	var gvisorUninstallCalls int
	stubGvisorUninstall(t, &gvisorUninstallCalls)

	srv := nodeReconcileServer(t, &putCalls)

	cmd := nodeReconcileCmd(&kubehubcli.Config{Server: srv.URL})
	cmd.SetArgs([]string{"--cluster", "pp2", "--node", "node1", "--disable-gvisor"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}

	if gvisorCalls != 0 {
		t.Fatalf("gVisor install calls = %d, want 0", gvisorCalls)
	}
	if gvisorUninstallCalls != 1 {
		t.Fatalf("gVisor uninstall calls = %d, want 1", gvisorUninstallCalls)
	}
	if *runcCalls != 1 {
		t.Fatalf("runc reconcile calls = %d, want 1", *runcCalls)
	}
	// The node had no labels and none are added, so the registration is
	// unchanged and not updated.
	if putCalls != 0 {
		t.Fatalf("node update calls = %d, want 0", putCalls)
	}
}

func TestNodeReconcileDisableGvisorRemovesLabel(t *testing.T) {
	withTestHome(t)
	writeCachedToken(t)

	var gvisorCalls, gvisorUninstallCalls, putCalls int
	stubGvisorInstall(t, &gvisorCalls)
	stubReconcileHost(t)
	stubGvisorUninstall(t, &gvisorUninstallCalls)
	var refreshedLabels map[string]string
	captureRefreshConfigLabels(t, &refreshedLabels)

	var putNode v202611.Node
	srv := nodeReconcileServerWithLabels(t, map[string]string{
		"zone":           "a",
		"runtime/gvisor": "enabled",
	}, &putCalls, &putNode)

	cmd := nodeReconcileCmd(&kubehubcli.Config{Server: srv.URL})
	cmd.SetArgs([]string{"--cluster", "pp2", "--node", "node1", "--disable-gvisor"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}

	if gvisorCalls != 0 {
		t.Fatalf("gVisor install calls = %d, want 0", gvisorCalls)
	}
	if gvisorUninstallCalls != 1 {
		t.Fatalf("gVisor uninstall calls = %d, want 1", gvisorUninstallCalls)
	}
	wantLabels := map[string]string{"zone": "a"}
	if !reflect.DeepEqual(refreshedLabels, wantLabels) {
		t.Fatalf("refreshed labels = %v, want %v (no runtime/gvisor)", refreshedLabels, wantLabels)
	}
	if putCalls != 1 {
		t.Fatalf("node update calls = %d, want 1", putCalls)
	}
	if putNode.Spec == nil || putNode.Spec.Meta == nil || putNode.Spec.Meta.Labels == nil {
		t.Fatalf("put node missing labels: %+v", putNode.Spec)
	}
	if labels := *putNode.Spec.Meta.Labels; !reflect.DeepEqual(labels, wantLabels) {
		t.Fatalf("registered labels = %v, want %v (no runtime/gvisor)", labels, wantLabels)
	}
}

func TestNodeReconcileInstallSmolvm(t *testing.T) {
	withTestHome(t)
	writeCachedToken(t)

	var gvisorCalls, putCalls int
	stubGvisorInstall(t, &gvisorCalls)
	stubReconcileHost(t)
	var smolvmCalls, smolvmUninstallCalls int
	stubSmolvmInstall(t, &smolvmCalls)
	stubSmolvmUninstall(t, &smolvmUninstallCalls)
	var refreshedLabels map[string]string
	captureRefreshConfigLabels(t, &refreshedLabels)

	var putNode v202611.Node
	srv := nodeReconcileServerWithLabels(t, nil, &putCalls, &putNode)

	cmd := nodeReconcileCmd(&kubehubcli.Config{Server: srv.URL})
	cmd.SetArgs([]string{"--cluster", "pp2", "--node", "node1", "--disable-gvisor", "--install-smolvm"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}

	if gvisorCalls != 0 {
		t.Fatalf("gVisor install calls = %d, want 0", gvisorCalls)
	}
	if smolvmCalls != 1 {
		t.Fatalf("smolvm install calls = %d, want 1", smolvmCalls)
	}
	if smolvmUninstallCalls != 0 {
		t.Fatalf("smolvm uninstall calls = %d, want 0", smolvmUninstallCalls)
	}
	wantLabels := map[string]string{"runtime/smolvm": "enabled"}
	if !reflect.DeepEqual(refreshedLabels, wantLabels) {
		t.Fatalf("refreshed labels = %v, want %v", refreshedLabels, wantLabels)
	}
	if putCalls != 1 {
		t.Fatalf("node update calls = %d, want 1", putCalls)
	}
	if putNode.Spec == nil || putNode.Spec.Meta == nil || putNode.Spec.Meta.Labels == nil {
		t.Fatalf("put node missing labels: %+v", putNode.Spec)
	}
	if labels := *putNode.Spec.Meta.Labels; !reflect.DeepEqual(labels, wantLabels) {
		t.Fatalf("registered labels = %v, want %v", labels, wantLabels)
	}
}

func TestNodeReconcileDisableSmolvm(t *testing.T) {
	withTestHome(t)
	writeCachedToken(t)

	var gvisorCalls, putCalls int
	stubGvisorInstall(t, &gvisorCalls)
	stubReconcileHost(t)
	var smolvmCalls, smolvmUninstallCalls int
	stubSmolvmInstall(t, &smolvmCalls)
	stubSmolvmUninstall(t, &smolvmUninstallCalls)
	var refreshedLabels map[string]string
	captureRefreshConfigLabels(t, &refreshedLabels)

	var putNode v202611.Node
	srv := nodeReconcileServerWithLabels(t, map[string]string{
		"runtime/gvisor": "enabled",
		"runtime/smolvm": "enabled",
	}, &putCalls, &putNode)

	cmd := nodeReconcileCmd(&kubehubcli.Config{Server: srv.URL})
	cmd.SetArgs([]string{"--cluster", "pp2", "--node", "node1", "--disable-smolvm"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}

	if gvisorCalls != 1 {
		t.Fatalf("gVisor install calls = %d, want 1 (default on)", gvisorCalls)
	}
	if smolvmCalls != 0 {
		t.Fatalf("smolvm install calls = %d, want 0", smolvmCalls)
	}
	if smolvmUninstallCalls != 1 {
		t.Fatalf("smolvm uninstall calls = %d, want 1", smolvmUninstallCalls)
	}
	wantLabels := map[string]string{"runtime/gvisor": "enabled"}
	if !reflect.DeepEqual(refreshedLabels, wantLabels) {
		t.Fatalf("refreshed labels = %v, want %v (no runtime/smolvm)", refreshedLabels, wantLabels)
	}
	if putCalls != 1 {
		t.Fatalf("node update calls = %d, want 1", putCalls)
	}
	if putNode.Spec == nil || putNode.Spec.Meta == nil || putNode.Spec.Meta.Labels == nil {
		t.Fatalf("put node missing labels: %+v", putNode.Spec)
	}
	if labels := *putNode.Spec.Meta.Labels; !reflect.DeepEqual(labels, wantLabels) {
		t.Fatalf("registered labels = %v, want %v (no runtime/smolvm)", labels, wantLabels)
	}
}

func TestNodeReconcileLeavesSmolvmAlone(t *testing.T) {
	withTestHome(t)
	writeCachedToken(t)

	var gvisorCalls, putCalls int
	stubGvisorInstall(t, &gvisorCalls)
	stubReconcileHost(t)
	var gvisorUninstallCalls, smolvmCalls, smolvmUninstallCalls int
	stubGvisorUninstall(t, &gvisorUninstallCalls)
	stubSmolvmInstall(t, &smolvmCalls)
	stubSmolvmUninstall(t, &smolvmUninstallCalls)
	var refreshedLabels map[string]string
	captureRefreshConfigLabels(t, &refreshedLabels)

	var putNode v202611.Node
	srv := nodeReconcileServerWithLabels(t, map[string]string{
		"runtime/gvisor": "enabled",
		"runtime/smolvm": "enabled",
	}, &putCalls, &putNode)

	// Neither smolvm flag: smolvm state is untouched and its label is
	// preserved, while --disable-gvisor still removes gVisor.
	cmd := nodeReconcileCmd(&kubehubcli.Config{Server: srv.URL})
	cmd.SetArgs([]string{"--cluster", "pp2", "--node", "node1", "--disable-gvisor"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}

	if smolvmCalls != 0 || smolvmUninstallCalls != 0 {
		t.Fatalf("smolvm install/uninstall calls = %d/%d, want 0/0", smolvmCalls, smolvmUninstallCalls)
	}
	if gvisorUninstallCalls != 1 {
		t.Fatalf("gVisor uninstall calls = %d, want 1", gvisorUninstallCalls)
	}
	wantLabels := map[string]string{"runtime/smolvm": "enabled"}
	if !reflect.DeepEqual(refreshedLabels, wantLabels) {
		t.Fatalf("refreshed labels = %v, want %v (smolvm label preserved)", refreshedLabels, wantLabels)
	}
	if putCalls != 1 {
		t.Fatalf("node update calls = %d, want 1", putCalls)
	}
	if putNode.Spec == nil || putNode.Spec.Meta == nil || putNode.Spec.Meta.Labels == nil {
		t.Fatalf("put node missing labels: %+v", putNode.Spec)
	}
	if labels := *putNode.Spec.Meta.Labels; !reflect.DeepEqual(labels, wantLabels) {
		t.Fatalf("registered labels = %v, want %v (smolvm label preserved)", labels, wantLabels)
	}
}

func TestReconcileOptionsFromCmdSmolvmFlagConflict(t *testing.T) {
	cmd := nodeReconcileCmd(&kubehubcli.Config{})
	if err := cmd.Flags().Parse([]string{"--install-smolvm", "--disable-smolvm"}); err != nil {
		t.Fatal(err)
	}
	if _, err := reconcileOptionsFromCmd(cmd); err == nil ||
		!strings.Contains(err.Error(), "--install-smolvm") ||
		!strings.Contains(err.Error(), "--disable-smolvm") {
		t.Fatalf("conflicting smolvm flags error = %v, want mention of both flags", err)
	}

	// Defaults: gVisor on, smolvm left alone.
	cmd = nodeReconcileCmd(&kubehubcli.Config{})
	if err := cmd.Flags().Parse(nil); err != nil {
		t.Fatal(err)
	}
	opts, err := reconcileOptionsFromCmd(cmd)
	if err != nil {
		t.Fatal(err)
	}
	if !opts.InstallGvisor || opts.DisableGvisor || opts.InstallSmolvm || opts.DisableSmolvm {
		t.Fatalf("default reconcile opts = %+v, want InstallGvisor only", opts)
	}

	// Explicit disables.
	cmd = nodeReconcileCmd(&kubehubcli.Config{})
	if err := cmd.Flags().Parse([]string{"--disable-gvisor", "--disable-smolvm"}); err != nil {
		t.Fatal(err)
	}
	opts, err = reconcileOptionsFromCmd(cmd)
	if err != nil {
		t.Fatal(err)
	}
	if opts.InstallGvisor || !opts.DisableGvisor || opts.InstallSmolvm || !opts.DisableSmolvm {
		t.Fatalf("disable reconcile opts = %+v, want DisableGvisor+DisableSmolvm", opts)
	}
}
