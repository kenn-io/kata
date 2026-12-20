package daemon

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"hash"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/inboxsnapshot"
	"go.kenn.io/kata/internal/notification"
)

func listInboxHandler(cfg ServerConfig) func(context.Context, *api.ListInboxRequest) (*api.ListInboxResponse, error) {
	return func(ctx context.Context, in *api.ListInboxRequest) (*api.ListInboxResponse, error) {
		out, err := readInboxPage(ctx, cfg, in, nil)
		return out, err
	}
}

func snapshotRequest(r api.InboxRequest) inboxsnapshot.Request {
	return inboxsnapshot.Request{IssueUID: r.IssueUID, ProjectUID: r.ProjectUID, Ref: r.Ref, QualifiedRef: r.QualifiedRef, WebURL: r.WebURL, Title: r.Title, From: r.From, FromAddress: r.FromAddress, Teammate: r.Teammate, Message: r.Message, Re: r.Re, Kind: r.Kind, Broadcast: r.Broadcast}
}

func readInboxPage(ctx context.Context, cfg ServerConfig, in *api.ListInboxRequest, private hash.Hash) (*api.ListInboxResponse, error) {
	recipient, err := notification.NormalizeRecipient(in.For)
	if err != nil {
		return nil, api.NewError(400, "validation", err.Error(), "", nil)
	}
	var projectIDs []int64
	if in.ProjectID > 0 {
		projectIDs = []int64{in.ProjectID}
	}
	ctx, err = authorizeHostProjectScope(ctx, projectIDs, nil, len(projectIDs) == 0)
	if err != nil {
		return nil, err
	}
	if in.ProjectID > 0 {
		if _, err := activeProjectByID(ctx, cfg.DB, in.ProjectID); err != nil {
			return nil, err
		}
	}
	key := notification.MetadataKey(recipient)
	filters := []db.MetaFilter{{Key: key}}
	params := db.ListAllIssuesParams{ProjectID: in.ProjectID, Status: "open", CreatedFirst: true, OldestFirst: true, AllowedProjectIDs: projectIDs, Meta: filters, IssueScope: issueScopeFromContext(ctx)}
	issues, page, err := listGlobalCandidates(ctx, cfg, &params, in.Cursor, in.Limit)
	if err != nil {
		return nil, err
	}
	// Check all selected slots together before compacting: an oversized stub
	// must not reveal the existence of a request with a hidden reference.
	slots := make([]map[string]jsontext.Value, len(issues))
	for i, issue := range issues {
		var metadata map[string]jsontext.Value
		if json.Unmarshal([]byte(issue.Metadata), &metadata) == nil {
			slots[i] = map[string]jsontext.Value{key: metadata[key]}
		}
	}
	if notificationReadRestricted(ctx) {
		type scopedSlot struct {
			Metadata map[string]jsontext.Value `json:"metadata"`
		}
		wrapped := make([]scopedSlot, len(slots))
		for i := range slots {
			wrapped[i].Metadata = slots[i]
		}
		raw, err := json.Marshal(wrapped)
		if err != nil {
			return nil, internalAPIError(err)
		}
		raw, err = projectNotificationJSON(ctx, cfg.DB, raw)
		if err != nil {
			return nil, internalAPIError(err)
		}
		if err := json.Unmarshal(raw, &wrapped); err != nil {
			return nil, internalAPIError(err)
		}
		for i := range slots {
			slots[i] = wrapped[i].Metadata
		}
	}
	out := &api.ListInboxResponse{}
	out.Body.Recipient, out.Body.PageMetadata = recipient, page
	out.Body.Requests = make([]api.InboxRequest, 0, len(issues))
	names := projectNames{store: cfg.DB, byID: map[int64]string{}}
	for i, issue := range issues {
		raw, exists := slots[i][key]
		if !exists || len(raw) == 0 {
			continue
		}
		var decoded any
		if json.Unmarshal(raw, &decoded) != nil {
			continue
		}
		value, valid := notification.ParseValue(decoded)
		if !valid {
			continue
		}
		db.RecordIssueScopeTarget(ctx, issue.ID)
		name, err := names.name(ctx, issue.ProjectID)
		if err != nil {
			return nil, internalAPIError(err)
		}
		// Only fields that can appear in this inbox determine its compact-row
		// limit. Owner, revision and timestamps cannot turn an unrelated write
		// into a visible oversized marker.
		compactIssue := db.Issue{
			ID: issue.ID, UID: issue.UID, ProjectID: issue.ProjectID, ProjectUID: issue.ProjectUID,
			ShortID: issue.ShortID, Title: issue.Title, Status: issue.Status,
		}
		row := api.IssueOut{Issue: compactIssue, QualifiedID: qualifiedID(name, issue.ShortID), WebURL: issueWebURL(cfg, issue.UID)}
		metadata, err := json.Marshal(map[string]jsontext.Value{key: raw})
		if err != nil {
			return nil, internalAPIError(err)
		}
		row.Metadata = db.JSONBlob(metadata)
		rows := []api.IssueOut{row}
		if err := compactIssueOuts(rows, filters); err != nil {
			return nil, internalAPIError(err)
		}
		handle := ""
		if value.Kind != "" && value.Re != "" {
			records, err := readCommentRecords(ctx, cfg.DB, db.CommentGraphQuery{ProjectID: issue.ProjectID, SelectedIssueID: issue.ID})
			if err != nil {
				return nil, err
			}
			for _, record := range records {
				if record.UID == value.Re && record.IssueID == issue.ID {
					handle = record.Handle
					break
				}
			}
		}
		fields, _ := notification.ProjectInbox(decoded, handle)
		request := api.InboxRequest{IssueUID: issue.UID, ProjectUID: issue.ProjectUID, Ref: issue.ShortID, QualifiedRef: row.QualifiedID, WebURL: row.WebURL, Title: issue.Title, From: fields.From, FromAddress: fields.FromAddress, Teammate: fields.Teammate, Message: fields.Message, Re: fields.Re, Kind: fields.Kind, Broadcast: fields.Broadcast}
		if rows[0].Oversized {
			if private != nil {
				inboxsnapshot.WriteRequest(private, snapshotRequest(request))
			}
			out.Body.Oversized = append(out.Body.Oversized, row.QualifiedID)
			continue
		}
		out.Body.Requests = append(out.Body.Requests, request)
	}
	return out, nil
}
