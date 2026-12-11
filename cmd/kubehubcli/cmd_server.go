package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"

	v202611 "github.com/kubehub-io/kubehubcli/pkg/clientlib/v202611"
	"github.com/kubehub-io/kubehubcli/pkg/kubehubcli"
	"github.com/spf13/cobra"
)

func serverInfoCmd(cfg *kubehubcli.Config) *cobra.Command {
	cmd := &cobra.Command{
		Use:          "server-info",
		Short:        "Show server metadata, including available regions",
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			output, err := validatedOutputFormat()
			if err != nil {
				return err
			}
			ctx := context.Background()
			client, token, err := getAuthenticatedClient(ctx, cfg)
			if err != nil {
				return fmt.Errorf("authenticate: %w", err)
			}

			resp, err := client.GetMetadata(ctx, withBearerToken(token))
			if err != nil {
				return fmt.Errorf("get server metadata: %w", err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				return fmt.Errorf("get server metadata: %s", v202611.ParseErrorResponse(resp))
			}

			var metadata v202611.MetadataResponse
			if err := json.NewDecoder(resp.Body).Decode(&metadata); err != nil {
				return fmt.Errorf("decode server metadata: %w", err)
			}
			// Text mode has always printed indented JSON for server-info;
			// keep that, and render YAML only when explicitly requested.
			renderFormat := output
			if renderFormat == "text" {
				renderFormat = "json"
			}
			return renderDocument(cmd, metadata, renderFormat)
		},
	}
	addOutputFlag(cmd)
	return cmd
}
