package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	v202611 "github.com/kubehub-io/kubehubcli/pkg/clientlib/v202611"
	"github.com/kubehub-io/kubehubcli/pkg/kubehubcli"
	"github.com/spf13/cobra"
)

func TestClusterCreateCmdBuildsRequest(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/apis/v202611/clusters" {
			t.Errorf("request = %s %s, want POST /apis/v202611/clusters", r.Method, r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer test-token" {
			t.Errorf("Authorization = %q, want Bearer test-token", got)
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode request body: %v", err)
		}
		if got := body["metadata"].(map[string]any)["name"]; got != "demo" {
			t.Errorf("metadata.name = %v, want demo", got)
		}
		spec := body["spec"].(map[string]any)
		if got := spec["region"]; got != "local" {
			t.Errorf("spec.region = %v, want local", got)
		}
		if got := spec["network"].(map[string]any)["cni"]; got != "cilium" {
			t.Errorf("spec.network.cni = %v, want cilium", got)
		}
		if got := spec["storageProfile"].(map[string]any)["backend"]; got != "local-path-provisioner" {
			t.Errorf("spec.storageProfile.backend = %v, want local-path-provisioner", got)
		}
		controllers := spec["managedControllerProfile"].(map[string]any)["enabledControllers"].([]any)
		if fmt.Sprint(controllers) != "[agent-sandbox cnpg]" {
			t.Errorf("managed controllers = %v, want [agent-sandbox cnpg]", controllers)
		}
		w.WriteHeader(http.StatusCreated)
	}))
	defer server.Close()

	cmd := clusterCmd(&kubehubcli.Config{Server: server.URL, Token: "test-token"})
	cmd.SetArgs([]string{"create", "--name", "demo", "--location", "local", "--managed-controllers", "agent-sandbox, cnpg"})
	var output bytes.Buffer
	cmd.SetOut(&output)
	if err := cmd.Execute(); err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if got := output.String(); got != "Cluster demo created successfully\n" {
		t.Errorf("output = %q", got)
	}
}

