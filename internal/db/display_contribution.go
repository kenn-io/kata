package db

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"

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
	if json.Unmarshal(raw, &value) != nil {
		return ""
	}
	return LegacyDisplayContribution(value)
}

// SnapshotDisplay is the display handle in a snapshot, or the one that older
// snapshots imply.
func SnapshotDisplay(raw jsontext.Value, fallback string) string {
	if len(raw) != 0 {
		return displayHandle(raw)
	}
	return LegacyDisplayContribution(fallback)
}

// SQLiteCommentUIDExpr and PostgresCommentUIDExpr read an issue.commented
// event's comment UID; the events table must be aliased as e.
const (
	SQLiteCommentUIDExpr   = `json_extract(e.payload,'$.comment_uid')`
	PostgresCommentUIDExpr = `(e.payload::jsonb->>'comment_uid')`
)

// selectedCommentQuerySpec describes the backend-specific CTE and embedded
// comment array filter for selected-comment display reads. Using a single JSON
// array parameter keeps the bind-parameter count fixed at 3 regardless of how
// many comments an issue holds.
type selectedCommentQuerySpec struct {
	ctePrefix    string
	payloadExpr  string
	eventFilter  string
	commentWhere string
}

const (
	sqliteCommentsPath = `(CASE e.type WHEN 'issue.moved' THEN '$.snapshot.comments' ELSE '$.comments' END)`
	pgSetPath          = `(CASE e.type WHEN 'issue.moved' THEN '{snapshot,comments}' ELSE '{comments}' END)::text[]`
	pgReadPath         = `(CASE e.type WHEN 'issue.moved' THEN '$.snapshot.comments[*]' ELSE '$.comments[*]' END)::jsonpath`
	payloadKinds       = `e.type IN ('issue.created','issue.snapshot','issue.restated','issue.moved')`

	sqliteSelectedPayloadExpr = `CASE WHEN ` + payloadKinds + ` THEN json_set(e.payload,` + sqliteCommentsPath +
		`,json((SELECT json_group_array(json(c.value)) FROM json_each(e.payload,` + sqliteCommentsPath + `) c WHERE json_extract(c.value,'$.comment_uid') IN (SELECT uid FROM selected)))) ELSE e.payload END`
	postgresSelectedPayloadExpr = `CASE WHEN ` + payloadKinds + ` THEN jsonb_set(e.payload::jsonb,` + pgSetPath +
		`,COALESCE((SELECT jsonb_agg(c.value) FROM jsonb_path_query(e.payload::jsonb,` + pgReadPath + `) c(value) WHERE (c.value->>'comment_uid') IN (SELECT uid FROM selected)),'[]'::jsonb))::text ELSE e.payload END`
)

var selectedCommentSpecs = map[string]selectedCommentQuerySpec{
	SQLiteCommentUIDExpr: {
		ctePrefix:    `WITH selected(uid) AS (SELECT value FROM json_each(%s)) `,
		payloadExpr:  sqliteSelectedPayloadExpr,
		eventFilter:  ` AND (e.type<>'issue.commented' OR ` + SQLiteCommentUIDExpr + ` IN (SELECT uid FROM selected))`,
		commentWhere: ` AND uid IN (SELECT uid FROM selected)`,
	},
	PostgresCommentUIDExpr: {
		ctePrefix:    `WITH selected(uid) AS (SELECT jsonb_array_elements_text(%s::jsonb)) `,
		payloadExpr:  postgresSelectedPayloadExpr,
		eventFilter:  ` AND (e.type<>'issue.commented' OR ` + PostgresCommentUIDExpr + ` IN (SELECT uid FROM selected))`,
		commentWhere: ` AND uid IN (SELECT uid FROM selected)`,
	},
}

// SnapshotCommentDisplays sets the retained contributor on each of one
// issue's snapshot comments, read in the same transaction.
func SnapshotCommentDisplays(ctx context.Context, query func(context.Context, string, ...any) (*sql.Rows, error), issueID int64, bind func(int) string, comments []IssueDocumentComment) error {
	display, _, err := selectedCommentDisplayContributions(ctx, query, issueID, nil, bind, "")
	if err != nil {
		return err
	}
	for i := range comments {
		encoded, err := json.Marshal(display[comments[i].CommentUID])
		if err != nil {
			return err
		}
		comments[i].AttributedTeammate = encoded
	}
	return nil
}

// commentDisplayRows reads one issue's display evidence. Non-empty uids limit
// the comment rows, issue.commented events, and the comments embedded in
// creation, snapshot, move and restate payloads to those comments via a single
// JSON array parameter so large issues never hit bind-parameter limits.
func commentDisplayRows(ctx context.Context, query func(context.Context, string, ...any) (*sql.Rows, error), issueID int64, uids []string, bind func(int) string, uidExpr string) (*sql.Rows, error) {
	if len(uids) == 0 {
		text := displayEventsSelect + `e.payload` + displayEventsFrom + bind(1) + displayEventsWhere +
			displayCommentsSelect + bind(2)
		return query(ctx, text, issueID, issueID)
	}
	spec, ok := selectedCommentSpecs[uidExpr]
	if !ok {
		return nil, fmt.Errorf("unsupported comment uid expression %q", uidExpr)
	}
	unique := make([]string, 0, len(uids))
	seen := make(map[string]struct{}, len(uids))
	for _, id := range uids {
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		unique = append(unique, id)
	}
	encoded, err := json.Marshal(unique)
	if err != nil {
		return nil, err
	}
	text := fmt.Sprintf(spec.ctePrefix, bind(1)) +
		displayEventsSelect + spec.payloadExpr + displayEventsFrom + bind(2) + displayEventsWhere + spec.eventFilter +
		displayCommentsSelect + bind(3) + spec.commentWhere
	return query(ctx, text, string(encoded), issueID, issueID)
}

