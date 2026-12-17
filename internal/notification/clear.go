package notification

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"

	"github.com/doordash-oss/oapi-codegen-dd/v3/pkg/runtime"
	"go.kenn.io/kata/pkg/client/generated"
)

// ClearIfFrom clears the slot if its sender and value still match.
// A nil response means the slot was absent, had another sender, or changed;
// the returned bytes then hold the shown issue, read again after a lost race.
func ClearIfFrom(ctx context.Context, client generated.ClientInterface, projectID int64, ref, actor, to, from string) (*generated.PatchIssueMetadataResponse, []byte, error) {
	shown, err := showIssue(ctx, client, projectID, ref)
	if err != nil {
		return nil, nil, err
	}
	var snapshot struct {
		Issue struct {
			Metadata map[string]jsontext.Value `json:"metadata"`
		} `json:"issue"`
	}
	if err := json.Unmarshal(shown, &snapshot); err != nil {
		return nil, nil, err
	}
	key := MetadataKey(to)
	raw, ok := snapshot.Issue.Metadata[key]
	if !ok {
		return nil, shown, nil
	}
	held, _, err := DecodeValue(raw)
	if err != nil || held.From != from {
		return nil, shown, nil
	}
	union := generated.MetadataPatchGuard_OneOf{Either: runtime.NewEitherFromA[generated.MetadataPatchGuard_OneOf_0, generated.MetadataPatchGuard_OneOf_1](generated.MetadataPatchGuard_OneOf_0{Key: key, IfValue: string(raw)})}
	guard := generated.MetadataPatchGuard{MetadataPatchGuard_OneOf: &union}
	response, err := client.PatchIssueMetadataWithResponse(ctx, &generated.PatchIssueMetadataRequestOptions{
		PathParams: &generated.PatchIssueMetadataPath{ProjectID: projectID, Ref: ref},
		Body:       &generated.PatchIssueMetadataBody{Actor: &actor, Patch: map[string]any{key: nil}, Guard: &guard},
	})
	if response != nil && response.StatusCode >= 400 {
		err := responseError(response.StatusCode, response.Body)
		if envelope, ok := errors.AsType[generated.ErrorEnvelope](err); ok && envelope.ErrorData.Code == "metadata_guard_failed" {
			shown, err = showIssue(ctx, client, projectID, ref)
			return nil, shown, err
		}
		return nil, nil, err
	}
	if err != nil {
		return nil, nil, err
	}
	return response.JSON200, response.Body, nil
}

func showIssue(ctx context.Context, client generated.ClientInterface, projectID int64, ref string) ([]byte, error) {
	response, err := client.ShowIssueWithResponse(ctx, &generated.ShowIssueRequestOptions{PathParams: &generated.ShowIssuePath{ProjectID: projectID, Ref: ref}})
	if response != nil && response.StatusCode >= 400 {
		return nil, responseError(response.StatusCode, response.Body)
	}
	if err != nil {
		return nil, err
	}
	return response.Body, nil
}

// ResponseError retains the daemon response for client-specific error formatting.
type ResponseError struct {
	Status int
	Body   []byte
	Err    error
}

func (e *ResponseError) Error() string { return e.Err.Error() }
func (e *ResponseError) Unwrap() error { return e.Err }

func responseError(status int, body []byte) error {
	var envelope generated.ErrorEnvelope
	var err = fmt.Errorf("daemon returned HTTP %d: %s", status, body)
	if json.Unmarshal(body, &envelope) == nil && envelope.ErrorData.Code != "" {
		err = envelope
	}
	return &ResponseError{Status: status, Body: body, Err: err}
}