func TestClusterCreateFromJSON(t *testing.T) {
	const requestJSON = `{"metadata":{"name":"from-file"},"spec":{"region":"local"}}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := new(bytes.Buffer)
		_, _ = body.ReadFrom(r.Body)
		if got := body.String(); got != requestJSON {
			t.Errorf("request body = %q, want %q", got, requestJSON)
		}
		w.WriteHeader(http.StatusCreated)
	}))
	defer server.Close()

	path := t.TempDir() + "/cluster.json"
	if err := os.WriteFile(path, []byte(requestJSON), 0600); err != nil {
		t.Fatal(err)
	}
	cmd := clusterCmd(&kubehubcli.Config{Server: server.URL, Token: "test-token"})
	cmd.SetArgs([]string{"create", "--from-json", path})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
}

func TestClusterCreateFromJSONIsMutuallyExclusive(t *testing.T) {
	cmd := clusterCmd(&kubehubcli.Config{})
	cmd.SetArgs([]string{"create", "--from-json", "request.json", "--cni", "cilium"})
	err := cmd.Execute()
	if err == nil || !strings.Contains(err.Error(), "--from-json cannot be used with --cni") {
		t.Fatalf("Execute() error = %v, want --from-json conflict", err)
	}
}

func TestClusterCreateReconcilesExistingCluster(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/apis/v202611/clusters":
			w.WriteHeader(http.StatusConflict)
			fmt.Fprint(w, `{"error":{"code":"ALREADY_EXISTS","message":"cluster already exists"}}`)
		case r.Method == http.MethodGet && r.URL.Path == "/apis/v202611/clusters/demo":
			fmt.Fprint(w, `{
				"metadata":{"name":"demo","etag":"etag-1"},
				"spec":{
					"region":"old-region",
					"network":{"cni":"cilium","podCIDR":"10.10.0.0/16","serviceCIDR":"10.20.0.0/16"},
					"storageProfile":{"backend":"local-path-provisioner"},
					"monitoringProfile":{"enabled":true},
					"managedControllerProfile":{"enabledControllers":["cnpg"]}
				}
			}`)
		case r.Method == http.MethodPut && r.URL.Path == "/apis/v202611/clusters/demo":
			if got := r.Header.Get("If-Match"); got != "etag-1" {
				t.Errorf("If-Match = %q, want etag-1", got)
			}
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode update body: %v", err)
			}
			spec := body["spec"].(map[string]any)
			if got := spec["region"]; got != "new-region" {
				t.Errorf("spec.region = %v, want new-region", got)
			}
			network := spec["network"].(map[string]any)
			if got := network["cni"]; got != "flannel" {
				t.Errorf("spec.network.cni = %v, want flannel", got)
			}
			if got := network["podCIDR"]; got != "10.10.0.0/16" {
				t.Errorf("spec.network.podCIDR = %v, want preserved CIDR", got)
			}
			if got := spec["storageProfile"].(map[string]any)["backend"]; got != "longhorn" {
				t.Errorf("storage backend = %v, want longhorn", got)
			}
			if got := spec["monitoringProfile"].(map[string]any)["enabled"]; got != true {
				t.Errorf("monitoring enabled = %v, want preserved true", got)
			}
			controllers := spec["managedControllerProfile"].(map[string]any)["enabledControllers"].([]any)
			if fmt.Sprint(controllers) != "[cnpg]" {
				t.Errorf("managed controllers = %v, want preserved [cnpg]", controllers)
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	cmd := clusterCmd(&kubehubcli.Config{Server: server.URL, Token: "test-token"})
	cmd.SetArgs([]string{
		"create", "--name", "demo", "--location", "new-region",
		"--cni", "flannel", "--storage", "longhorn", "--reconcile",
	})
	var output bytes.Buffer
	cmd.SetOut(&output)
	if err := cmd.Execute(); err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if got := output.String(); got != "Cluster demo already existed; reconciled successfully\n" {
		t.Errorf("output = %q", got)
	}
}

func TestMergeClusterRequestCopiesAuthenticationAndAuthorization(t *testing.T) {
	oldProvider := "old-idp"
	newProvider := "new-idp"
	makeExisting := func() v202611.Cluster {
		return v202611.Cluster{
			Spec: &v202611.ClusterSpec{
				Authentication: &v202611.AuthenticationProfile{
					OidcProviders: &[]v202611.OpenIDProvider{{Name: oldProvider}},
				},
				Authorization: &v202611.AuthorizationProfile{
					Rolebindings: &[]v202611.RBACRoleBinding{{Name: "old-binding"}},
				},
			},
		}
	}
	existing := makeExisting()
	desired := v202611.ClusterRequest{
		Spec: &v202611.ClusterSpec{
			Authentication: &v202611.AuthenticationProfile{
				OidcProviders: &[]v202611.OpenIDProvider{{Name: newProvider}},
			},
			Authorization: &v202611.AuthorizationProfile{
				Rolebindings: &[]v202611.RBACRoleBinding{{Name: "new-binding"}},
			},
		},
	}

	merged := mergeClusterRequest(existing, desired)
	if merged.Spec.Authentication == nil || merged.Spec.Authentication.OidcProviders == nil || len(*merged.Spec.Authentication.OidcProviders) != 1 || (*merged.Spec.Authentication.OidcProviders)[0].Name != newProvider {
		t.Fatalf("merged authentication = %+v, want provider %q", merged.Spec.Authentication, newProvider)
	}
	if merged.Spec.Authorization == nil || merged.Spec.Authorization.Rolebindings == nil || len(*merged.Spec.Authorization.Rolebindings) != 1 || (*merged.Spec.Authorization.Rolebindings)[0].Name != "new-binding" {
		t.Fatalf("merged authorization = %+v, want binding new-binding", merged.Spec.Authorization)
	}

	preserved := mergeClusterRequest(makeExisting(), v202611.ClusterRequest{Spec: &v202611.ClusterSpec{}})
	if preserved.Spec.Authentication == nil || (*preserved.Spec.Authentication.OidcProviders)[0].Name != oldProvider {
		t.Fatalf("omitted authentication was not preserved: %+v", preserved.Spec.Authentication)
	}
	if preserved.Spec.Authorization == nil || (*preserved.Spec.Authorization.Rolebindings)[0].Name != "old-binding" {
		t.Fatalf("omitted authorization was not preserved: %+v", preserved.Spec.Authorization)
	}
}

func TestServerInfoCmdPrintsMetadata(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/apis/v202611/metadata" {
			t.Errorf("request = %s %s, want GET /apis/v202611/metadata", r.Method, r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer test-token" {
			t.Errorf("Authorization = %q, want Bearer test-token", got)
		}
		fmt.Fprint(w, `{"regions":["local"]}`)
	}))
	defer server.Close()

	cmd := serverInfoCmd(&kubehubcli.Config{Server: server.URL, Token: "test-token"})
	var output bytes.Buffer
	cmd.SetOut(&output)
	if err := cmd.Execute(); err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if got := strings.TrimSpace(output.String()); got != "{\n  \"regions\": [\n    \"local\"\n  ]\n}" {
		t.Errorf("output = %q", got)
	}
}

func fastClusterPollInterval(t *testing.T, interval time.Duration) {
	t.Helper()
	orig := clusterPollInterval
	clusterPollInterval = interval
	t.Cleanup(func() { clusterPollInterval = orig })
}

func clusterJSON(publicDNS, state string) string {
	return fmt.Sprintf(`{
		"metadata":{"name":"demo"},
		"spec":{"region":"local","network":{"cni":"cilium","podCIDR":"10.10.0.0/16","serviceCIDR":"10.20.0.0/16"}},
		"status":{"state":%q,"publicDns":%q}
	}`, state, publicDNS)
}

func decodeClusterStdout(t *testing.T, output string) (name, publicDNS, state string) {
	t.Helper()
	var doc struct {
		Metadata struct {
			Name string `json:"name"`
		} `json:"metadata"`
		Status struct {
			PublicDNS string `json:"publicDns"`
			State     string `json:"state"`
		} `json:"status"`
	}
	if err := json.Unmarshal([]byte(output), &doc); err != nil {
		t.Fatalf("stdout does not parse as a single JSON document: %v\nstdout:\n%s", err, output)
	}
	return doc.Metadata.Name, doc.Status.PublicDNS, doc.Status.State
}

func TestClusterCreateJSONOutput(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/apis/v202611/clusters" {
			t.Errorf("request = %s %s, want POST /apis/v202611/clusters", r.Method, r.URL.Path)
		}
		w.WriteHeader(http.StatusCreated)
		fmt.Fprint(w, clusterJSON("demo.example.com", "ready"))
	}))
	defer server.Close()

	cmd := clusterCmd(&kubehubcli.Config{Server: server.URL, Token: "test-token"})
	cmd.SetArgs([]string{"create", "--name", "demo", "--location", "local", "-o", "json"})
	var output, errOutput bytes.Buffer
	cmd.SetOut(&output)
	cmd.SetErr(&errOutput)
	if err := cmd.Execute(); err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if strings.Contains(output.String(), "created successfully") {
		t.Errorf("stdout contains a human success line, want only the JSON document:\n%s", output.String())
	}
	name, publicDNS, state := decodeClusterStdout(t, output.String())
	if name != "demo" || publicDNS != "demo.example.com" || state != "ready" {
		t.Errorf("decoded cluster = name %q publicDns %q state %q, want demo/demo.example.com/ready", name, publicDNS, state)
	}
}

func TestClusterCreateYAMLOutput(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
		fmt.Fprint(w, clusterJSON("demo.example.com", "ready"))
	}))
	defer server.Close()

	cmd := clusterCmd(&kubehubcli.Config{Server: server.URL, Token: "test-token"})
	cmd.SetArgs([]string{"create", "--name", "demo", "--location", "local", "-o", "yaml"})
	var output, errOutput bytes.Buffer
	cmd.SetOut(&output)
	cmd.SetErr(&errOutput)
	if err := cmd.Execute(); err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	// YAML must use the canonical API wire key, not a Go-field-derived one.
	if !strings.Contains(output.String(), "publicDns: demo.example.com") {
		t.Errorf("yaml output = %q, want it to contain canonical publicDns key", output.String())
	}
	if strings.Contains(output.String(), "publicdns:") {
		t.Errorf("yaml output uses non-canonical publicdns key:\n%s", output.String())
	}
	if strings.Contains(output.String(), "created successfully") {
		t.Errorf("stdout contains a human success line, want only the YAML document:\n%s", output.String())
	}
}

func TestClusterCreateWait(t *testing.T) {
	fastClusterPollInterval(t, 10*time.Millisecond)
	polls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/apis/v202611/clusters":
			w.WriteHeader(http.StatusCreated)
			fmt.Fprint(w, clusterJSON("", "provisioning"))
		case r.Method == http.MethodGet && r.URL.Path == "/apis/v202611/clusters/demo":
			polls++
			if polls < 3 {
				fmt.Fprint(w, clusterJSON("", "provisioning"))
				return
			}
			fmt.Fprint(w, clusterJSON("ready.example.com", "ready"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	cmd := clusterCmd(&kubehubcli.Config{Server: server.URL, Token: "test-token"})
	cmd.SetArgs([]string{"create", "--name", "demo", "--location", "local", "--wait", "--wait-timeout", "5s", "-o", "json"})
	var output, errOutput bytes.Buffer
	cmd.SetOut(&output)
	cmd.SetErr(&errOutput)
	if err := cmd.Execute(); err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if polls < 3 {
		t.Errorf("polls = %d, want >= 3", polls)
	}
	name, publicDNS, state := decodeClusterStdout(t, output.String())
	if name != "demo" || publicDNS != "ready.example.com" || state != "ready" {
		t.Errorf("decoded cluster = name %q publicDns %q state %q, want demo/ready.example.com/ready", name, publicDNS, state)
	}
}

func TestClusterCreateWaitTimeout(t *testing.T) {
	fastClusterPollInterval(t, 10*time.Millisecond)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/apis/v202611/clusters":
			w.WriteHeader(http.StatusCreated)
			fmt.Fprint(w, clusterJSON("", "provisioning"))
		case r.Method == http.MethodGet && r.URL.Path == "/apis/v202611/clusters/demo":
			fmt.Fprint(w, clusterJSON("", "provisioning"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	cmd := clusterCmd(&kubehubcli.Config{Server: server.URL, Token: "test-token"})
	cmd.SetArgs([]string{"create", "--name", "demo", "--location", "local", "--wait", "--wait-timeout", "60ms", "-o", "json"})
	var output, errOutput bytes.Buffer
	cmd.SetOut(&output)
	cmd.SetErr(&errOutput)
	err := cmd.Execute()
	if err == nil {
		t.Fatal("Execute() error = nil, want --wait timeout error")
	}
	for _, want := range []string{`"demo"`, `state="provisioning"`, `publicDns=""`} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error = %q, want it to contain %q", err.Error(), want)
		}
	}
	if got := output.String(); got != "" {
		t.Errorf("stdout = %q, want no document on --wait timeout", got)
	}
}

func TestClusterInfoJSONOutput(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/apis/v202611/clusters/demo" {
			t.Errorf("request = %s %s, want GET /apis/v202611/clusters/demo", r.Method, r.URL.Path)
		}
		fmt.Fprint(w, clusterJSON("info.example.com", "ready"))
	}))
	defer server.Close()

	cmd := clusterCmd(&kubehubcli.Config{Server: server.URL, Token: "test-token"})
	cmd.SetArgs([]string{"info", "--cluster", "demo", "-o", "json"})
	var output, errOutput bytes.Buffer
	cmd.SetOut(&output)
	cmd.SetErr(&errOutput)
	if err := cmd.Execute(); err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	name, publicDNS, state := decodeClusterStdout(t, output.String())
	if name != "demo" || publicDNS != "info.example.com" || state != "ready" {
		t.Errorf("decoded cluster = name %q publicDns %q state %q, want demo/info.example.com/ready", name, publicDNS, state)
	}
}

func TestClusterInfoTextOutputUnchanged(t *testing.T) {
	var logBuf bytes.Buffer
	oldLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, nil)))
	t.Cleanup(func() { slog.SetDefault(oldLogger) })

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, clusterJSON("demo.example.com", "ready"))
	}))
	defer server.Close()

	cmd := clusterCmd(&kubehubcli.Config{Server: server.URL, Token: "test-token"})
	cmd.SetArgs([]string{"info", "--cluster", "demo"})
	var output, errOutput bytes.Buffer
	cmd.SetOut(&output)
	cmd.SetErr(&errOutput)
	if err := cmd.Execute(); err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if got := output.String(); got != "" {
		t.Errorf("stdout = %q, want empty in text mode (logs go to stderr)", got)
	}
	for _, want := range []string{"Name: demo", "Region: local", "Public DNS: demo.example.com"} {
		if !strings.Contains(logBuf.String(), want) {
			t.Errorf("text logs = %q, want them to contain %q", logBuf.String(), want)
		}
	}
}

func TestClusterCreateReconcileJSON(t *testing.T) {
	getCalls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/apis/v202611/clusters":
			w.WriteHeader(http.StatusConflict)
			fmt.Fprint(w, `{"error":{"code":"ALREADY_EXISTS","message":"cluster already exists"}}`)
		case r.Method == http.MethodGet && r.URL.Path == "/apis/v202611/clusters/demo":
			getCalls++
			if getCalls == 1 {
				// The GET inside reconcileExistingCluster, before the PUT.
				fmt.Fprint(w, `{
					"metadata":{"name":"demo","etag":"etag-1"},
					"spec":{
						"region":"old-region",
						"network":{"cni":"cilium","podCIDR":"10.10.0.0/16","serviceCIDR":"10.20.0.0/16"},
						"storageProfile":{"backend":"local-path-provisioner"},
						"monitoringProfile":{"enabled":true},
						"managedControllerProfile":{"enabledControllers":["cnpg"]}
					}
				}`)
				return
			}
			// The GET after a successful reconcile, whose result is rendered.
			fmt.Fprint(w, clusterJSON("reconciled.example.com", "ready"))
		case r.Method == http.MethodPut && r.URL.Path == "/apis/v202611/clusters/demo":
			if got := r.Header.Get("If-Match"); got != "etag-1" {
				t.Errorf("If-Match = %q, want etag-1", got)
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	cmd := clusterCmd(&kubehubcli.Config{Server: server.URL, Token: "test-token"})
	cmd.SetArgs([]string{
		"create", "--name", "demo", "--location", "new-region",
		"--cni", "flannel", "--storage", "longhorn", "--reconcile", "-o", "json",
	})
	var output, errOutput bytes.Buffer
	cmd.SetOut(&output)
	cmd.SetErr(&errOutput)
	if err := cmd.Execute(); err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if getCalls < 2 {
		t.Errorf("GET calls = %d, want >= 2 (reconcile fetch + post-reconcile fetch)", getCalls)
	}
	if strings.Contains(output.String(), "reconciled successfully") {
		t.Errorf("stdout contains a human success line, want only the JSON document:\n%s", output.String())
	}
	name, publicDNS, state := decodeClusterStdout(t, output.String())
	if name != "demo" || publicDNS != "reconciled.example.com" || state != "ready" {
		t.Errorf("decoded cluster = name %q publicDns %q state %q, want demo/reconciled.example.com/ready", name, publicDNS, state)
	}
}

func TestClusterCreateInvalidOutput(t *testing.T) {
	cmd := clusterCmd(&kubehubcli.Config{Server: "http://127.0.0.1:1", Token: "test-token"})
	cmd.SetArgs([]string{"create", "--name", "demo", "--location", "local", "-o", "xml"})
	var output, errOutput bytes.Buffer
	cmd.SetOut(&output)
	cmd.SetErr(&errOutput)
	err := cmd.Execute()
	if err == nil || !strings.Contains(err.Error(), `invalid --output "xml"`) {
		t.Fatalf("Execute() error = %v, want invalid --output error", err)
	}
}

func TestGlobalOutputFlagBeforeSubcommand(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, clusterJSON("global.example.com", "ready"))
	}))
	defer server.Close()

	cmd := newRootCmd(&kubehubcli.Config{Server: server.URL})
	cmd.SetArgs([]string{"-o", "json", "cluster", "info", "--cluster", "demo", "--token", "test-token"})
	var output, errOutput bytes.Buffer
	cmd.SetOut(&output)
	cmd.SetErr(&errOutput)
	if err := cmd.Execute(); err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	name, publicDNS, _ := decodeClusterStdout(t, output.String())
	if name != "demo" || publicDNS != "global.example.com" {
		t.Errorf("decoded cluster = %q/%q, want demo/global.example.com", name, publicDNS)
	}
}

func TestOutputFlagBetweenGroupAndLeaf(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, clusterJSON("group.example.com", "ready"))
	}))
	defer server.Close()

	cmd := clusterCmd(&kubehubcli.Config{Server: server.URL, Token: "test-token"})
	cmd.SetArgs([]string{"-o", "json", "info", "--cluster", "demo"})
	var output, errOutput bytes.Buffer
	cmd.SetOut(&output)
	cmd.SetErr(&errOutput)
	if err := cmd.Execute(); err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	_, publicDNS, _ := decodeClusterStdout(t, output.String())
	if publicDNS != "group.example.com" {
		t.Errorf("publicDns = %q, want group.example.com", publicDNS)
	}
}

func TestServerInfoYAMLOutput(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"regions":["local","eu"]}`)
	}))
	defer server.Close()

	cmd := serverInfoCmd(&kubehubcli.Config{Server: server.URL, Token: "test-token"})
	cmd.SetArgs([]string{"-o", "yaml"})
	var output, errOutput bytes.Buffer
	cmd.SetOut(&output)
	cmd.SetErr(&errOutput)
	if err := cmd.Execute(); err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if !strings.Contains(output.String(), "regions:") || !strings.Contains(output.String(), "local") {
		t.Errorf("yaml output = %q, want regions document", output.String())
	}
}

