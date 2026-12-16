// Package metadataclient shares issue metadata wire handling between the CLI and MCP.
package metadataclient

import (
	"encoding/json/jsontext"
	"encoding/json/v2"

	"go.kenn.io/kata/pkg/client/generated"
)

// Snapshot keeps metadata values raw so a read-modify-write never rounds
// large numbers in unknown fields through the generated map[string]any.
type Snapshot struct {
	ShortID  string                    `json:"short_id"`
	Metadata map[string]jsontext.Value `json:"metadata"`
	Revision int64                     `json:"revision"`
}

// DecodeSnapshot reads the issue from a GET metadata response.
func DecodeSnapshot(body []byte) (Snapshot, error) {
	var out struct {
		Issue Snapshot `json:"issue"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return Snapshot{}, err
	}
	if out.Issue.Metadata == nil {
		out.Issue.Metadata = map[string]jsontext.Value{}
	}
	return out.Issue, nil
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
