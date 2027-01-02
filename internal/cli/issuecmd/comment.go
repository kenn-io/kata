package issuecmd

import (
	"bytes"
	"encoding/json/jsontext"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"go.kenn.io/kata/internal/cli"
	kataclient "go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"
)

// NewCommentCmd builds the `kata comment` command.
func NewCommentCmd() *cobra.Command {
	var src cli.BodySources
	var reply, confirm, refute, supersede, idempotencyKey string
	var force bool
	var unsupportedRelationships commentRelationshipFlags
	cmd := &cobra.Command{
		Use:   "comment <issue-ref>",
		Short: "append a comment to an issue",
		Long: `Append a comment. Body comes from -m/--body, --body-file, or --body-stdin.
KATA_TEAMMATE (or --teammate) records which teammate wrote it.

Comment only with findings a later reader needs; keep live status in
work.attention_msg. Correct your own comment with kata comment edit. An open,
unmerged PR is unfinished: leave the issue open, update work.attention and
work.attention_msg, and add the needs-review label.`,
		Example: `  kata comment abc4 --body-stdin --agent <<-'EOF'
	Safari 18 fires the callback twice; ` + "`retry()`" + ` runs on both.
	EOF

  kata comment abc4 --body-file notes.md --agent`,
		Args: cobra.ExactArgs(1),
	}
	cmd.Flags().StringVar(&reply, "reply", "", "reply to a comment reference")
	cmd.Flags().StringVar(&confirm, "confirm", "", "verify or reproduce a comment with at least 40 characters of evidence")
	cmd.Flags().StringVar(&refute, "refute", "", "refute a comment with at least 40 characters of evidence")
	cmd.Flags().StringVar(&supersede, "supersede", "", "supersede a comment reference")
	cmd.MarkFlagsMutuallyExclusive("reply", "confirm", "refute", "supersede")
	cmd.Flags().BoolVar(&force, "force", false, "allow another reply of the same kind by this author and teammate")
	cmd.Flags().StringVarP(&src.Body, "body", "m", "", "comment body")
	cmd.Flags().StringVar(&src.File, "body-file", "", "read body from file")
	cmd.Flags().BoolVar(&src.Stdin, "body-stdin", false, "read body from stdin")
	cmd.Flags().StringVar(&idempotencyKey, "idempotency-key", "", "send Idempotency-Key header for safe retry")
	cmd.Flags().SetNormalizeFunc(normalizeCommentMessageFlag)
	cmd.Flags().StringVar(&unsupportedRelationships.Parent, "parent", "", "unsupported on comment; use edit")
	cmd.Flags().StringVar(&unsupportedRelationships.Blocks, "blocks", "", "unsupported on comment; use edit")
	cmd.Flags().StringVar(&unsupportedRelationships.BlockedBy, "blocked-by", "", "unsupported on comment; use edit")
	cmd.Flags().StringVar(&unsupportedRelationships.Related, "related", "", "unsupported on comment; use edit")
	_ = cmd.Flags().MarkHidden("parent")
	_ = cmd.Flags().MarkHidden("blocks")
	_ = cmd.Flags().MarkHidden("blocked-by")
	_ = cmd.Flags().MarkHidden("related")

	// RunE is set after flag registration so we can reference cmd.Flags().Changed.
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		if err := unsupportedRelationships.err(cmd, args[0]); err != nil {
			return err
		}
		replyTo, kind := "", ""
		for _, link := range []struct{ ref, kind string }{{reply, "reply"}, {confirm, "confirm"}, {refute, "refute"}, {supersede, "supersede"}} {
			if cmd.Flags().Changed(link.kind) {
				if strings.TrimSpace(link.ref) == "" {
					return fmt.Errorf("--%s requires a comment reference", link.kind)
				}
				replyTo, kind = link.ref, link.kind
			}
		}
		if replyTo != "" || force {
			a, err := cli.DialDaemon(cmd.Context())
			if err != nil {
				return err
			}
			if err := cli.RequireDaemonAPIVersion(a.Ctx, a.Client, a.BaseURL, cli.APIVersionCommentLinks, "typed comment replies"); err != nil {
				return err
			}
		}
		src.BodySet = cmd.Flags().Changed("body")
		src.FileSet = cmd.Flags().Changed("body-file")

		body, err := resolveCommentBody(cmd, src)
		if err != nil {
			return err
		}
		handle, err := cli.ResolveTeammate(cmd)
		if err != nil {
			return err
		}
		if err := cli.PreflightCommentTeammate(cmd, handle); err != nil {
			return err
		}
		project, issue, err := cli.PrepareIssueMutation(cmd, args[0], false)
		if err != nil {
			return err
		}
		actor, _ := cli.ResolveActor(project.API.Ctx, cli.Flags.As, nil)
		payload := &generated.CreateCommentBody{Actor: &actor, Body: body}
		if replyTo != "" {
			payload.ReplyTo = &replyTo
			replyKind := generated.CommentRequestBodyKind(kind)
			payload.Kind = &replyKind
		}
		if force {
			payload.Force = &force
		}
		if handle != "" {
			payload.Teammate = &handle
		}
		apiClient, err := project.GeneratedClient()
		if err != nil {
			return err
		}
		options := &generated.CreateCommentRequestOptions{PathParams: &generated.CreateCommentPath{ProjectID: project.Selector, Ref: issue.RefForAPI}, Body: payload}
		if idempotencyKey != "" {
			options.Header = &generated.CreateCommentHeaders{IdempotencyKey: &idempotencyKey}
		}
		var created *generated.CreateCommentResp
		bs, err := project.Send(func() (*http.Response, []byte, error) {
			response, callErr := apiClient.CreateCommentWithResponse(project.API.Ctx, options)
			created = response
			if response == nil {
				return nil, nil, callErr
			}
			return response.HTTPResponse, response.Body, callErr
		})
		if err != nil {
			return err
		}
		switch cli.CurrentOutputMode() {
		case cli.OutputJSON:
			var buf bytes.Buffer
			if err := cli.EmitJSON(&buf, jsontext.Value(bs)); err != nil {
				return err
			}
			_, err := fmt.Fprint(cmd.OutOrStdout(), buf.String())
			return err
		case cli.OutputAgent:
			return cli.PrintAgentMutation(cmd, "comment", bs, project.Name, func(w io.Writer, m cli.AgentIssueMutation) error {
				return cli.WriteAgentField(w, "Comment", commentMutationDescription(m.Changed))
			})
		}
		if !cli.Flags.Quiet {
			if created == nil || created.JSON200 == nil {
				return fmt.Errorf("comment response missing success body")
			}
			description := "existing comment reused"
			if created.JSON200.Changed {
				description = "comment appended"
			}
			_, err = fmt.Fprintln(cmd.OutOrStdout(), description)
			return err
		}
		return nil
	}
	cmd.AddCommand(newCommentEditCmd())
	return cmd
}