func nodeJSON(name string) string {
	return fmt.Sprintf(`{"metadata":{"name":%q},"spec":{"os":"ubuntu","arch":"amd64","meta":{"ipv4":"10.0.0.5"}}}`, name)
}

func TestNodeInfoJSONOutput(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/apis/v202611/clusters/demo/nodes/node1" {
			t.Errorf("request = %s %s, want GET node", r.Method, r.URL.Path)
		}
		fmt.Fprint(w, nodeJSON("node1"))
	}))
	defer server.Close()

	cmd := nodeCmd(&kubehubcli.Config{Server: server.URL, Token: "test-token"})
	cmd.SetArgs([]string{"info", "--cluster", "demo", "--node", "node1", "-o", "json"})
	var output, errOutput bytes.Buffer
	cmd.SetOut(&output)
	cmd.SetErr(&errOutput)
	if err := cmd.Execute(); err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	var doc struct {
		Metadata struct {
			Name string `json:"name"`
		} `json:"metadata"`
		Spec struct {
			OS string `json:"os"`
		} `json:"spec"`
	}
	if err := json.Unmarshal(output.Bytes(), &doc); err != nil {
		t.Fatalf("stdout does not parse as JSON: %v\n%s", err, output.String())
	}
	if doc.Metadata.Name != "node1" || doc.Spec.OS != "ubuntu" {
		t.Errorf("decoded node = %q/%q, want node1/ubuntu", doc.Metadata.Name, doc.Spec.OS)
	}
}

