package mcpserver

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strconv"
	"strings"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/notification"
	"go.kenn.io/kata/internal/teammate/selection"
	"go.kenn.io/kata/pkg/client/generated"
)

// NotifyInput sends or clears a replaceable inbox signal, not work.attention.
type NotifyInput struct {
	TranscriptOverrideInput
	Ref       string  `json:"ref"`
	To        string  `json:"to,omitempty" jsonschema:"Exact recipient actor or actor/teammate; required except for broadcast"`
	Message   *string `json:"message,omitempty" jsonschema:"Nonblank request text, at most 1024 UTF-8 bytes; omit when clearing"`
	IfFrom    *string `json:"if_from,omitempty" jsonschema:"With clear, remove only if the stored from actor matches"`
	NoReplace bool    `json:"no_replace,omitzero" jsonschema:"On a direct send, fail if a request is already held"`
	Clear     bool    `json:"clear,omitzero" jsonschema:"Remove the exact recipient's request after handling it"`
	Re        string  `json:"re,omitempty" jsonschema:"Comment handle or UID to answer; resolved by the daemon"`
	Broadcast bool    `json:"broadcast,omitzero" jsonschema:"Use the daemon's bounded participant audience instead of to; retries are rate limited"`
	Teammates bool    `json:"teammates,omitzero" jsonschema:"Include participant teammate inboxes in a broadcast"`
	Teammate  *string `json:"teammate,omitempty" jsonschema:"Sender teammate; empty suppresses the startup default"`
}

func (in NotifyInput) teammateOverride() *string { return in.Teammate }

// NotifyOutput retains native mutation evidence and the resolved audience.
type NotifyOutput struct {
	MutationOutput
	Recipients []string `json:"recipients"`
}

func (h toolHandlers) notify(ctx context.Context, _ *sdkmcp.CallToolRequest, input NotifyInput) (*sdkmcp.CallToolResult, NotifyOutput, error) {
	if input.Clear && (input.Broadcast || input.Teammates) {
		return nil, NotifyOutput{}, errors.New("clear cannot be combined with broadcast or teammates")
	}
	if input.IfFrom != nil && (!input.Clear || strings.TrimSpace(*input.IfFrom) == "") {
		return nil, NotifyOutput{}, errors.New("if_from requires clear and a nonblank actor")
	}
	if input.NoReplace && (input.Clear || input.Broadcast) {
		return nil, NotifyOutput{}, errors.New("no_replace cannot be combined with clear or broadcast")
	}
	to := input.To
	if input.Clear {
		var err error
		to, err = notification.NormalizeRecipient(to)
		if err != nil {
			return nil, NotifyOutput{}, err
		}
	}
	// Request attribution was already placed on ctx by addContributionTool;
	// sends also keep it as the request's sender metadata.
	handle := h.options.Teammate
	if input.Teammate != nil {
		handle = *input.Teammate
	}
	message := ""
	if input.Message != nil {
		message = *input.Message
	}
	project, ref, err := h.options.Scope.IssueTarget(ctx, h.options.Client, input.Ref, true)
	if err != nil {
		return nil, NotifyOutput{}, err
	}
	ctx = selection.WithTranscriptProject(ctx, project.Name)
	if input.Clear {
		if input.IfFrom != nil {
			return h.clearNotificationIfFrom(ctx, project, ref, to, *input.IfFrom)
		}
		result, mutation, err := h.patchMetadata(ctx, project, ref, map[string]any{notification.MetadataKey(to): nil}, nil)
		return result, NotifyOutput{MutationOutput: mutation, Recipients: []string{to}}, err
	}
	var replace *bool
	if input.NoReplace {
		if err := h.requireDaemonAPI(ctx, api.NotifyGuardsAPIVersion, "no_replace"); err != nil {
			return nil, NotifyOutput{}, err
		}
		value := false
		replace = &value
	}
	// The typed route resolves comment references and the effective actor inside
	// the writing daemon. Never construct a caller-supplied from/kind payload.
	response, err := h.options.Client.NotifyIssue(ctx, &generated.NotifyIssueRequestOptions{
		PathParams: &generated.NotifyIssuePath{ProjectID: strconv.FormatInt(project.ID, 10), Ref: ref},
		Body: &generated.NotifyIssueBody{
			Actor: &h.options.Actor, To: &to, Message: message,
			Re: &input.Re, Teammate: &handle, Replace: replace,
			Broadcast: optionalTrue(input.Broadcast), Teammates: optionalTrue(input.Teammates),
		},
	})
	if err != nil {
		if envelope, ok := errors.AsType[generated.ErrorEnvelope](err); ok && envelope.ErrorData.Code == "notification_held" {
			from, fromOK := envelope.ErrorData.Data["from"].(string)
			message, messageOK := envelope.ErrorData.Data["message"].(string)
			if fromOK && messageOK {
				return nil, NotifyOutput{}, fmt.Errorf("%w: from %q: %q", err, from, message)
			}
		}
		return nil, NotifyOutput{}, err
	}
	result, mutation, err := h.mutationResult(ctx, project, response.Issue, response.Changed, nil, response.Event)
	return result, NotifyOutput{MutationOutput: mutation, Recipients: response.Recipients}, err
}

// clearNotificationIfFrom returns the usual mutation summary for a guarded clear.
func (h toolHandlers) clearNotificationIfFrom(ctx context.Context, project ProjectIdentity, ref, to, from string) (*sdkmcp.CallToolResult, NotifyOutput, error) {
	response, body, err := notification.ClearIfFrom(ctx, h.options.Client, project.ID, ref, h.options.Actor, to, from)
	if err != nil {
		return nil, NotifyOutput{}, err
	}
	if response == nil {
		var shown generated.ShowIssueResponse
		if err := json.Unmarshal(body, &shown); err != nil {
			return nil, NotifyOutput{}, err
		}
		result, mutation, err := h.mutationResult(ctx, project, issueFromShow(shown.Issue), false, nil, nil)
		return result, NotifyOutput{MutationOutput: mutation, Recipients: []string{to}}, err
	}
	result, mutation, err := h.mutationResult(ctx, project, response.Issue, response.Changed, nil, response.Event)
	return result, NotifyOutput{MutationOutput: mutation, Recipients: []string{to}}, err
}
