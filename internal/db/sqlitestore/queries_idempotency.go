package sqlitestore

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/similarity"
)

// sqliteTimeFormat matches the schema's strftime('%Y-%m-%dT%H:%M:%fZ', ...)
// (3 fractional-second digits, UTC). Both sides must use the same width for
// SQLite's lexicographic string comparison on created_at to be correct.
const sqliteTimeFormat = "2006-01-02T15:04:05.000Z"

// sqliteCommentTimeFormat preserves provider precision in a fixed-width UTC
// representation. Comment ordering normalizes millisecond local timestamps to
// this width before comparing them.
const sqliteCommentTimeFormat = "2006-01-02T15:04:05.000000000Z"

// Fingerprint returns the lowercase hex SHA-256 of the canonical concatenation
// of (title, body, owner, sorted labels, sorted links, priority) per spec §3.6.
// The fingerprint is order-independent for labels and links: both are sorted
// before hashing. Owner is canonicalized as "" when nil or empty. Labels are
// alphabetized. Links are sorted by (type, to_number).
//
// Canonical byte layout (the input to SHA-256):
//
//	title=<canonical-title>\nbody=<canonical-body>\nowner=<canonical-owner>\nlabels=<csv-of-sorted-labels>\nlinks=<canonical-json>
//
// When priority is non-nil, an extra "\npriority=<N>" line is appended after
// the links line. Nil priority emits no priority line so the canonical layout
// matches pre-priority fingerprints byte-for-byte; existing idempotency events
// stored against the five-line layout continue to match.
//
// where canonical-* applies similarity.Canonical (NFC + trim + collapse internal
// whitespace, case preserved). Cross-language clients reproducing this must use
// the same line layout, sort labels alphabetically, sort links by
// (type, to_number), and emit links as the JSON shape
// `[{"type":"…","other_number":N},…]`.
//
// Label-charset assumption: labels are constrained at the API layer to
// `[a-z0-9._:-]` (see the labels CHECK constraint in schema.sql), so the `,`
// separator can never collide with a label byte. Bypassing API validation
// before calling Fingerprint may break this contract.
func Fingerprint(title, body string, owner *string, labels []string, links []db.InitialLink, priority *int64) string {
	return fingerprintCore(title, body, owner, labels, dedupeLinks(links), priority)
}

// FingerprintLegacy reproduces the pre-kata#1 hashing layout that did NOT
// dedupe links before sort + serialize. Lookup paths compute both forms so
// idempotency events written before the dedupe-in-Fingerprint change still
// match a retry under the new code. New writes always use Fingerprint
// (deduped); FingerprintLegacy is read-only at the lookup boundary.
func FingerprintLegacy(title, body string, owner *string, labels []string, links []db.InitialLink, priority *int64) string {
	// Pass links through unchanged so the canonical form preserves any
	// duplicate / Incoming=true entries the caller emitted at create time.
	return fingerprintCore(title, body, owner, labels, append([]db.InitialLink(nil), links...), priority)
}

func fingerprintCore(title, body string, owner *string, labels []string, sortedLinks []db.InitialLink, priority *int64) string {
	ownerStr := ""
	if owner != nil {
		ownerStr = *owner
	}
	sortedLabels := append([]string(nil), labels...)
	sort.Strings(sortedLabels)
	sort.Slice(sortedLinks, func(i, j int) bool {
		if sortedLinks[i].Type != sortedLinks[j].Type {
			return sortedLinks[i].Type < sortedLinks[j].Type
		}
		if sortedLinks[i].ToNumber != sortedLinks[j].ToNumber {
			return sortedLinks[i].ToNumber < sortedLinks[j].ToNumber
		}
		// Incoming is part of the sort key because (blocks, N, false) and
		// (blocks, N, true) describe distinct requests (--blocks vs
		// --blocked-by). Without this discriminator, retried creates with
		// the same idempotency key but flipped direction would silently
		// reuse the wrong issue.
		return !sortedLinks[i].Incoming && sortedLinks[j].Incoming
	})
	// Use a fixed JSON form for the links portion so cross-language clients
	// can reproduce the same bytes. Each entry is {"type":"…","other_number":N}
	// per spec §3.6, plus an optional "incoming":true tail when the link is
	// inverse-direction (blocked_by). incoming=false uses omitempty so
	// pre-Incoming fingerprints continue to match byte-for-byte for the
	// common outgoing case.
	type linkRec struct {
		Type        string `json:"type"`
		OtherNumber int64  `json:"other_number"`
		Incoming    bool   `json:"incoming,omitzero"`
	}
	linkRecs := make([]linkRec, 0, len(sortedLinks))
	for _, l := range sortedLinks {
		linkRecs = append(linkRecs, linkRec{Type: l.Type, OtherNumber: l.ToNumber, Incoming: l.Incoming})
	}
	linksJSON, _ := json.Marshal(linkRecs) // never errors on this shape

	var b strings.Builder
	b.WriteString("title=")
	b.WriteString(similarity.Canonical(title))
	b.WriteString("\nbody=")
	b.WriteString(similarity.Canonical(body))
	b.WriteString("\nowner=")
	b.WriteString(similarity.Canonical(ownerStr))
	b.WriteString("\nlabels=")
	b.WriteString(strings.Join(sortedLabels, ","))
	b.WriteString("\nlinks=")
	b.WriteString(similarity.Canonical(string(linksJSON)))
	if priority != nil {
		fmt.Fprintf(&b, "\npriority=%d", *priority)
	}

	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:])
}

