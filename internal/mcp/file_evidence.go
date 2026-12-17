package mcpserver

import (
	"context"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/pkg/client/generated"
)

// FileEvidenceInput selects a retained issue-scoped file reference.
type FileEvidenceInput struct {
	Ref        string `json:"ref" jsonschema:"Issue reference"`
	EventUID   string `json:"event_uid,omitempty" jsonschema:"Close event UID; default effective current close"`
	Index      int64  `json:"index,omitempty" jsonschema:"Zero-based file-only evidence index"`
	Historical bool   `json:"historical,omitempty" jsonschema:"Request source history matching the recorded SHA-256"`
	Content    bool   `json:"content,omitempty" jsonschema:"Include complete base64 bytes"`
}

func (h toolHandlers) fileEvidence(ctx context.Context, _ *sdkmcp.CallToolRequest, in FileEvidenceInput) (*sdkmcp.CallToolResult, generated.FileEvidenceBody, error) {
	h = h.withLongRunningClient()
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if in.Historical {
		if err := h.requireDaemonAPI(ctx, api.FileEvidenceCaptureVersion, "historical file evidence"); err != nil {
			return nil, generated.FileEvidenceBody{}, err
		}
	}
	project, ref, err := h.options.Scope.IssueTarget(ctx, h.options.Client, in.Ref, false)
	if err != nil {
		return nil, generated.FileEvidenceBody{}, err
	}
	shown, err := h.options.Client.ShowIssue(ctx, &generated.ShowIssueRequestOptions{
		PathParams: &generated.ShowIssuePath{ProjectID: project.ID, Ref: ref},
	})
	if err != nil {
		return nil, generated.FileEvidenceBody{}, err
	}
	project, err = h.currentIssueProject(ctx, project, issueFromShow(shown.Issue))
	if err != nil {
		return nil, generated.FileEvidenceBody{}, err
	}
	result, err := h.options.Client.ReadFileEvidence(ctx, &generated.ReadFileEvidenceRequestOptions{
		PathParams: &generated.ReadFileEvidencePath{ProjectID: project.ID, Ref: shown.Issue.UID},
		Query: &generated.ReadFileEvidenceQuery{
			EventUID: optionalString(in.EventUID),
			Index:    &in.Index,
			Content:  &in.Content, Historical: optionalTrue(in.Historical),
		},
	})
	if err != nil {
		return nil, generated.FileEvidenceBody{}, err
	}
	return successResult(), *result, nil
}
