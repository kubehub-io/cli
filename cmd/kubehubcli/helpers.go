package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strings"

	v202611 "github.com/kubehub-io/kubehubcli/pkg/clientlib/v202611"
	"github.com/kubehub-io/kubehubcli/pkg/kubehubcli"
	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"
)

func withBearerToken(token string) v202611.RequestEditorFn {
	return func(ctx context.Context, req *http.Request) error {
		if verbose {
			slog.Info("API request", "method", req.Method, "url", req.URL.String())
		}
		req.Header.Set("Authorization", "Bearer "+token)
		return nil
	}
}

func getAuthenticatedClient(ctx context.Context, cfg *kubehubcli.Config) (*v202611.Client, string, error) {
	token := cfg.Token
	if token == "" {
		auth := kubehubcli.NewAuthenticator(cfg.Issuer, cfg.ClientID).WithVerbose(verbose).WithDeviceMode(deviceMode)
		var err error
		token, err = auth.Authenticate(ctx)
		if err != nil {
			return nil, "", fmt.Errorf("authentication: %w", err)
		}
	}

	client, err := v202611.NewClient(cfg.Server)
	if err != nil {
		return nil, "", fmt.Errorf("create client: %w", err)
	}

	return client, token, nil
}

// outputFormat is the global -o/--output value (text|json|yaml), bound to a
// persistent flag on the root command and on each top-level command
// constructor (see addOutputFlag), following the verbose/token pattern.
var outputFormat string

const outputFlagHelp = "Output format (text|json|yaml); json/yaml emits only the result document to stdout and logs to stderr, e.g. 'kubehubcli cluster info -o json | jq -r .status.publicDns'"

// addOutputFlag registers the global -o/--output persistent flag on cmd,
// bound to outputFormat. Registering it on the root makes -o available to
// every command; registering it on group/leaf constructors keeps commands
// usable when constructed directly (as in tests) and resets the value to
// the text default on each construction.
func addOutputFlag(cmd *cobra.Command) {
	if cmd.PersistentFlags().Lookup("output") != nil {
		return
	}
	cmd.PersistentFlags().StringVarP(&outputFormat, "output", "o", "text", outputFlagHelp)
}

func validateOutputFormat(output string) error {
	switch output {
	case "text", "json", "yaml":
		return nil
	default:
		return fmt.Errorf("invalid --output %q: must be text, json, or yaml", output)
	}
}

// validatedOutputFormat returns the global -o value (default text) and
// validates it for direct-constructed commands that bypass the root
// PersistentPreRunE check.
func validatedOutputFormat() (string, error) {
	output := outputFormat
	if output == "" {
		output = "text"
	}
	if err := validateOutputFormat(output); err != nil {
		return "", err
	}
	return output, nil
}

func outputIsStructured(output string) bool {
	return output == "json" || output == "yaml"
}

// renderDocument writes value as the command result document in json/yaml
// mode. YAML is routed through JSON so keys keep their JSON (API wire)
// names, e.g. publicDns rather than the Go-field-derived publicdns.
// In text mode it writes nothing; callers keep their text output.
func renderDocument(cmd *cobra.Command, value any, output string) error {
	switch output {
	case "text":
		return nil
	case "json":
		data, err := json.MarshalIndent(value, "", "  ")
		if err != nil {
			return fmt.Errorf("format output as json: %w", err)
		}
		_, err = fmt.Fprintln(cmd.OutOrStdout(), string(data))
		return err
	case "yaml":
		data, err := json.Marshal(value)
		if err != nil {
			return fmt.Errorf("format output as yaml: %w", err)
		}
		var document any
		if err := json.Unmarshal(data, &document); err != nil {
			return fmt.Errorf("format output as yaml: %w", err)
		}
		data, err = yaml.Marshal(document)
		if err != nil {
			return fmt.Errorf("format output as yaml: %w", err)
		}
		_, err = cmd.OutOrStdout().Write(data)
		return err
	default:
		return fmt.Errorf("invalid --output %q: must be text, json, or yaml", output)
	}
}

func errorExit(format string, args ...any) {
	slog.Error(fmt.Sprintf(format, args...))
	os.Exit(1)
}

func getMapFlag(cmd *cobra.Command, name string) map[string]string {
	vals, _ := cmd.Flags().GetStringArray(name)
	m := make(map[string]string, len(vals))
	for _, v := range vals {
		if strings.HasPrefix(v, "-") && !strings.Contains(v, "=") {
			m[v] = ""
			continue
		}
		parts := strings.SplitN(v, "=", 2)
		if len(parts) == 2 {
			m[parts[0]] = parts[1]
		}
	}
	return m
}
