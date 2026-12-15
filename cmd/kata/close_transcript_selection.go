package main

import (
	"context"
	"fmt"
	"net/http"

	"github.com/spf13/cobra"
	"go.kenn.io/kata/internal/client"
	"go.kenn.io/kata/pkg/client/generated"
)

func attachCloseTranscript(
	ctx context.Context, cmd *cobra.Command, httpClient *http.Client, baseURL string,
	body *generated.CloseIssueBody, candidate client.CloseTranscript, keyed bool,
) error {
	if candidate.Session == nil {
		return nil
	}
	health, err := readDaemonAPIHealth(ctx, httpClient, baseURL)
	if err != nil {
		return err
	}
	required := candidate.Attach(body, keyed, func(required string) bool {
		compatible, valid := apiVersionAtLeast(health.APISchemaVersion, required)
		return valid && compatible
	})
	if required != "" {
		message := daemonAPITooOldMessage("close transcript", required, health.APISchemaVersion)
		_, _ = fmt.Fprintln(cmd.ErrOrStderr(), "close: transcript: "+message+"; skipping attachment")
	}
	return nil
}
