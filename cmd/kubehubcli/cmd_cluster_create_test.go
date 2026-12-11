package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/kubehub-io/kubehubcli/pkg/kubehubcli"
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
