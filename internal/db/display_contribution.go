package db

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"

	"go.kenn.io/kata/internal/teammate"
	"go.kenn.io/kata/internal/uid"
)

// CommentDisplaySQLDialect selects the backend's JSON text extraction syntax
// used to find the source projects recorded by issue.moved events.
type CommentDisplaySQLDialect uint8

const (
	CommentDisplaySQLite CommentDisplaySQLDialect = iota + 1
	CommentDisplayPostgres
)

// CommentLookupKey is the key for finding a comment's retained history. A
// valid ULID matches regardless of ASCII letter case; any other identifier
// stays exact. It only compares: stored spellings and event bytes never change.
func CommentLookupKey(commentUID string) string {
	if len(commentUID) != 26 {
		return commentUID
	}
	upper := []byte(commentUID)
	for i, char := range upper {
		if char >= 'a' && char <= 'z' {
			upper[i] = char - ('a' - 'A')
		}
	}
	if uid.Valid(string(upper)) {
		return string(upper)
	}
	return commentUID
}

// CanonicalCommentUID is the compatibility name used by comment graph code.
func CanonicalCommentUID(commentUID string) string { return CommentLookupKey(commentUID) }

// DisplayContribution reads retained display data, never routing or receipt
// identity. A present native value takes precedence, including empty or invalid
// values. Only the older creation payloads have a legacy fallback.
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

// CommentDisplayContributionsTx loads retained history for an issue, once per
// read group. Using the caller's transaction keeps display data in the same
// snapshot as the comment rows, including moved and restored rows.
func CommentDisplayContributionsTx(ctx context.Context, tx *sql.Tx, issueID int64, bind func(int) string, dialect CommentDisplaySQLDialect) (map[string]string, error) {
	return CommentDisplayContributions(ctx, tx.QueryContext, issueID, bind, dialect)
}

// CommentDisplayContributionsWithHistoryTx returns retained values alongside
// comments represented by creation-bearing events in the same history.
func CommentDisplayContributionsWithHistoryTx(
	ctx context.Context,
	tx *sql.Tx,
	issueID int64,
	bind func(int) string,
	dialect CommentDisplaySQLDialect,
) (map[string]string, map[string]struct{}, error) {
	return CommentDisplayContributionsWithHistory(ctx, tx.QueryContext, issueID, bind, dialect)
}

// CommentDisplayContributions reads retained display history for an issue
// through query. Export iterators use their pinned snapshot queryer; read
// methods use the caller's transaction.
func CommentDisplayContributions(
	ctx context.Context,
	query func(context.Context, string, ...any) (*sql.Rows, error),
	issueID int64,
	bind func(int) string,
	dialect CommentDisplaySQLDialect,
) (map[string]string, error) {
	display, _, err := CommentDisplayContributionsWithHistory(ctx, query, issueID, bind, dialect)
	return display, err
}

// CommentDisplayContributionsWithHistory reads retained display values and
// identifies which comments have creation-bearing event history, separately
// from values carried only by issue.moved events.
func CommentDisplayContributionsWithHistory(
	ctx context.Context,
	query func(context.Context, string, ...any) (*sql.Rows, error),
	issueID int64,
	bind func(int) string,
	dialect CommentDisplaySQLDialect,
) (map[string]string, map[string]struct{}, error) {
	// Every issue event names its issue in the envelope, so the issue's own
	// history is the complete retained record, including moves.
	// #nosec G202 -- Only trusted backend placeholders are interpolated; issueID is bound.
	rows, err := query(ctx, `SELECT uid,origin_instance_uid,type,issue_uid,hlc_physical_ms,hlc_counter,payload
 FROM events WHERE issue_uid=(SELECT uid FROM issues WHERE id=`+bind(1)+`)
 AND type IN ('issue.commented','issue.created','issue.snapshot','issue.moved','issue.restated')`, issueID)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = rows.Close() }()
	var events []FoldEvent
	for rows.Next() {
		var event FoldEvent
		var envelopeIssueUID, payload sql.NullString
		if err := rows.Scan(&event.UID, &event.OriginInstanceUID, &event.Type, &envelopeIssueUID,
			&event.HLCPhysicalMS, &event.HLCCounter, &payload); err != nil {
			return nil, nil, err
		}
		event.IssueUID = envelopeIssueUID.String
		event.Payload = jsontext.Value(payload.String)
		events = append(events, event)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	display := make(map[string]string)
	creationHistory := make(map[string]struct{})
	for uid, comment := range FoldEvents(events).Comments {
		display[CommentLookupKey(uid)] = comment.AttributedTeammate
		creationHistory[CommentLookupKey(uid)] = struct{}{}
	}
	for _, event := range events {
		if event.Type != "issue.moved" {
			continue
		}
		for commentUID, value := range commentDisplayContributionsFromMoveEvent(event.Payload) {
			if _, found := display[CommentLookupKey(commentUID)]; !found {
				display[CommentLookupKey(commentUID)] = value
			}
		}
	}
	return display, creationHistory, nil
}

// CommentDisplayContributionsMoveField stores retained comment display values
// on the destination-owned issue.moved event.
const CommentDisplayContributionsMoveField = "comment_display_contributions"

