package db

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"strings"

	"go.kenn.io/kata/internal/teammate"
	uidpkg "go.kenn.io/kata/internal/uid"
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

// SQLiteCommentUIDExpr and PostgresCommentUIDExpr read an issue.commented
// event's comment UID; the events table must be aliased as e.
const (
	SQLiteCommentUIDExpr   = `json_extract(e.payload,'$.comment_uid')`
	PostgresCommentUIDExpr = `(e.payload::jsonb->>'comment_uid')`
)

// CommentDisplayContributions folds every retained creation event for one issue.
func CommentDisplayContributions(ctx context.Context, query func(context.Context, string, ...any) (*sql.Rows, error), issueID int64, bind func(int) string) (map[string]string, error) {
	return selectedCommentDisplayContributions(ctx, query, issueID, nil, bind, "")
}

// commentDisplayRows reads one issue's display evidence. Non-empty uids limit
// the comment rows and issue.commented events to those comments (matched
// case-insensitively, as DisplayFor does); creation, snapshot, move and
// restate events always load.
func commentDisplayRows(ctx context.Context, query func(context.Context, string, ...any) (*sql.Rows, error), issueID int64, uids []string, bind func(int) string, uidExpr string) (*sql.Rows, error) {
	args := []any{issueID}
	in := func(column string) string {
		marks := make([]string, len(uids))
		for i, id := range uids {
			args = append(args, strings.ToLower(id))
			marks[i] = bind(len(args))
		}
		return "lower(" + column + ") IN (" + strings.Join(marks, ",") + ")"
	}
	events, comments := "", ""
	if len(uids) > 0 {
		events = " AND (e.type<>'issue.commented' OR " + in(uidExpr) + ")"
	}
	text := `SELECT e.uid,e.origin_instance_uid,e.type,e.issue_uid,e.hlc_physical_ms,e.hlc_counter,e.created_at,e.payload FROM events e WHERE e.issue_uid=(SELECT uid FROM issues WHERE id=` + bind(1) + `) AND e.type IN ('issue.commented','issue.created','issue.snapshot','issue.moved','issue.restated')` + events + ` UNION ALL SELECT uid,'','_display_comment','',0,0,COALESCE(teammate,''),'' FROM comments WHERE issue_id=`
	args = append(args, issueID)
	text += bind(len(args))
	if len(uids) > 0 {
		comments = " AND " + in("uid")
	}
	return query(ctx, text+comments, args...)
}

func selectedCommentDisplayContributions(ctx context.Context, query func(context.Context, string, ...any) (*sql.Rows, error), issueID int64, uids []string, bind func(int) string, uidExpr string) (map[string]string, error) {
	rows, err := commentDisplayRows(ctx, query, issueID, uids, bind, uidExpr)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var events []FoldEvent
	stored := map[string]string{}
	identities := map[string]int{}
	for rows.Next() {
		var event FoldEvent
		var issue, payload sql.NullString
		if err := rows.Scan(&event.UID, &event.OriginInstanceUID, &event.Type, &issue, &event.HLCPhysicalMS, &event.HLCCounter, &event.CreatedAt, &payload); err != nil {
			return nil, err
		}
		event.IssueUID, event.Payload = issue.String, jsontext.Value(payload.String)
		if event.Type == "_display_comment" {
			stored[event.UID] = event.CreatedAt
			identities[uidpkg.Canonical(event.UID)]++
			continue
		}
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
	for id, routing := range stored {
		if _, exact := result[id]; exact {
			continue
		}
		value, found := DisplayFor(result, id)
		if !found || identities[uidpkg.Canonical(id)] > 1 {
			value = LegacyDisplayContribution(routing)
		}
		result[id] = value
	}
	return result, nil
}

// HydrateCommentDisplays reads each owning issue once, limited to the selected comments, and attaches their retained labels.
func HydrateCommentDisplays(ctx context.Context, query func(context.Context, string, ...any) (*sql.Rows, error), comments []*Comment, bind func(int) string, uidExpr string) error {
	byIssue, uids := make(map[int64]map[string]string), commentUIDsByIssue(comments)
	for _, comment := range comments {
		values, ok := byIssue[comment.IssueID]
		if !ok {
			var err error
			values, err = selectedCommentDisplayContributions(ctx, query, comment.IssueID, uids[comment.IssueID], bind, uidExpr)
			if err != nil {
				return err
			}
			byIssue[comment.IssueID] = values
		}
		attachCommentDisplay(comment, values)
	}
	return nil
}

func commentUIDsByIssue(comments []*Comment) map[int64][]string {
	result := map[int64][]string{}
	for _, comment := range comments {
		result[comment.IssueID] = append(result[comment.IssueID], comment.UID)
	}
	return result
}

func attachCommentDisplay(comment *Comment, values map[string]string) {
	value, found := DisplayFor(values, comment.UID)
	if !found {
		value = CommentDisplayContribution(nil, comment.Teammate)
	}
	comment.AttributedTeammate = &value
}

// CommentDisplayContribution falls back to routing data only when talking to an older daemon.
func CommentDisplayContribution(value *string, fallback string) string {
	if value != nil {
		if teammate.Validate(*value) == nil {
			return *value
		}
		return ""
	}
	if teammate.Validate(fallback) == nil {
		return fallback
	}
	return ""
}

// CommentDisplayContributionsForMove retains only values that differ from
// the fallback an older snapshot would derive from the routing teammate.
func CommentDisplayContributionsForMove(ctx context.Context, tx *sql.Tx, issueID int64, bind func(int) string) (map[string]string, error) {
	values, err := CommentDisplayContributions(ctx, tx.QueryContext, issueID, bind)
	if err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT uid,teammate FROM comments WHERE issue_id=`+bind(1), issueID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	result := map[string]string{}
	for rows.Next() {
		var id string
		var routing sql.NullString
		if err := rows.Scan(&id, &routing); err != nil {
			return nil, err
		}
		value, ok := DisplayFor(values, id)
		if ok && value != CommentDisplayContribution(nil, routing.String) {
			result[id] = value
		}
	}
	return result, rows.Err()
}

// LegacyDisplayContribution validates a legacy routing handle for display.
func LegacyDisplayContribution(value string) string { return CommentDisplayContribution(nil, value) }
