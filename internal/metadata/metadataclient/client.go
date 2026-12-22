// Package metadataclient shares issue metadata wire handling between the CLI and MCP.
package metadataclient

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"

	"github.com/doordash-oss/oapi-codegen-dd/v3/pkg/runtime"
	"go.kenn.io/kata/internal/jsonutil"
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

// Fetch retains the response for CLI status and error reporting.
func Fetch(ctx context.Context, client *kataclient.Client, pid int64, ref string) (Snapshot, *generated.GetIssueMetadataResp, error) {
	return decodeFetch(client.GetIssueMetadataWithResponse(ctx, &generated.GetIssueMetadataRequestOptions{
		PathParams: &generated.GetIssueMetadataPath{ProjectID: pid, Ref: ref},
	}))
}

func decodeFetch(response *generated.GetIssueMetadataResp, err error) (Snapshot, *generated.GetIssueMetadataResp, error) {
	if response == nil {
		return Snapshot{}, nil, err
	}
	if err = ValidateResponse[generated.GetIssueMetadataResponse](err); err != nil {
		return Snapshot{}, response, err
	}
	issue, err := DecodeSnapshot(response.Body)
	return issue, response, err
}

// ValidateResponse accepts opaque numbers outside float64 range only if the
// entire typed success body decodes. Callers consume the original bytes.
func ValidateResponse[T any](err error) error {
	if err == nil {
		return nil
	}
	_, err = decodeResponse[T](nil, err)
	return err
}

func decodeResponse[T any](body []byte, err error) (*T, error) {
	if err != nil {
		decodeErr, ok := errors.AsType[*runtime.ResponseDecodeError](err)
		if !ok || decodeErr.StatusCode != http.StatusOK {
			return nil, err
		}
		body = decodeErr.Body
	}
	out := new(T)
	if err := json.Unmarshal(body, out, jsonutil.PreserveNumberLiterals()); err != nil {
		return nil, err
	}
	return out, nil
}

// Show reads the original numbers even when the generated decoder silently
// rounded finite values in the issue's metadata.
func Show(ctx context.Context, client *kataclient.Client, opts *generated.ShowIssueRequestOptions) (*generated.ShowIssueResponse, error) {
	return decodeShow(client.ShowIssueWithResponse(ctx, opts))
}

func decodeShow(response *generated.ShowIssueResp, err error) (*generated.ShowIssueResponse, error) {
	if response == nil {
		return nil, err
	}
	if err == nil && response.JSON200 != nil && len(response.Body) > 0 && len(response.JSON200.Issue.Metadata) == 0 {
		return response.JSON200, nil
	}
	return decodeResponse[generated.ShowIssueResponse](response.Body, err)
}

// Patch recovers the typed result from the original response without replaying the write.
func Patch(ctx context.Context, client *kataclient.Client, opts *generated.PatchIssueMetadataRequestOptions) (*generated.PatchIssueMetadataResp, error) {
	response, err := client.PatchIssueMetadataWithResponse(ctx, opts)
	if response != nil && err != nil {
		response.JSON200, err = decodeResponse[generated.PatchIssueMetadataResponse](response.Body, err)
	}
	return response, err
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
