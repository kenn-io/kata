// Package metadataclient shares issue metadata wire handling between the CLI and MCP.
package metadataclient

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"

	kataclient "go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"
)

// MetaIssueWire is the minimal shared decode of the show-issue response body
// (`{"issue": {...}}`) used by meta, wait, and the attention hook: short_id,
// status, metadata, and revision are the only fields those consumers read.
// show.go keeps its own richer struct for the full `kata show` surface. Status
// is unused by meta but lets waitFetchState and liveAttnDaemon.lookup decode the
// lifecycle status through the same struct instead of anonymous copies. The
// content fields, ProjectID and RecurrenceID are read by kata schedule --repeat.
type MetaIssueWire struct {
	ClosedReason *string                   `json:"closed_reason"`
	ProjectID    int64                     `json:"project_id"`
	UID          string                    `json:"uid"`
	ShortID      string                    `json:"short_id"`
	Status       string                    `json:"status"`
	Title        string                    `json:"title"`
	Body         string                    `json:"body"`
	Priority     *int64                    `json:"priority"`
	Metadata     map[string]jsontext.Value `json:"metadata"`
	Revision     int64                     `json:"revision"`
	RecurrenceID *int64                    `json:"recurrence_id"`
}

// Fetch decodes the raw body rather than the generated map, whose float64
// values would round large integers on write-back. It retains the response for
// CLI status and error reporting.
func Fetch(ctx context.Context, client *kataclient.Client, pid int64, ref string) (MetaIssueWire, *generated.GetIssueMetadataResp, error) {
	response, err := client.GetIssueMetadataWithResponse(ctx, &generated.GetIssueMetadataRequestOptions{
		PathParams: &generated.GetIssueMetadataPath{ProjectID: pid, Ref: ref},
	})
	if err != nil {
		return MetaIssueWire{}, response, err
	}
	var out struct {
		Issue MetaIssueWire `json:"issue"`
	}
	err = json.Unmarshal(response.Body, &out)
	return out.Issue, response, err
}

// PatchOptions builds a metadata patch, conditional when an ETag is supplied.
func PatchOptions(pid int64, ref string, patch map[string]any, etag string) *generated.PatchIssueMetadataRequestOptions {
	opts := &generated.PatchIssueMetadataRequestOptions{
		PathParams: &generated.PatchIssueMetadataPath{ProjectID: pid, Ref: ref},
		Body:       &generated.PatchIssueMetadataBody{Patch: patch},
	}
	if etag != "" {
		opts.Header = &generated.PatchIssueMetadataHeaders{IfMatch: &etag}
	}
	return opts
}