// LookupIdempotency searches `events` for an `issue.created` row in the given
// project whose payload's `idempotency_key` equals key and whose created_at is
// at-or-after `since`. Returns nil when no match. Uses the partial index
// idx_events_idempotency declared in 0001_init.sql.
func (d *Store) LookupIdempotency(ctx context.Context, projectID int64, key string, since time.Time) (*db.IdempotencyMatch, error) {
	return d.LookupIssueMutationIdempotency(ctx, projectID, "issue.created", key, since)
}

// LookupIssueMutationIdempotency finds the newest recent issue event of the
// requested type carrying key. It accepts only the event types that
// db.IdempotentMutationTypeLiteral lists.
func (d *Store) LookupIssueMutationIdempotency(
	ctx context.Context, projectID int64, eventType, key string, since time.Time,
) (*db.IdempotencyMatch, error) {
	return d.lookupIssueMutationIdempotency(ctx, "e.project_id", projectID, eventType, key, since)
}

// LookupIssueMutationIdempotencyByIssue finds a receipt regardless of which
// project the issue belonged to when the mutation committed.
func (d *Store) LookupIssueMutationIdempotencyByIssue(
	ctx context.Context, issueUID, eventType, key string, since time.Time,
) (*db.IdempotencyMatch, error) {
	return d.lookupIssueMutationIdempotency(ctx, "e.issue_uid", issueUID, eventType, key, since)
}

// issueMutationIdempotencyQuery selects the newest keyed receipt of one event
// type within a scope. scopeColumn is supplied only by the two fixed internal
// wrappers above. The event type is written into the statement rather than
// bound, so the planner can prove the partial-index predicate: the
// project-scoped form reads idx_events_idempotency for issue.created and
// idx_events_close_idempotency for issue.closed, and a new key does not read
// the project's whole history.
func issueMutationIdempotencyQuery(scopeColumn, eventType string) (string, error) {
	typeLiteral, err := db.IdempotentMutationTypeLiteral(eventType)
	if err != nil {
		return "", err
	}
	return `
		SELECT e.id, e.uid, e.origin_instance_uid, e.project_id, p.uid, e.project_name,
		       e.issue_id, e.issue_uid,
		       e.related_issue_id, e.related_issue_uid, e.type, e.actor, e.payload,
		       e.hlc_physical_ms, e.hlc_counter, e.content_hash, e.created_at,
		       json_extract(e.payload, '$.idempotency_fingerprint')
		FROM events e
		JOIN projects p ON p.id = e.project_id
		WHERE e.type = ` + typeLiteral + `
		  AND ` + scopeColumn + ` = ?
		  AND json_extract(e.payload, '$.idempotency_key') = ?
		  AND e.created_at >= ?
		ORDER BY e.id DESC
		LIMIT 1`, nil
}

func (d *Store) lookupIssueMutationIdempotency(
	ctx context.Context, scopeColumn string, scopeValue any, eventType, key string, since time.Time,
) (*db.IdempotencyMatch, error) {
	q, err := issueMutationIdempotencyQuery(scopeColumn, eventType)
	if err != nil {
		return nil, err
	}
	row := d.QueryRowContext(ctx, q, scopeValue, key, since.UTC().Format(sqliteTimeFormat))

	var (
		evt db.Event
		fp  sql.NullString
	)
	err = row.Scan(&evt.ID, &evt.UID, &evt.OriginInstanceUID, &evt.ProjectID, &evt.ProjectUID, &evt.ProjectName,
		&evt.IssueID, &evt.IssueUID, &evt.RelatedIssueID, &evt.RelatedIssueUID, &evt.Type, &evt.Actor,
		&evt.Payload, &evt.HLCPhysicalMS, &evt.HLCCounter, &evt.ContentHash, &evt.CreatedAt, &fp)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("lookup issue mutation idempotency: %w", err)
	}
	if evt.IssueID == nil {
		// Defensive: an issue.created event without an issue_id is malformed.
		return nil, fmt.Errorf("issue mutation idempotency match has no issue_id")
	}
	// Carveout (spec §6): idempotency-key collision detection sees the issue
	// even if it has been soft-deleted, so it can report the right mismatch.
	// IssueByID returns rows regardless of deleted_at, matching that intent.
	issue, err := d.IssueByID(ctx, *evt.IssueID)
	if err != nil {
		return nil, fmt.Errorf("issue mutation idempotency match issue: %w", err)
	}
	return &db.IdempotencyMatch{
		IssueID:      issue.ID,
		IssueUID:     issue.UID,
		IssueShortID: issue.ShortID,
		Fingerprint:  fp.String,
		Event:        evt,
	}, nil
}

