package commands

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"uuid"

	"github.com/spf13/cobra"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/metadata"
	kataclient "go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"
)

func newAttachmentLinkCmd() *cobra.Command {
	var version string
	var reuseExisting bool
	cmd := &cobra.Command{Use: "link <issue> <node-id|/path>", Short: "link an existing Docbank file version", Args: cobra.ExactArgs(2), RunE: func(cmd *cobra.Command, args []string) error {
		input, err := parseDocbankSelector(args[1])
		if err != nil {
			return err
		}
		if cmd.Flags().Changed("version") {
			id, err := uuid.Parse(version)
			if err != nil {
				return cli.ExternalCLIValidation("version must be a UUID")
			}
			input.VersionID = &id
		}
		ctx, base, pid, ref, err := cli.ResolveIssueRefForWrite(cmd, args[0], false)
		if err != nil {
			return err
		}
		hc, err := cli.LongRunningClientFor(ctx, base)
		if err != nil {
			return err
		}
		versionFloor, feature := cli.APIVersionDocbankAttachmentLink, "Docbank attachment linking"
		if reuseExisting {
			versionFloor, feature = apiVersionDocbankLinkReuse, "Docbank attachment reuse"
			input.ReuseExisting = &reuseExisting
		}
		if err := cli.RequireDaemonAPIVersion(ctx, hc, base, versionFloor, feature); err != nil {
			return err
		}
		actor, _ := cli.ResolveActor(ctx, cli.Flags.As, nil)
		input.Actor = &actor
		out, err := linkAttachmentCLI(ctx, hc, base, pid, ref.RefForAPI, input)
		if err != nil {
			return err
		}
		if cli.CurrentOutputMode() == cli.OutputJSON {
			return cli.EmitJSON(cmd.OutOrStdout(), out)
		}
		if cli.CurrentOutputMode() == cli.OutputAgent {
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "OK docbank-attachments-link attachment_id=%s name=%s media_type=%s size=%d\n", cli.AgentValue(out.AttachmentID), cli.AgentValue(out.Attachment.Name), cli.AgentValue(out.Attachment.MediaType), out.Attachment.Size)
			return err
		}
		return printAttachmentsCLI(cmd, map[string]metadata.Attachment{out.AttachmentID: {Name: out.Attachment.Name, MediaType: out.Attachment.MediaType, Size: out.Attachment.Size}})
	}}
	cmd.Flags().BoolVar(&reuseExisting, "reuse-existing", false, "reuse an existing reference to the selected version")
	cmd.Flags().StringVar(&version, "version", "", "immutable content-version UUID (defaults to current version)")
	return cmd
}

func linkAttachmentCLI(ctx context.Context, hc *http.Client, base string, pid int64, ref string, input generated.LinkAttachmentBody) (*generated.LinkAttachmentResponse, error) {
	apiClient, err := kataclient.NewWithHTTPClient(base, hc)
	if err != nil {
		return nil, err
	}
	response, callErr := apiClient.LinkAttachmentWithResponse(ctx, &generated.LinkAttachmentRequestOptions{
		PathParams: &generated.LinkAttachmentPath{ProjectID: pid, Ref: ref},
		Body:       &input,
	})
	if response == nil {
		return nil, cli.ExternalCLITransportError(response, callErr)
	}
	if err := cli.ExternalCLIResponseError(response.StatusCode, response.Body, callErr); err != nil {
		return nil, err
	}
	if response.JSON200 == nil {
		return nil, fmt.Errorf("link attachment: empty response")
	}
	return response.JSON200, nil
}

func parseDocbankSelector(file string) (generated.LinkAttachmentBody, error) {
	var input generated.LinkAttachmentBody
	if strings.HasPrefix(file, "/") {
		input.Path = new(file)
	} else {
		id, err := strconv.ParseInt(file, 10, 64)
		if err != nil || id <= 0 {
			return input, cli.ExternalCLIValidation("Docbank file must be a positive node ID or an absolute path")
		}
		input.NodeID = new(id)
	}
	return input, nil
}