// CommentDisplayContributionsForMoveTx copies only values that differ from a
// comment's routing fallback into the destination-owned move event. This keeps
// display data available after the source project's history is purged.
func CommentDisplayContributionsForMoveTx(
	ctx context.Context,
	tx *sql.Tx,
	issueID int64,
	bind func(int) string,
	dialect CommentDisplaySQLDialect,
) (map[string]string, error) {
	display, err := CommentDisplayContributionsTx(ctx, tx, issueID, bind, dialect)
	if err != nil {
		return nil, err
	}
	var query string
	switch dialect {
	case CommentDisplaySQLite:
		query = `SELECT uid, teammate FROM comments WHERE issue_id=? ORDER BY id ASC`
	case CommentDisplayPostgres:
		query = `SELECT uid, teammate FROM comments WHERE issue_id=$1 ORDER BY id ASC`
	default:
		return nil, fmt.Errorf("unsupported comment display SQL dialect %d", dialect)
	}
	rows, err := tx.QueryContext(ctx, query, issueID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	contributions := make(map[string]string)
	for rows.Next() {
		var commentUID string
		var routingTeammate sql.NullString
		if err := rows.Scan(&commentUID, &routingTeammate); err != nil {
			return nil, err
		}
		value, found := display[CommentLookupKey(commentUID)]
		if !found {
			value = CommentDisplayContribution(nil, routingTeammate.String)
		}
		if value != LegacyDisplayContribution(routingTeammate.String) {
			contributions[commentUID] = value
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return contributions, nil
}

func commentDisplayContributionsFromMoveEvent(payload jsontext.Value) map[string]string {
	var event struct {
		Contributions map[string]string `json:"comment_display_contributions"`
	}
	if err := json.Unmarshal(payload, &event); err != nil || len(event.Contributions) == 0 {
		return nil
	}
	contributions := make(map[string]string, len(event.Contributions))
	for commentUID, value := range event.Contributions {
		if commentUID == "" {
			continue
		}
		contributions[CommentLookupKey(commentUID)] = LegacyDisplayContribution(value)
	}
	return contributions
}

// CommentDisplayEventPayload returns a canonical comment event payload for a
// scoped export whose source creation event is outside the export. The explicit
// display value is retained independently of the comment routing teammate.
func CommentDisplayEventPayload(comment CommentExport) (jsontext.Value, error) {
	if comment.AttributedTeammate == nil {
		return nil, fmt.Errorf("comment %q has no display contribution", comment.UID)
	}
	if err := teammate.Validate(*comment.AttributedTeammate); err != nil {
		return nil, fmt.Errorf("comment %q attributed_teammate: %w", comment.UID, err)
	}
	payload, err := json.Marshal(struct {
		ReplyToUID         string  `json:"reply_to_uid,omitempty"`
		ReplyKind          string  `json:"reply_kind,omitempty"`
		CommentUID         string  `json:"comment_uid"`
		Author             string  `json:"author"`
		Teammate           string  `json:"teammate,omitempty"`
		AttributedTeammate *string `json:"attributed_teammate,omitzero"`
		Body               string  `json:"body"`
		CreatedAt          string  `json:"created_at"`
		EditedAt           string  `json:"edited_at,omitempty"`
	}{
		ReplyToUID: comment.ReplyToUID, ReplyKind: comment.ReplyKind,
		CommentUID: comment.UID, Author: comment.Author, Teammate: comment.Teammate,
		AttributedTeammate: comment.AttributedTeammate,
		Body:               comment.Body, CreatedAt: comment.CreatedAt, EditedAt: comment.EditedAt,
	})
	return jsontext.Value(payload), err
}

// HydrateCommentDisplayTx groups comments by owning issue, so a thread never
// repeats a history read for each comment. Missing history uses legacy routing
// data only as a display fallback; the routing fields themselves stay intact.
func HydrateCommentDisplayTx(ctx context.Context, tx *sql.Tx, comments []*Comment, bind func(int) string, dialect CommentDisplaySQLDialect) error {
	byIssue := make(map[int64][]*Comment)
	for _, comment := range comments {
		byIssue[comment.IssueID] = append(byIssue[comment.IssueID], comment)
	}
	for issueID, group := range byIssue {
		display, err := CommentDisplayContributionsTx(ctx, tx, issueID, bind, dialect)
		if err != nil {
			return err
		}
		for _, comment := range group {
			value, found := display[CommentLookupKey(comment.UID)]
			if !found && teammate.Validate(comment.Teammate) == nil {
				value = comment.Teammate
			}
			comment.AttributedTeammate = &value
		}
	}
	return nil
}

func snapshotCommentDisplay(raw jsontext.Value, legacy string) (string, bool) {
	if len(raw) > 0 {
		return displayHandle(raw), true
	}
	if teammate.Validate(legacy) == nil {
		return legacy, false
	}
	return "", false
}

// DisplayContributionJSON encodes a retained display value for a snapshot
// comment. An empty value is kept so suppression survives a restore.
func DisplayContributionJSON(value string) jsontext.Value {
	encoded, err := json.Marshal(value)
	if err != nil {
		return jsontext.Value(`""`)
	}
	return jsontext.Value(encoded)
}

// LegacyDisplayContribution validates a retained explicit legacy teammate.
func LegacyDisplayContribution(value string) string {
	if teammate.Validate(value) != nil {
		return ""
	}
	return value
}

// CommentDisplayContribution uses a present read projection even when empty.
// Absent fields from older daemons can still show their explicit teammate.
func CommentDisplayContribution(retained *string, legacy string) string {
	if retained != nil {
		return LegacyDisplayContribution(*retained)
	}
	return LegacyDisplayContribution(legacy)
}