func TestNodeInfoListJSONOutput(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/apis/v202611/clusters/demo/nodes" {
			t.Errorf("request = %s %s, want GET nodes", r.Method, r.URL.Path)
		}
		fmt.Fprint(w, "["+nodeJSON("node1")+","+nodeJSON("node2")+"]")
	}))
	defer server.Close()

	cmd := nodeCmd(&kubehubcli.Config{Server: server.URL, Token: "test-token"})
	cmd.SetArgs([]string{"info", "--cluster", "demo", "-o", "json"})
	var output, errOutput bytes.Buffer
	cmd.SetOut(&output)
	cmd.SetErr(&errOutput)
	if err := cmd.Execute(); err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	var docs []struct {
		Metadata struct {
			Name string `json:"name"`
		} `json:"metadata"`
	}
	if err := json.Unmarshal(output.Bytes(), &docs); err != nil {
		t.Fatalf("stdout does not parse as JSON array: %v\n%s", err, output.String())
	}
	if len(docs) != 2 || docs[0].Metadata.Name != "node1" || docs[1].Metadata.Name != "node2" {
		t.Errorf("decoded nodes = %+v, want [node1 node2]", docs)
	}
}

func TestInspectJSONOutput(t *testing.T) {
	origDetect := detectHostOnNode
	detectHostOnNode = func() (*kubehubcli.HostInfo, error) {
		return &kubehubcli.HostInfo{
			HostIPs:    []string{"10.0.0.5"},
			OS:         "linux",
			Arch:       "amd64",
			Kernel:     "6.8.0",
			Containerd: &kubehubcli.ContainerdInfo{Version: "2.0.0", State: "running"},
			Kubelet:    &kubehubcli.KubeletInfo{Version: "v1.32.0", State: "running"},
		}, nil
	}
	t.Cleanup(func() { detectHostOnNode = origDetect })

	cmd := inspectCmd()
	cmd.SetArgs([]string{"-o", "json"})
	var output, errOutput bytes.Buffer
	cmd.SetOut(&output)
	cmd.SetErr(&errOutput)
	if err := cmd.Execute(); err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	var doc map[string]any
	if err := json.Unmarshal(output.Bytes(), &doc); err != nil {
		t.Fatalf("stdout does not parse as JSON: %v\n%s", err, output.String())
	}
	if doc["os"] != "linux" || doc["arch"] != "amd64" {
		t.Errorf("decoded inspect os/arch = %v/%v, want linux/amd64", doc["os"], doc["arch"])
	}
	containerd, ok := doc["containerd"].(map[string]any)
	if !ok || containerd["version"] != "2.0.0" {
		t.Errorf("containerd = %v, want version 2.0.0", doc["containerd"])
	}
}

