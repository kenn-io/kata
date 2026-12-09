package db

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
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
	if json.Unmarshal(raw, &value) != nil {
		return ""
	}
	return LegacyDisplayContribution(value)
}

func snapshotDisplay(raw jsontext.Value, fallback string) string {
	if len(raw) != 0 {
		return displayHandle(raw)
	}
	return LegacyDisplayContribution(fallback)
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

// SQLiteSelectedPayloadExpr and PostgresSelectedPayloadExpr are format strings
// reading an events payload with its embedded comments limited to the selected
// ones; the %s is a lower(comment_uid) IN (...) test over the alias c. Created,
// snapshot and restated payloads hold them at comments, moved payloads at
// snapshot.comments; every other payload passes through unchanged.
const (
	sqliteCommentsPath = `(CASE e.type WHEN 'issue.moved' THEN '$.snapshot.comments' ELSE '$.comments' END)`
	// pgSetPath and pgReadPath name the same arrays as a jsonb_set path and a jsonpath.
	pgSetPath    = `(CASE e.type WHEN 'issue.moved' THEN '{snapshot,comments}' ELSE '{comments}' END)::text[]`
	pgReadPath   = `(CASE e.type WHEN 'issue.moved' THEN '$.snapshot.comments[*]' ELSE '$.comments[*]' END)::jsonpath`
	payloadKinds = `e.type IN ('issue.created','issue.snapshot','issue.restated','issue.moved')`

	SQLiteSelectedPayloadExpr = `CASE WHEN ` + payloadKinds + ` THEN json_set(e.payload,` + sqliteCommentsPath +
		`,json((SELECT json_group_array(json(c.value)) FROM json_each(e.payload,` + sqliteCommentsPath + `) c WHERE %s))) ELSE e.payload END`
	PostgresSelectedPayloadExpr = `CASE WHEN ` + payloadKinds + ` THEN jsonb_set(e.payload::jsonb,` + pgSetPath +
		`,COALESCE((SELECT jsonb_agg(c.value) FROM jsonb_path_query(e.payload::jsonb,` + pgReadPath + `) c(value) WHERE %s),'[]'::jsonb))::text ELSE e.payload END`
)

// selectedPayloadExprs picks the payload expression for a store by its comment UID expression.
var selectedPayloadExprs = map[string]string{
	SQLiteCommentUIDExpr:   SQLiteSelectedPayloadExpr,
	PostgresCommentUIDExpr: PostgresSelectedPayloadExpr,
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
// creation, snapshot, move and restate payloads to those comments (matched
// case-insensitively, as DisplayFor does); those events always load.
func commentDisplayRows(ctx context.Context, query func(context.Context, string, ...any) (*sql.Rows, error), issueID int64, uids []string, bind func(int) string, uidExpr string) (*sql.Rows, error) {
	a := &displayArgs{bind: bind, uids: uids}
	// Placeholders are numbered in text order, which positional drivers need.
	payload := a.payload(uidExpr)
	text := displayEventsSelect + payload + displayEventsFrom + a.add(issueID) + displayEventsWhere +
		a.filter(" AND (e.type<>'issue.commented' OR ", uidExpr, ")") +
		displayCommentsSelect + a.add(issueID) + a.filter(" AND ", "uid", "")
	return query(ctx, text, a.args...)
}

// displayArgs collects query arguments and renders the selected-UID tests.
type displayArgs struct {
	args []any
	bind func(int) string
	uids []string
}

func (a *displayArgs) add(value any) string {
	a.args = append(a.args, value)
	return a.bind(len(a.args))
}

// in tests column, lowercased, against the selected UIDs.
func (a *displayArgs) in(column string) string {
	marks := make([]string, len(a.uids))
	for i, id := range a.uids {
		marks[i] = a.add(strings.ToLower(id))
	}
	return "lower(" + column + ") IN (" + strings.Join(marks, ",") + ")"
}

// payload is the events payload column, limited to the selected comments when
// there are any.
func (a *displayArgs) payload(uidExpr string) string {
	if len(a.uids) == 0 {
		return "e.payload"
	}
	return fmt.Sprintf(selectedPayloadExprs[uidExpr], a.in(strings.ReplaceAll(uidExpr, "e.payload", "c.value")))
}

// filter wraps the selected-UID test on column, or is empty without a selection.
func (a *displayArgs) filter(before, column, after string) string {
	if len(a.uids) == 0 {
		return ""
	}
	return before + a.in(column) + after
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
	identities := map[string]int{}
	for rows.Next() {
		var event FoldEvent
		var issue, payload sql.NullString
		if err := rows.Scan(&event.UID, &event.OriginInstanceUID, &event.Type, &issue, &event.HLCPhysicalMS, &event.HLCCounter, &event.CreatedAt, &payload); err != nil {
			return nil, nil, err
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
		if _, exact := result[id]; exact {
			continue
		}
		value, found := DisplayFor(result, id)
		if !found || identities[uidpkg.Canonical(id)] > 1 {
			value = LegacyDisplayContribution(routing)
		}
		result[id] = value
	}
	return result, stored, nil
}

// HydrateCommentDisplays reads each owning issue once, limited to the selected comments, and attaches their retained labels.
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
		value, found := DisplayFor(values, comment.UID)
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
