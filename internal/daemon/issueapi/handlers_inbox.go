package issueapi

import (
	"context"
	"crypto/sha256"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"hash"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/notification"
)

func listInboxHandler(cfg httpd.Config) func(context.Context, *api.ListInboxRequest) (*api.ListInboxResponse, error) {
	return func(ctx context.Context, in *api.ListInboxRequest) (*api.ListInboxResponse, error) {
		out, err := readInboxPage(ctx, cfg, in, nil)
		return out, err
	}
}

func readInboxPage(ctx context.Context, cfg httpd.Config, in *api.ListInboxRequest, private hash.Hash) (*api.ListInboxResponse, error) {
	recipient, err := notification.NormalizeRecipient(in.For)
	if err != nil {
		return nil, api.NewError(400, "validation", err.Error(), "", nil)
	}
	var projectIDs []int64
	if in.ProjectID > 0 {
		projectIDs = []int64{in.ProjectID}
	}
	ctx, err = httpd.AuthorizeHostProjectScope(ctx, projectIDs, nil, len(projectIDs) == 0)
	if err != nil {
		return nil, err
	}
	if in.ProjectID > 0 {
		if _, err := httpd.ActiveProjectByID(ctx, cfg.DB, in.ProjectID); err != nil {
			return nil, err
		}
	}
	key := notification.MetadataKey(recipient)
	filters := []db.MetaFilter{{Key: key}}
	params := db.ListAllIssuesParams{ProjectID: in.ProjectID, Status: "open", CreatedFirst: true, OldestFirst: true, AllowedProjectIDs: projectIDs, Meta: filters, IssueScope: httpd.IssueScopeFromContext(ctx)}
	issues, page, err := httpd.ListGlobalCandidates(ctx, cfg, &params, in.Cursor, in.Limit)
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
	if httpd.NotificationReadRestricted(ctx) {
		type scopedSlot struct {
			Metadata map[string]jsontext.Value `json:"metadata"`
		}
		wrapped := make([]scopedSlot, len(slots))
		for i := range slots {
			wrapped[i].Metadata = slots[i]
		}
		raw, err := json.Marshal(wrapped)
		if err != nil {
			return nil, httpd.InternalAPIError(err)
		}
		raw, err = httpd.ProjectNotificationJSON(ctx, cfg.DB, raw)
		if err != nil {
			return nil, httpd.InternalAPIError(err)
		}
		if err := json.Unmarshal(raw, &wrapped); err != nil {
			return nil, httpd.InternalAPIError(err)
		}
		for i := range slots {
			slots[i] = wrapped[i].Metadata
		}
	}
	// Only automatic unblock notices need a current relationship check.
	var candidates []int64
	for i, slot := range slots {
		if notice, ok := notification.ParseAutomatic(key, slot[key]); ok && notice.Kind == notification.Unblocked {
			candidates = append(candidates, issues[i].ID)
		}
	}
	if len(candidates) > 0 {
		relationships, err := cfg.DB.RelationshipsByIssues(ctx, candidates)
		if err != nil {
			return nil, httpd.InternalAPIError(err)
		}
		for i, issue := range issues {
			if notification.StaleUnblock(relationships[issue.ID].ActivelyBlocked, key, slots[i][key]) {
				slots[i] = nil
			}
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
		value, _, err := notification.DecodeValue(raw)
		if err != nil {
			continue
		}
		db.RecordIssueScopeTarget(ctx, issue.ID)
		name, err := names.name(ctx, issue.ProjectID)
		if err != nil {
			return nil, httpd.InternalAPIError(err)
		}
		// Only fields that can appear in this inbox determine its compact-row
		// limit. Owner, revision and timestamps cannot turn an unrelated write
		// into a visible oversized marker.
		compactIssue := db.Issue{
			ID: issue.ID, UID: issue.UID, ProjectID: issue.ProjectID, ProjectUID: issue.ProjectUID,
			ShortID: issue.ShortID, Title: issue.Title, Status: issue.Status,
		}
		row := api.IssueOut{Issue: compactIssue, QualifiedID: httpd.QualifiedID(name, issue.ShortID), WebURL: httpd.IssueWebURL(cfg, issue.UID)}
		metadata, err := json.Marshal(map[string]jsontext.Value{key: raw})
		if err != nil {
			return nil, httpd.InternalAPIError(err)
		}
		row.Metadata = db.JSONBlob(metadata)
		rows := []api.IssueOut{row}
		if err := compactIssueOuts(rows, filters); err != nil {
			return nil, httpd.InternalAPIError(err)
		}
		handle := ""
		if value.Kind != "" && value.Re != "" {
			records, err := httpd.ReadCommentRecords(ctx, cfg.DB, db.CommentGraphQuery{ProjectID: issue.ProjectID, SelectedIssueID: issue.ID})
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
		fields := notification.ProjectInbox(value, handle)
		request := api.InboxRequest{IssueUID: issue.UID, ProjectUID: issue.ProjectUID, Ref: issue.ShortID, QualifiedRef: row.QualifiedID, WebURL: row.WebURL, Title: issue.Title, From: fields.From, FromAddress: fields.FromAddress, Teammate: fields.Teammate, Message: fields.Message, Re: fields.Re, Kind: fields.Kind, Broadcast: fields.Broadcast}
		if private != nil {
			// A replacement can change an oversized request without changing its marker.
			if err := json.MarshalWrite(private, struct {
				api.InboxRequest
				Oversized bool
			}{request, rows[0].Oversized}); err != nil {
				return nil, httpd.InternalAPIError(err)
			}
		}
		if rows[0].Oversized {
			out.Body.Oversized = append(out.Body.Oversized, row.QualifiedID)
			continue
		}
		out.Body.Requests = append(out.Body.Requests, request)
	}
	return out, nil
}

// InboxDigest hashes the authorized requests in page order.
func InboxDigest(ctx context.Context, cfg httpd.Config, recipient string, projectID int64) ([sha256.Size]byte, error) {
	private := sha256.New()
	var result [sha256.Size]byte
	cursor := ""
	seen := map[string]bool{}
	for {
		page, err := readInboxPage(ctx, cfg, &api.ListInboxRequest{For: recipient, ProjectID: projectID, Limit: 100, Cursor: cursor}, private)
		if err != nil {
			return result, err
		}
		next := page.Body.NextCursor
		if page.Body.Complete && !page.Body.Truncated && next == "" {
			copy(result[:], private.Sum(nil))
			return result, nil
		}
		if page.Body.Complete || !page.Body.Truncated || next == "" || seen[next] {
			return result, fmt.Errorf("inconsistent inbox pagination")
		}
		seen[next] = true
		cursor = next
	}
}