func TestNodeDeleteJSONOutput(t *testing.T) {
	kubehubcli.SetAutoAccept(true)
	t.Cleanup(func() { kubehubcli.SetAutoAccept(false) })

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodDelete || r.URL.Path != "/apis/v202611/clusters/demo/nodes/node1" {
			t.Errorf("request = %s %s, want DELETE node", r.Method, r.URL.Path)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	cmd := nodeCmd(&kubehubcli.Config{Server: server.URL, Token: "test-token"})
	cmd.SetArgs([]string{"delete", "--cluster", "demo", "--node", "node1", "-o", "json"})
	var output, errOutput bytes.Buffer
	cmd.SetOut(&output)
	cmd.SetErr(&errOutput)
	if err := cmd.Execute(); err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	var doc map[string]any
	if err := json.Unmarshal(output.Bytes(), &doc); err != nil {
		t.Fatalf("stdout does not parse as JSON: %v\n%s", err, output.String())
	}
	if doc["deleted"] != true || doc["node"] != "node1" || doc["cluster"] != "demo" {
		t.Errorf("decoded result = %v, want cluster=demo node=node1 deleted=true", doc)
	}
}

func writeSpecFile(t *testing.T, name, content string) string {
	t.Helper()
	path := t.TempDir() + "/" + name
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestClusterCreateFromYAMLSpec(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode request body: %v", err)
		}
		if got := body["metadata"].(map[string]any)["name"]; got != "from-yaml" {
			t.Errorf("metadata.name = %v, want from-yaml", got)
		}
		spec := body["spec"].(map[string]any)
		if got := spec["region"]; got != "local" {
			t.Errorf("spec.region = %v, want local", got)
		}
		if got := spec["network"].(map[string]any)["cni"]; got != "cilium" {
			t.Errorf("spec.network.cni = %v, want cilium", got)
		}
		if got := spec["storageProfile"].(map[string]any)["backend"]; got != "longhorn" {
			t.Errorf("spec.storageProfile.backend = %v, want longhorn", got)
		}
		w.WriteHeader(http.StatusCreated)
	}))
	defer server.Close()

	path := writeSpecFile(t, "spec.yaml", `
metadata:
  name: from-yaml
spec:
  region: local
  network:
    cni: cilium
  storageProfile:
    backend: longhorn
`)
	cmd := clusterCmd(&kubehubcli.Config{Server: server.URL, Token: "test-token"})
	cmd.SetArgs([]string{"create", "--from-spec", path})
	var output, errOutput bytes.Buffer
	cmd.SetOut(&output)
	cmd.SetErr(&errOutput)
	if err := cmd.Execute(); err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if got := output.String(); got != "Cluster from-yaml created successfully\n" {
		t.Errorf("output = %q", got)
	}
}