func commentMutationDescription(changed bool) string {
	if changed {
		return "appended"
	}
	return "existing comment reused"
}

func newCommentEditCmd() *cobra.Command {
	var src cli.BodySources
	cmd := &cobra.Command{
		Use:   "edit <issue-ref> <comment-uid>",
		Short: "edit a comment body",
		Long:  `Replace the body of one comment. Find its comment UID with kata show; use -m/--body, --body-file, or --body-stdin.`,
		Example: `  kata comment edit abc4 <comment-uid> --body-stdin --agent <<-'EOF'
	Corrected repro steps: run ` + "`make test`" + ` twice.
	EOF`,
		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			src.BodySet = cmd.Flags().Changed("body")
			src.FileSet = cmd.Flags().Changed("body-file")
			body, err := resolveCommentBody(cmd, src)
			if err != nil {
				return err
			}
			commentRef := strings.TrimSpace(args[1])
			if commentRef == "" {
				return &cli.Error{Message: "comment uid is required", Kind: cli.KindValidation, ExitCode: cli.ExitValidation}
			}
			ctx, baseURL, pid, issue, err := cli.ResolveIssueRefForWrite(cmd, args[0], false)
			if err != nil {
				return err
			}
			actor, _ := cli.ResolveActor(ctx, cli.Flags.As, nil)
			client, err := cli.HTTPClientFor(ctx, baseURL)
			if err != nil {
				return err
			}
			apiClient, err := kataclient.NewWithHTTPClient(baseURL, client)
			if err != nil {
				return err
			}
			response, callErr := apiClient.EditCommentWithResponse(ctx, &generated.EditCommentRequestOptions{
				PathParams: &generated.EditCommentPath{ProjectID: pid, Ref: issue.RefForAPI, CommentRef: commentRef},
				Body:       &generated.EditCommentBody{Actor: actor, Body: body},
			})
			if err := cli.ExternalCLITransportError(response, callErr); err != nil {
				return err
			}
			if err := cli.ExternalCLIResponseError(response.StatusCode, response.Body, callErr); err != nil {
				return err
			}
			bs := response.Body
			switch cli.CurrentOutputMode() {
			case cli.OutputJSON:
				var buf bytes.Buffer
				if err := cli.EmitJSON(&buf, jsontext.Value(bs)); err != nil {
					return err
				}
				_, err := fmt.Fprint(cmd.OutOrStdout(), buf.String())
				return err
			case cli.OutputAgent:
				return cli.PrintAgentMutation(cmd, "comment", bs, issue.ProjectName, func(w io.Writer, _ cli.AgentIssueMutation) error {
					return cli.WriteAgentField(w, "Comment", "edited")
				})
			}
			if !cli.Flags.Quiet {
				_, err = fmt.Fprintln(cmd.OutOrStdout(), "comment edited")
				return err
			}
			return nil
		},
	}
	cmd.Flags().StringVarP(&src.Body, "body", "m", "", "comment body")
	cmd.Flags().StringVar(&src.File, "body-file", "", "read body from file")
	cmd.Flags().BoolVar(&src.Stdin, "body-stdin", false, "read body from stdin")
	cmd.Flags().SetNormalizeFunc(normalizeCommentMessageFlag)
	return cmd
}