const (
	displayEventsSelect   = `SELECT e.uid,e.origin_instance_uid,e.type,e.issue_uid,e.hlc_physical_ms,e.hlc_counter,e.created_at,`
	displayEventsFrom     = ` FROM events e WHERE e.issue_uid=(SELECT uid FROM issues WHERE id=`
	displayEventsWhere    = `) AND e.type IN ('issue.commented','issue.created','issue.snapshot','issue.moved','issue.restated')`
	displayCommentsSelect = ` UNION ALL SELECT uid,'','_display_comment','',0,0,COALESCE(teammate,''),'' FROM comments WHERE issue_id=`
)

// selectedCommentDisplayContributions returns a label for every comment row
// it reads, keyed by its stored spelling, and each row's routing teammate.
func selectedCommentDisplayContributions(ctx context.Context, query func(context.Context, string, ...any) (*sql.Rows, error), issueID int64, uids []string, bind func(int) string, uidExpr string) (map[string]string, map[string]string, error) {
	rows, err := commentDisplayRows(ctx, query, issueID, uids, bind, uidExpr)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = rows.Close() }()
	var events []FoldEvent
	stored := map[string]string{}
	for rows.Next() {
		var event FoldEvent
		var issue, payload sql.NullString
		if err := rows.Scan(&event.UID, &event.OriginInstanceUID, &event.Type, &issue, &event.HLCPhysicalMS, &event.HLCCounter, &event.CreatedAt, &payload); err != nil {
			return nil, nil, err
		}
		event.IssueUID, event.Payload = issue.String, jsontext.Value(payload.String)
		if event.Type == "_display_comment" {
			stored[event.UID] = event.CreatedAt
			continue
		}
		events = append(events, event)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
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
		if _, exists := result[id]; exists {
			continue
		}
		result[id] = LegacyDisplayContribution(routing)
	}
	return result, stored, nil
}

// HydrateCommentDisplays reads each owning issue once, limited to the selected
// comments, and attaches their retained labels.
func HydrateCommentDisplays(ctx context.Context, query func(context.Context, string, ...any) (*sql.Rows, error), comments []*Comment, bind func(int) string, uidExpr string) error {
	uids, byIssue := map[int64][]string{}, map[int64]map[string]string{}
	for _, comment := range comments {
		uids[comment.IssueID] = append(uids[comment.IssueID], comment.UID)
	}
	for _, comment := range comments {
		values, ok := byIssue[comment.IssueID]
		if !ok {
			var err error
			values, _, err = selectedCommentDisplayContributions(ctx, query, comment.IssueID, uids[comment.IssueID], bind, uidExpr)
			if err != nil {
				return err
			}
			byIssue[comment.IssueID] = values
		}
		value, found := values[comment.UID]
		if !found {
			value = LegacyDisplayContribution(comment.Teammate)
		}
		comment.AttributedTeammate = &value
	}
	return nil
}

// HydrateIssueCommentDisplays attaches retained labels for every comment on
// one issue without rewriting embedded snapshot arrays in SQL.
func HydrateIssueCommentDisplays(ctx context.Context, query func(context.Context, string, ...any) (*sql.Rows, error), issueID int64, comments []*Comment, bind func(int) string) error {
	if len(comments) == 0 {
		return nil
	}
	values, _, err := selectedCommentDisplayContributions(ctx, query, issueID, nil, bind, "")
	if err != nil {
		return err
	}
	for _, comment := range comments {
		value, found := values[comment.UID]
		if !found {
			value = LegacyDisplayContribution(comment.Teammate)
		}
		comment.AttributedTeammate = &value
	}
	return nil
}

// CommentDisplayContribution falls back to routing data only when talking to an older daemon.
func CommentDisplayContribution(value *string, fallback string) string {
	if value != nil {
		fallback = *value
	}
	return LegacyDisplayContribution(fallback)
}

// CommentDisplayContributionsForMove retains only values that differ from
// the fallback an older snapshot would derive from the routing teammate.
func CommentDisplayContributionsForMove(ctx context.Context, tx *sql.Tx, issueID int64, bind func(int) string) (map[string]string, error) {
	values, routing, err := selectedCommentDisplayContributions(ctx, tx.QueryContext, issueID, nil, bind, "")
	if err != nil {
		return nil, err
	}
	result := map[string]string{}
	for id, fallback := range routing {
		if values[id] != LegacyDisplayContribution(fallback) {
			result[id] = values[id]
		}
	}
	return result, nil
}

// LegacyDisplayContribution validates a legacy routing handle for display.
func LegacyDisplayContribution(value string) string {
	if teammate.Validate(value) != nil {
		return ""
	}
	return value
}