func TestClusterCreateFromYAMLReconcile(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/apis/v202611/clusters":
			w.WriteHeader(http.StatusConflict)
			fmt.Fprint(w, `{"error":{"code":"ALREADY_EXISTS","message":"cluster already exists"}}`)
		case r.Method == http.MethodGet && r.URL.Path == "/apis/v202611/clusters/demo":
			fmt.Fprint(w, `{"metadata":{"name":"demo","etag":"etag-1"},"spec":{"region":"old-region","network":{"cni":"cilium"}}}`)
		case r.Method == http.MethodPut && r.URL.Path == "/apis/v202611/clusters/demo":
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode update body: %v", err)
			}
			spec := body["spec"].(map[string]any)
			if got := spec["region"]; got != "new-region" {
				t.Errorf("spec.region = %v, want new-region", got)
			}
			if got := spec["network"].(map[string]any)["cni"]; got != "flannel" {
				t.Errorf("spec.network.cni = %v, want flannel", got)
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	path := writeSpecFile(t, "spec.yml", `
metadata:
  name: demo
spec:
  region: new-region
  network:
    cni: flannel
`)
	cmd := clusterCmd(&kubehubcli.Config{Server: server.URL, Token: "test-token"})
	cmd.SetArgs([]string{"create", "--from-spec", path, "--reconcile"})
	var output, errOutput bytes.Buffer
	cmd.SetOut(&output)
	cmd.SetErr(&errOutput)
	if err := cmd.Execute(); err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if got := output.String(); got != "Cluster demo already existed; reconciled successfully\n" {
		t.Errorf("output = %q", got)
	}
}

func TestClusterCreateFromSpecRejectsUnsupportedType(t *testing.T) {
	path := writeSpecFile(t, "spec.txt", `{"metadata":{"name":"demo"}}`)
	cmd := clusterCmd(&kubehubcli.Config{Server: "http://127.0.0.1:1", Token: "test-token"})
	cmd.SetArgs([]string{"create", "--from-spec", path})
	var output, errOutput bytes.Buffer
	cmd.SetOut(&output)
	cmd.SetErr(&errOutput)
	err := cmd.Execute()
	if err == nil || !strings.Contains(err.Error(), "unsupported spec file") || !strings.Contains(err.Error(), ".json, .yaml, or .yml") {
		t.Fatalf("Execute() error = %v, want unsupported spec file type error", err)
	}
}

func TestClusterCreateFromSpecInvalidYAML(t *testing.T) {
	path := writeSpecFile(t, "spec.yaml", ":\n\t- [\n")
	cmd := clusterCmd(&kubehubcli.Config{Server: "http://127.0.0.1:1", Token: "test-token"})
	cmd.SetArgs([]string{"create", "--from-spec", path})
	var output, errOutput bytes.Buffer
	cmd.SetOut(&output)
	cmd.SetErr(&errOutput)
	err := cmd.Execute()
	if err == nil || !strings.Contains(err.Error(), "does not contain valid YAML") {
		t.Fatalf("Execute() error = %v, want invalid YAML error", err)
	}
}

func TestClusterCreateFromSpecAndFromJSONConflict(t *testing.T) {
	cmd := clusterCmd(&kubehubcli.Config{Server: "http://127.0.0.1:1", Token: "test-token"})
	cmd.SetArgs([]string{"create", "--from-spec", "spec.yaml", "--from-json", "spec.json"})
	var output, errOutput bytes.Buffer
	cmd.SetOut(&output)
	cmd.SetErr(&errOutput)
	err := cmd.Execute()
	if err == nil || !strings.Contains(err.Error(), "--from-spec and --from-json cannot be used together") {
		t.Fatalf("Execute() error = %v, want --from-spec/--from-json conflict", err)
	}
}