// LookupCommentIdempotency finds the newest recent issue.commented event on
// issueUID carrying key and returns the comment that event created.
func (d *Store) LookupCommentIdempotency(
	ctx context.Context, issueUID, key string, since time.Time,
) (*db.CommentIdempotencyMatch, error) {
	tx, err := d.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	receipt, err := db.LookupCommentReuseReceipt(ctx, tx, issueUID, key, since)
	if err != nil {
		return nil, err
	}
	if receipt != nil {
		comment, err := scanComment(tx.QueryRowContext(ctx,
			`SELECT `+commentColumns+` FROM comments WHERE uid = ? AND issue_id = (SELECT id FROM issues WHERE uid = ?)`, receipt.CommentUID, issueUID))
		if err != nil {
			return nil, fmt.Errorf("comment reuse receipt comment: %w", err)
		}
		if err := db.HydrateCommentDisplays(ctx, tx.QueryContext, []*db.Comment{&comment}, func(int) string { return "?" }, db.SQLiteCommentUIDExpr); err != nil {
			return nil, err
		}
		if err := tx.Commit(); err != nil {
			return nil, err
		}
		return &db.CommentIdempotencyMatch{Comment: comment, IssueUID: issueUID, Fingerprint: receipt.Fingerprint}, nil
	}
	const q = `
		SELECT e.id, e.uid, e.origin_instance_uid, e.project_id, p.uid, e.project_name,
		       e.issue_id, e.issue_uid,
		       e.related_issue_id, e.related_issue_uid, e.type, e.actor, e.payload,
		       e.hlc_physical_ms, e.hlc_counter, e.content_hash, e.created_at
		FROM events e
		JOIN projects p ON p.id = e.project_id
		WHERE e.type = 'issue.commented'
		  AND e.issue_uid = ?
		  AND json_extract(e.payload, '$.idempotency_key') = ?
		  AND e.created_at >= ?
		ORDER BY e.id DESC
		LIMIT 1`
	row := tx.QueryRowContext(ctx, q, issueUID, key, since.UTC().Format(sqliteTimeFormat))

	var evt db.Event
	err = row.Scan(&evt.ID, &evt.UID, &evt.OriginInstanceUID, &evt.ProjectID, &evt.ProjectUID, &evt.ProjectName,
		&evt.IssueID, &evt.IssueUID, &evt.RelatedIssueID, &evt.RelatedIssueUID, &evt.Type, &evt.Actor,
		&evt.Payload, &evt.HLCPhysicalMS, &evt.HLCCounter, &evt.ContentHash, &evt.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("lookup comment idempotency: %w", err)
	}
	if evt.IssueID == nil || evt.IssueUID == nil {
		return nil, fmt.Errorf("comment idempotency match has no issue identity")
	}
	var payload struct {
		CommentUID  string `json:"comment_uid"`
		Fingerprint string `json:"idempotency_fingerprint"`
	}
	if err := json.Unmarshal([]byte(evt.Payload), &payload); err != nil {
		return nil, fmt.Errorf("decode comment idempotency payload: %w", err)
	}
	comment, err := scanComment(tx.QueryRowContext(ctx,
		`SELECT `+commentColumns+` FROM comments WHERE issue_id = ? AND uid = ?`,
		*evt.IssueID, payload.CommentUID,
	))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("comment idempotency match comment: %w", db.ErrNotFound)
	}
	if err != nil {
		return nil, fmt.Errorf("comment idempotency match comment: %w", err)
	}
	if err := db.HydrateCommentDisplays(ctx, tx.QueryContext, []*db.Comment{&comment}, func(int) string { return "?" }, db.SQLiteCommentUIDExpr); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &db.CommentIdempotencyMatch{
		Comment: comment, IssueUID: *evt.IssueUID,
		Fingerprint: payload.Fingerprint, Event: evt,
	}, nil
}
