package db

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	uidpkg "go.kenn.io/kata/internal/uid"

	"go.kenn.io/kata/internal/teammate"
)

// DisplayContribution reads display attribution without changing routing identity.
// A present native value takes precedence, even when empty or invalid.
func DisplayContribution(kind string, payload []byte) string {
	fields := PayloadMap(payload)
	if raw, present := fields["attributed_teammate"]; present {
		return displayHandle(raw)
	}
	switch kind {
	case "issue.commented":
		return displayHandle(fields["teammate"])
	case "issue.created":
		return displayHandle(PayloadMap(fields["metadata"])["teammate"])
	}
	return ""
}

func displayHandle(raw jsontext.Value) string {
	var value string
	if json.Unmarshal(raw, &value) != nil || teammate.Validate(value) != nil {
		return ""
	}
	return value
}

func snapshotDisplay(raw jsontext.Value, fallback string) string {
	if len(raw) != 0 {
		return displayHandle(raw)
	}
	if teammate.Validate(fallback) != nil {
		return ""
	}
	return fallback
}

// DisplayFor prefers an exact spelling, then a unique canonical match.
func DisplayFor(values map[string]string, id string) (string, bool) {
	if value, ok := values[id]; ok {
		return value, true
	}
	var value string
	found := false
	for key, candidate := range values {
		if uidpkg.Canonical(key) != uidpkg.Canonical(id) {
			continue
		}
		if found {
			return "", false
		}
		value, found = candidate, true
	}
	return value, found
}

// CommentDisplayContributions folds retained creation events for one issue.
func CommentDisplayContributions(ctx context.Context, query func(context.Context, string, ...any) (*sql.Rows, error), issueID int64, bind func(int) string) (map[string]string, error) {
	rows, err := query(ctx, `SELECT uid,origin_instance_uid,type,issue_uid,hlc_physical_ms,hlc_counter,created_at,payload FROM events WHERE issue_uid=(SELECT uid FROM issues WHERE id=`+bind(1)+`) AND type IN ('issue.commented','issue.created','issue.snapshot','issue.moved','issue.restated')`, issueID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var events []FoldEvent
	for rows.Next() {
		var event FoldEvent
		var issue, payload sql.NullString
		if err := rows.Scan(&event.UID, &event.OriginInstanceUID, &event.Type, &issue, &event.HLCPhysicalMS, &event.HLCCounter, &event.CreatedAt, &payload); err != nil {
			return nil, err
		}
		event.IssueUID, event.Payload = issue.String, jsontext.Value(payload.String)
		events = append(events, event)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	result := map[string]string{}
	for id, comment := range FoldEvents(events).Comments {
		result[id] = comment.AttributedTeammate
	}
	for _, event := range events {
		if event.Type != "issue.moved" {
			continue
		}
		var contributions map[string]jsontext.Value
		_ = json.Unmarshal(PayloadMap(event.Payload)["comment_display_contributions"], &contributions)
		for id, raw := range contributions {
			if _, exists := result[id]; !exists {
				result[id] = displayHandle(raw)
			}
		}
	}
	return result, nil
}