func TestClusterCreateFromJSONDeprecatedAlias(t *testing.T) {
	var logBuf bytes.Buffer
	oldLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, nil)))
	t.Cleanup(func() { slog.SetDefault(oldLogger) })

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
	}))
	defer server.Close()

	path := writeSpecFile(t, "spec.json", `{"metadata":{"name":"from-file"},"spec":{"region":"local"}}`)
	cmd := clusterCmd(&kubehubcli.Config{Server: server.URL, Token: "test-token"})
	cmd.SetArgs([]string{"create", "--from-json", path})
	var output, errOutput bytes.Buffer
	cmd.SetOut(&output)
	cmd.SetErr(&errOutput)
	if err := cmd.Execute(); err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if got := output.String(); got != "Cluster from-file created successfully\n" {
		t.Errorf("output = %q", got)
	}
	if !strings.Contains(logBuf.String(), "deprecated") || !strings.Contains(logBuf.String(), "--from-spec") {
		t.Errorf("stderr log = %q, want deprecation warning naming --from-spec", logBuf.String())
	}

	// The deprecation warning must not pollute stdout in -o json mode.
	cmd = clusterCmd(&kubehubcli.Config{Server: server.URL, Token: "test-token"})
	cmd.SetArgs([]string{"create", "--from-json", path, "-o", "json"})
	output.Reset()
	cmd.SetOut(&output)
	cmd.SetErr(&errOutput)
	if err := cmd.Execute(); err != nil {
		t.Fatalf("Execute(-o json) error = %v", err)
	}
	if strings.Contains(output.String(), "deprecated") {
		t.Errorf("-o json stdout contains deprecation warning:\n%s", output.String())
	}
	var doc map[string]any
	if err := json.Unmarshal(output.Bytes(), &doc); err != nil {
		t.Fatalf("-o json stdout does not parse as JSON: %v\n%s", err, output.String())
	}
}

func TestJoinAndSetupBootstrapOnlyFlags(t *testing.T) {
	for name, cmd := range map[string]*cobra.Command{
		"node join": nodeJoinCmd(&kubehubcli.Config{}),
		"setup":     setupCmd(&kubehubcli.Config{}),
	} {
		if flag := cmd.Flags().Lookup("bootstrap-only"); flag == nil {
			t.Errorf("%s: --bootstrap-only flag missing", name)
		} else if flag.Value.String() != "false" {
			t.Errorf("%s: --bootstrap-only default = %q, want false", name, flag.Value.String())
		}
		if flag := cmd.Flags().Lookup("container-runtime-endpoint"); flag == nil {
			t.Errorf("%s: --container-runtime-endpoint flag missing", name)
		} else if flag.Value.String() != "" {
			t.Errorf("%s: --container-runtime-endpoint default = %q, want empty", name, flag.Value.String())
		}
	}
}

func TestClusterDeleteCmd(t *testing.T) {
	deleted := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/apis/v202611/clusters/demo":
			fmt.Fprint(w, `{"metadata":{"name":"demo","etag":"etag-9"},"spec":{"region":"local"},"status":{"state":"Ready","publicDns":"demo.example.com"}}`)
		case r.Method == http.MethodDelete && r.URL.Path == "/apis/v202611/clusters/demo":
			deleted = true
			if got := r.Header.Get("If-Match"); got != "etag-9" {
				t.Errorf("If-Match = %q, want etag-9", got)
			}
			if got := r.Header.Get("Authorization"); got != "Bearer test-token" {
				t.Errorf("Authorization = %q, want Bearer test-token", got)
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	cmd := clusterCmd(&kubehubcli.Config{Server: server.URL, Token: "test-token"})
	cmd.SetArgs([]string{"delete", "--cluster", "demo"})
	var output, errOutput bytes.Buffer
	cmd.SetOut(&output)
	cmd.SetErr(&errOutput)
	if err := cmd.Execute(); err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if !deleted {
		t.Error("DELETE was not called")
	}
	if got := output.String(); got != "" {
		t.Errorf("stdout = %q, want empty in text mode (logs go to stderr)", got)
	}
}

func TestClusterDeleteJSONOutput(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/apis/v202611/clusters/demo":
			fmt.Fprint(w, `{"metadata":{"name":"demo","etag":"etag-9"},"spec":{"region":"local"},"status":{"state":"Ready","publicDns":"demo.example.com"}}`)
		case r.Method == http.MethodDelete && r.URL.Path == "/apis/v202611/clusters/demo":
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	cmd := clusterCmd(&kubehubcli.Config{Server: server.URL, Token: "test-token"})
	cmd.SetArgs([]string{"delete", "--cluster", "demo", "-o", "json"})
	var output, errOutput bytes.Buffer
	cmd.SetOut(&output)
	cmd.SetErr(&errOutput)
	if err := cmd.Execute(); err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if strings.Contains(output.String(), "deleted") && strings.Contains(output.String(), "Cluster demo deleted") {
		t.Errorf("stdout contains human success line, want only the JSON document:\n%s", output.String())
	}
	name, publicDNS, _ := decodeClusterStdout(t, output.String())
	if name != "demo" || publicDNS != "demo.example.com" {
		t.Errorf("decoded cluster = %q/%q, want demo/demo.example.com", name, publicDNS)
	}
}

func TestClusterDeleteNotFound(t *testing.T) {
	deleteCalls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/apis/v202611/clusters/missing":
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `{"error":{"code":"NOT_FOUND","message":"cluster not found"}}`)
		case r.Method == http.MethodDelete:
			deleteCalls++
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	cmd := clusterCmd(&kubehubcli.Config{Server: server.URL, Token: "test-token"})
	cmd.SetArgs([]string{"delete", "--cluster", "missing"})
	var output, errOutput bytes.Buffer
	cmd.SetOut(&output)
	cmd.SetErr(&errOutput)
	err := cmd.Execute()
	if err == nil || !strings.Contains(err.Error(), `get cluster "missing"`) {
		t.Fatalf("Execute() error = %v, want get cluster error", err)
	}
	if deleteCalls != 0 {
		t.Errorf("DELETE calls = %d, want 0 when GET fails", deleteCalls)
	}
	if got := output.String(); got != "" {
		t.Errorf("stdout = %q, want empty on error", got)
	}
}

