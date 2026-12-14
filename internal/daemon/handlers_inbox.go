package daemon

import (
	"context"
	"encoding/json/v2"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/notification"
)

func listInboxHandler(cfg ServerConfig) func(context.Context, *api.ListInboxRequest) (*api.ListInboxResponse, error) {
	return func(ctx context.Context, in *api.ListInboxRequest) (*api.ListInboxResponse, error) {
		recipient, err := notification.NormalizeRecipient(in.For)
		if err != nil {
			return nil, api.NewError(400, "validation", err.Error(), "", nil)
		}
		limit := in.Limit
		if limit == 0 {
			limit = 20
		}
		if limit < 0 || limit > 100 {
			return nil, api.NewError(400, "validation", "limit must be between 1 and 100", "", nil)
		}
		key := notification.MetadataKey(recipient)
		listed, err := listAllIssuesHandler(cfg)(ctx, &api.ListAllIssuesRequest{ProjectID: in.ProjectID, Status: "open", Meta: []string{key}, Limit: limit, Cursor: in.Cursor, Compact: true, Sort: "oldest"})
		if err != nil {
			return nil, err
		}
		raw, err := json.Marshal(listed.Body.Issues)
		if err != nil {
			return nil, internalAPIError(err)
		}
		raw, err = projectNotificationJSON(ctx, cfg.DB, raw)
		if err != nil {
			return nil, internalAPIError(err)
		}
		var issues []api.ListGlobalIssueOut
		if err := json.Unmarshal(raw, &issues); err != nil {
			return nil, internalAPIError(err)
		}
		out := &api.ListInboxResponse{}
		out.Body.Recipient = recipient
		out.Body.PageMetadata = listed.Body.PageMetadata
		out.Body.Requests = make([]api.InboxRequest, 0, len(issues))
		for _, issue := range issues {
			if issue.Oversized {
				out.Body.Oversized = append(out.Body.Oversized, issue.QualifiedID)
				continue
			}
			var metadata map[string]any
			if json.Unmarshal([]byte(issue.Metadata), &metadata) != nil {
				continue
			}
			value, valid := notification.ParseValue(metadata[key])
			if !valid {
				continue
			}
			address := notification.Address(value.From, value.Teammate)
			value = notification.DisplayValue(value)
			out.Body.Requests = append(out.Body.Requests, api.InboxRequest{IssueUID: issue.UID, ProjectUID: issue.ProjectUID, Ref: issue.ShortID, QualifiedRef: issue.QualifiedID, WebURL: issue.WebURL, Title: issue.Title, From: value.From, FromAddress: address, Teammate: value.Teammate, Message: value.Message, Re: value.Re, Kind: value.Kind, Broadcast: value.Broadcast})
		}
		return out, nil
	}
}
