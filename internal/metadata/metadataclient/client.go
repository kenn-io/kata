// Package metadataclient shares issue metadata wire handling between the CLI and MCP.
package metadataclient

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"

	kataclient "go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"
)

// Snapshot keeps metadata values raw so a read-modify-write never rounds
// large numbers in unknown fields through the generated map[string]any.
// The metadata endpoint supplies ShortID, Metadata and Revision. The full
// issue response also includes identity, lifecycle and recurrence fields.
type Snapshot struct {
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
func Fetch(ctx context.Context, client *kataclient.Client, pid int64, ref string) (Snapshot, *generated.GetIssueMetadataResp, error) {
	response, err := client.GetIssueMetadataWithResponse(ctx, &generated.GetIssueMetadataRequestOptions{
		PathParams: &generated.GetIssueMetadataPath{ProjectID: pid, Ref: ref},
	})
	if err != nil {
		return Snapshot{}, response, err
	}
	issue, err := DecodeSnapshot(response.Body)
	return issue, response, err
}

// IssueEnvelope is the common issue response used by metadata and show.
type IssueEnvelope struct {
	Issue Snapshot `json:"issue"`
}

// DecodeSnapshot reads the issue from either metadata or show.
func DecodeSnapshot(body []byte) (Snapshot, error) {
	var out IssueEnvelope
	if err := json.Unmarshal(body, &out); err != nil {
		return Snapshot{}, err
	}
	if out.Issue.Metadata == nil {
		out.Issue.Metadata = map[string]jsontext.Value{}
	}
	return out.Issue, nil
}

// CheckRevision rejects a stale caller before applying an edit to the snapshot.
// The patch still needs If-Match to guard against a subsequent write.
func CheckRevision(expected *int64, revision int64) error {
	if expected != nil && *expected != revision {
		return fmt.Errorf("issue revision is %d, not rev-%d; nothing was written", revision, *expected)
	}
	return nil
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