// normalizeCommentMessageFlag makes --message an alias of --body, so the flag
// `kata close` uses for its text also works on comment commands. Normalizing
// instead of registering a second flag keeps Changed("body") and last-wins
// semantics identical for both spellings.
func normalizeCommentMessageFlag(_ *pflag.FlagSet, name string) pflag.NormalizedName {
	if name == "message" {
		return "body"
	}
	return pflag.NormalizedName(name)
}

func resolveCommentBody(cmd *cobra.Command, src cli.BodySources) (string, error) {
	body, err := cli.ResolveBody(src, cmd.InOrStdin())
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(body) == "" {
		return "", &cli.Error{Message: "comment body is required (--body, --body-file, --body-stdin)", Kind: cli.KindValidation, ExitCode: cli.ExitValidation}
	}
	return body, nil
}

type commentRelationshipFlags struct {
	Parent    string
	Blocks    string
	BlockedBy string
	Related   string
}

func (f commentRelationshipFlags) err(cmd *cobra.Command, issueRef string) error {
	for _, rel := range []struct {
		flag  string
		value string
	}{
		{flag: "parent", value: f.Parent},
		{flag: "blocks", value: f.Blocks},
		{flag: "blocked-by", value: f.BlockedBy},
		{flag: "related", value: f.Related},
	} {
		if !cmd.Flags().Changed(rel.flag) {
			continue
		}
		target := rel.value
		if strings.TrimSpace(target) == "" {
			target = "<target-ref>"
		}
		return &cli.Error{
			Message: fmt.Sprintf(
				"kata comment does not support --%s; use `kata edit %s --%s %s --comment \"...\"`",
				rel.flag, issueRef, rel.flag, target,
			),
			Kind:     cli.KindUsage,
			ExitCode: cli.ExitUsage,
		}
	}
	return nil
}
