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

// Read raw metadata so large integers survive an edit.
type Metadata struct {
	ShortID  string                    `json:"short_id"`
	Metadata map[string]jsontext.Value `json:"metadata"`
	Revision int64                     `json:"revision"`
}

// Fetch decodes the raw body rather than the generated map, whose float64
// values would round large integers on write-back. It retains the response for
// CLI status and error reporting.
func Fetch(ctx context.Context, client *kataclient.Client, pid int64, ref string) (Metadata, *generated.GetIssueMetadataResp, error) {
	response, err := client.GetIssueMetadataWithResponse(ctx, &generated.GetIssueMetadataRequestOptions{
		PathParams: &generated.GetIssueMetadataPath{ProjectID: pid, Ref: ref},
	})
	if err != nil {
		return Metadata{}, response, err
	}
	var out struct {
		Issue Metadata `json:"issue"`
	}
	err = json.Unmarshal(response.Body, &out)
	return out.Issue, response, err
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