const testClusterCAPEM = "-----BEGIN CERTIFICATE-----\nMIIBdummytestcertificatecontent==\n-----END CERTIFICATE-----\n"

func clusterCAServer(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/apis/v202611/clusters/demo/downloadca" {
			t.Errorf("request = %s %s, want POST /apis/v202611/clusters/demo/downloadca", r.Method, r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer test-token" {
			t.Errorf("Authorization = %q, want Bearer test-token", got)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"caCert": base64.StdEncoding.EncodeToString([]byte(testClusterCAPEM)),
		})
	}))
}

func TestClusterDownloadCAOutputsPEMToStdout(t *testing.T) {
	server := clusterCAServer(t)
	defer server.Close()

	cmd := clusterCmd(&kubehubcli.Config{Server: server.URL, Token: "test-token"})
	cmd.SetArgs([]string{"download-ca", "--cluster", "demo"})
	var output, errOutput bytes.Buffer
	cmd.SetOut(&output)
	cmd.SetErr(&errOutput)
	if err := cmd.Execute(); err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if got := output.String(); got != testClusterCAPEM {
		t.Errorf("stdout = %q, want PEM certificate", got)
	}
}

func TestClusterDownloadCAJSONOutput(t *testing.T) {
	server := clusterCAServer(t)
	defer server.Close()

	cmd := clusterCmd(&kubehubcli.Config{Server: server.URL, Token: "test-token"})
	cmd.SetArgs([]string{"download-ca", "--cluster", "demo", "-o", "json"})
	var output, errOutput bytes.Buffer
	cmd.SetOut(&output)
	cmd.SetErr(&errOutput)
	if err := cmd.Execute(); err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	var doc map[string]any
	if err := json.Unmarshal(output.Bytes(), &doc); err != nil {
		t.Fatalf("stdout does not parse as JSON: %v\n%s", err, output.String())
	}
	want := base64.StdEncoding.EncodeToString([]byte(testClusterCAPEM))
	if doc["caCert"] != want {
		t.Errorf("caCert = %v, want %q", doc["caCert"], want)
	}
}

func TestClusterDownloadCAOutFile(t *testing.T) {
	server := clusterCAServer(t)
	defer server.Close()

	outPath := filepath.Join(t.TempDir(), "nested", "ca.crt")
	cmd := clusterCmd(&kubehubcli.Config{Server: server.URL, Token: "test-token"})
	cmd.SetArgs([]string{"download-ca", "--cluster", "demo", "--out", outPath})
	var output, errOutput bytes.Buffer
	cmd.SetOut(&output)
	cmd.SetErr(&errOutput)
	if err := cmd.Execute(); err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if got := output.String(); got != "" {
		t.Errorf("stdout = %q, want empty when --out is set", got)
	}
	data, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatalf("read --out file: %v", err)
	}
	if string(data) != testClusterCAPEM {
		t.Errorf("file content = %q, want PEM certificate", string(data))
	}
}

func TestClusterDownloadCANotFound(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprint(w, `{"error":{"code":"NOT_FOUND","message":"cluster not found"}}`)
	}))
	defer server.Close()

	cmd := clusterCmd(&kubehubcli.Config{Server: server.URL, Token: "test-token"})
	cmd.SetArgs([]string{"download-ca", "--cluster", "missing"})
	var output, errOutput bytes.Buffer
	cmd.SetOut(&output)
	cmd.SetErr(&errOutput)
	err := cmd.Execute()
	if err == nil || !strings.Contains(err.Error(), `download cluster CA "missing"`) {
		t.Fatalf("Execute() error = %v, want download cluster CA error", err)
	}
	if got := output.String(); got != "" {
		t.Errorf("stdout = %q, want empty on error", got)
	}
}

func TestJoinAndSetupSmolvmFlag(t *testing.T) {
	for name, cmd := range map[string]*cobra.Command{
		"node join": nodeJoinCmd(&kubehubcli.Config{}),
		"setup":     setupCmd(&kubehubcli.Config{}),
	} {
		if flag := cmd.Flags().Lookup("install-smolvm"); flag == nil {
			t.Errorf("%s: --install-smolvm flag missing", name)
		} else if flag.Value.String() != "false" {
			t.Errorf("%s: --install-smolvm default = %q, want false (opt-in)", name, flag.Value.String())
		}
	}
}
