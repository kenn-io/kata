package main

import (
	"encoding/json/jsontext"
	"fmt"

	"github.com/spf13/cobra"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/textsafe"
	kataclient "go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"
)

func newEvidenceCmd() *cobra.Command {
	var event string
	var index int64
	var content, historical bool
	cmd := &cobra.Command{
		Use:   "evidence <issue-ref>",
		Short: "retrieve or verify a retained file evidence reference",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx, base, pid, issue, err := resolveIssueRefForCommand(cmd, args[0])
			if err != nil {
				return err
			}
			httpClient, err := fileEvidenceClientFor(ctx, base)
			if err != nil {
				return err
			}
			minimum, feature := apiVersionFileEvidence, "file evidence"
			if historical {
				minimum, feature = api.FileEvidenceCaptureVersion, "historical file evidence"
			}
			if err := requireDaemonAPIVersion(ctx, httpClient, base, minimum, feature); err != nil {
				return err
			}
			client, err := kataclient.NewWithHTTPClient(base, httpClient)
			if err != nil {
				return err
			}
			query := &generated.ReadFileEvidenceQuery{
				Index:   &index,
				Content: &content,
			}
			if historical {
				query.Historical = &historical
			}
			if event != "" {
				query.EventUID = &event
			}
			response, callErr := client.ReadFileEvidenceWithResponse(ctx, &generated.ReadFileEvidenceRequestOptions{
				PathParams: &generated.ReadFileEvidencePath{ProjectID: pid, Ref: issue.RefForAPI},
				Query:      query,
			})
			if err := externalCLITransportError(response, callErr); err != nil {
				return err
			}
			if err := externalCLIResponseError(response.StatusCode, response.Body, callErr); err != nil {
				return err
			}
			if currentOutputMode() != outputHuman {
				return emitJSON(cmd.OutOrStdout(), jsontext.Value(response.Body))
			}
			r := response.JSON200
			if r == nil {
				return fmt.Errorf("file evidence response missing")
			}
			if _, err := fmt.Fprintf(cmd.OutOrStdout(), "%s %s:%s (event %s, file %d)\n",
				textsafe.Line(r.Status), textsafe.Line(r.Reference.Source), textsafe.Line(r.Reference.Path), r.EventUID, r.Index); err != nil {
				return err
			}
			if r.Reference.Origin != nil {
				if _, err := fmt.Fprintln(cmd.OutOrStdout(), "Origin:", textsafe.Line(*r.Reference.Origin)); err != nil {
					return err
				}
			}
			if r.Reference.Sha256 != nil {
				if _, err := fmt.Fprintln(cmd.OutOrStdout(), "SHA256:", *r.Reference.Sha256); err != nil {
					return err
				}
			}
			if content && r.Content != nil {
				if _, err := fmt.Fprintln(cmd.OutOrStdout(), "Content (base64):", *r.Content); err != nil {
					return err
				}
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&event, "event", "", "retained close event UID; default effective current close")
	cmd.Flags().Int64Var(&index, "index", 0, "zero-based index among file evidence entries")
	cmd.Flags().BoolVar(&historical, "historical", false, "request retained bytes matching the recorded SHA-256 from the source")
	cmd.Flags().BoolVar(&content, "content", false, "include complete bytes encoded as base64")
	return cmd
}
