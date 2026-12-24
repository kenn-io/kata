package tuiclient

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"sort"

	"go.kenn.io/kata/internal/notification"
	"go.kenn.io/kata/pkg/client/generated"
)

// AttentionRequest is one open request for a teammate, with the issue it is on.
type AttentionRequest struct {
	Issue                                       Issue
	From, Teammate, Message, WorkAttention, Key string
	Regarding, Kind                             string
	Broadcast                                   bool
	Raw                                         jsontext.Value
}

// ListAttentionRequests uses a separate projection so attention metadata never
// enters the ordinary list cache. Filter again for older daemons ignoring queries.
//
//nolint:revive // The optional TUI-only interface deliberately keeps its request projection private.
func (c *Client) ListAttentionRequests(ctx context.Context, projectID *int64, recipient string) ([]AttentionRequest, int, error) {
	apiClient, err := c.GeneratedClient()
	if err != nil {
		return nil, 0, err
	}
	key := notification.MetadataKey(recipient)
	var body []byte
	if projectID != nil {
		wire, callErr := apiClient.ListIssuesWithResponse(ctx, &generated.ListIssuesRequestOptions{PathParams: &generated.ListIssuesPath{ProjectID: *projectID}, Query: &generated.ListIssuesQuery{Status: new(generated.ListIssuesQueryStatus("open")), Limit: new(int64(0)), Meta: []string{key}}})
		if wire == nil {
			return nil, 0, callErr
		}
		if err := decodeGeneratedResponse(wire.HTTPResponse, wire.Body, callErr, nil); err != nil {
			return nil, 0, err
		}
		body = wire.Body
	} else {
		wire, callErr := apiClient.ListAllIssuesWithResponse(ctx, &generated.ListAllIssuesRequestOptions{Query: &generated.ListAllIssuesQuery{Status: new(generated.ListAllIssuesQueryStatus("open")), Limit: new(int64(0)), Meta: []string{key}}})
		if wire == nil {
			return nil, 0, callErr
		}
		if err := decodeGeneratedResponse(wire.HTTPResponse, wire.Body, callErr, nil); err != nil {
			return nil, 0, err
		}
		body = wire.Body
	}
	var list struct {
		Issues []struct {
			Issue
			Blocked  bool                      `json:"blocked"`
			Metadata map[string]jsontext.Value `json:"metadata"`
		} `json:"issues"`
	}
	if err := json.Unmarshal(body, &list); err != nil {
		return nil, 0, err
	}
	rows := make([]AttentionRequest, 0, len(list.Issues))
	skipped := 0
	for _, row := range list.Issues {
		raw, ok := row.Metadata[key]
		if !ok || row.Status != "open" || notification.StaleUnblock(row.Blocked, key, raw) {
			continue
		}
		value, _, err := notification.DecodeValue(raw)
		if err != nil {
			skipped++
			continue
		}
		value = notification.DisplayValue(value)
		rows = append(rows, AttentionRequest{
			Issue: row.Issue, From: value.From, Teammate: value.Teammate, Message: notification.TerminalMessage(value),
			Regarding: value.Re, Kind: value.Kind, Broadcast: value.Broadcast,
			WorkAttention: knownWorkAttention(rawString(row.Metadata["work.attention"])), Key: key, Raw: raw,
		})
	}
	sort.Slice(rows, func(i, j int) bool {
		if projectID == nil {
			return rows[i].Issue.QualifiedID < rows[j].Issue.QualifiedID
		}
		return rows[i].Issue.ShortID < rows[j].Issue.ShortID
	})
	return rows, skipped, nil
}

// ClearAttentionRequest acknowledges precisely the value the operator saw.
func (c *Client) ClearAttentionRequest(ctx context.Context, projectID int64, ref, key string, ifValue jsontext.Value, actor string) error {
	apiClient, err := c.GeneratedClient()
	if err != nil {
		return &MutationPreflightError{err}
	}
	if err := requireAPIVersion(ctx, apiClient, "0.13.0", "clearing attention requires daemon API 0.13.0 or newer"); err != nil {
		return &MutationPreflightError{err}
	}
	encoded, err := json.Marshal(map[string]string{"key": key, "if_value": string(ifValue)})
	if err != nil {
		return &MutationPreflightError{err}
	}
	var guard generated.MetadataPatchGuard
	if err := json.Unmarshal(encoded, &guard); err != nil {
		return &MutationPreflightError{err}
	}
	wire, callErr := apiClient.PatchIssueMetadataWithResponse(ctx, &generated.PatchIssueMetadataRequestOptions{PathParams: &generated.PatchIssueMetadataPath{ProjectID: projectID, Ref: ref}, Body: &generated.PatchIssueMetadataBody{Actor: &actor, Patch: map[string]any{key: nil}, Guard: &guard}})
	if wire == nil {
		return callErr
	}
	return decodeGeneratedResponse(wire.HTTPResponse, wire.Body, callErr, nil)
}
