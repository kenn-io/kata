package sqlitestore

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strings"

	"go.kenn.io/kata/internal/db"
)

// CreateLink inserts a links row. Distinct error types let the caller emit
// the right wire status without parsing SQLite messages.
func (d *Store) CreateLink(ctx context.Context, p db.CreateLinkParams) (db.Link, error) {
	return retryWrite1(ctx, d, func() (db.Link, error) {
		return d.createLink(ctx, p)
	})
}

func (d *Store) createLink(ctx context.Context, p db.CreateLinkParams) (db.Link, error) {
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return db.Link{}, err
	}
	defer func() { _ = tx.Rollback() }()

	if err := checkLinkEndpointsProjectAccessTx(ctx, tx, p.FromIssueID, p.ToIssueID); err != nil {
		return db.Link{}, err
	}
	if err := ensureRelayLinkBoundaryTx(ctx, tx, p.FromIssueID, p.ToIssueID); err != nil {
		return db.Link{}, err
	}
	res, err := tx.ExecContext(ctx,
		`INSERT INTO links(from_issue_id, to_issue_id, from_issue_uid, to_issue_uid, type, author)
		 VALUES(?, ?, (SELECT uid FROM issues WHERE id = ?), (SELECT uid FROM issues WHERE id = ?), ?, ?)`,
		p.FromIssueID, p.ToIssueID, p.FromIssueID, p.ToIssueID, p.Type, p.Author)
	if err != nil {
		classified := classifyLinkInsertError(err)
		// SQLite may report the partial-parent index violation as a bare
		// `links.from_issue_id` UNIQUE failure, which classifies to
		// ErrParentAlreadySet. For an exact-duplicate parent link the
		// caller-facing semantic is "already linked" (200 no-op), not
		// "different parent set" (409 conflict). Disambiguate by re-querying.
		if errors.Is(classified, db.ErrParentAlreadySet) && p.Type == "parent" {
			if _, lookupErr := linkByEndpoints(ctx, tx, p.FromIssueID, p.ToIssueID, "parent"); lookupErr == nil {
				return db.Link{}, db.ErrLinkExists
			}
		}
		return db.Link{}, classified
	}
	id, err := res.LastInsertId()
	if err != nil {
		return db.Link{}, fmt.Errorf("last insert id: %w", err)
	}
	link, err := linkByID(ctx, tx, id)
	if err != nil {
		return db.Link{}, err
	}
	if err := tx.Commit(); err != nil {
		return db.Link{}, err
	}
	return link, nil
}

// classifyLinkInsertError maps SQLite constraint failures to typed errors so
// the handler can choose the right HTTP status without string-matching.
//
// Order matters: the triple-UNIQUE check must run before the partial-parent
// check because both messages start with "links.from_issue_id". The triple is
// distinguishable by the trailing column list; once that case is rejected,
// any remaining "links.from_issue_id" UNIQUE error must be the partial index
// on (from_issue_id) WHERE type='parent'. modernc.org/sqlite's error text for
// partial-index violations names only the indexed column, not the WHERE
// clause — see TestCreateLink_SecondParentIsErrParentAlreadySet.
func classifyLinkInsertError(err error) error {
	msg := err.Error()
	switch {
	case strings.Contains(msg, "UNIQUE constraint failed: links.from_issue_id, links.to_issue_id, links.type"):
		return db.ErrLinkExists
	case strings.Contains(msg, "UNIQUE constraint failed: links.from_issue_id"):
		return db.ErrParentAlreadySet
	case strings.Contains(msg, "CHECK constraint failed") &&
		strings.Contains(msg, "from_issue_id <> to_issue_id"):
		return db.ErrSelfLink
	}
	return fmt.Errorf("insert link: %w", err)
}

// LinkByID fetches a link by rowid.
func (d *Store) LinkByID(ctx context.Context, id int64) (db.Link, error) {
	return linkByID(ctx, d, id)
}

// LinkByEndpoints fetches the link for a (from, to, type) triple.
func (d *Store) LinkByEndpoints(ctx context.Context, fromIssueID, toIssueID int64, linkType string) (db.Link, error) {
	return linkByEndpoints(ctx, d, fromIssueID, toIssueID, linkType)
}

func linkByID(ctx context.Context, q sqlReader, id int64) (db.Link, error) {
	row := q.QueryRowContext(ctx, linkSelect+` WHERE id = ?`, id)
	return scanLink(row)
}

func linkByEndpoints(ctx context.Context, q sqlReader, fromIssueID, toIssueID int64, linkType string) (db.Link, error) {
	row := q.QueryRowContext(ctx,
		linkSelect+` WHERE from_issue_id = ? AND to_issue_id = ? AND type = ?`,
		fromIssueID, toIssueID, linkType)
	return scanLink(row)
}

// ParentOf returns the parent link for childIssueID (one-parent invariant).
// Returns ErrNotFound when no parent is set.
func (d *Store) ParentOf(ctx context.Context, childIssueID int64) (db.Link, error) {
	row := d.QueryRowContext(ctx,
		linkSelect+` WHERE from_issue_id = ? AND type = 'parent'`,
		childIssueID)
	return scanLink(row)
}

const relationshipChunkSize = labelsByIssuesChunkSize

// ParentShortIDsByIssues returns child issue ID -> parent short_id for
// parent links. Used by the audit handler to render and filter close rows by
// parent ref. Links are project-independent edges (storage v16), so the
// traversal follows endpoints regardless of project.
func (d *Store) ParentShortIDsByIssues(
	ctx context.Context, issueIDs []int64,
) (map[int64]string, error) {
	out := map[int64]string{}
	if len(issueIDs) == 0 {
		return out, nil
	}
	for i := 0; i < len(issueIDs); i += relationshipChunkSize {
		end := min(i+relationshipChunkSize, len(issueIDs))
		placeholders, args := relationshipChunkPlaceholders(issueIDs[i:end])
		query := `SELECT l.from_issue_id, parent.short_id
		          FROM links l
		          JOIN issues child  ON child.id  = l.from_issue_id
		          JOIN issues parent ON parent.id = l.to_issue_id
		          WHERE l.type = 'parent'
		            AND l.from_issue_id IN (` + placeholders + `)
		            AND ` + authorizedLinkPredicate(ctx, "l.", &args)
		rows, err := d.QueryContext(ctx, query, args...)
		if err != nil {
			return nil, fmt.Errorf("parent short ids by issues: %w", err)
		}
		if err := scanParentShortIDs(rows, out); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func scanParentShortIDs(rows *sql.Rows, out map[int64]string) error {
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var childID int64
		var parentShortID string
		if err := rows.Scan(&childID, &parentShortID); err != nil {
			return fmt.Errorf("scan parent short id: %w", err)
		}
		out[childID] = parentShortID
	}
	return rows.Err()
}

// txHasOpenChildren reports whether parentIssueID has any non-deleted,
// non-closed children when run inside the close transaction. The daemon
// handler runs the user-friendly OpenChildrenOf-backed check first; this
// closes the race between that read and the close write by re-checking
// inside the same write transaction. Links are project-independent edges
// (storage v16), so a child in another active project still gates the
// close — but a child whose project is archived is excluded, matching
// OpenChildrenOf so the guard never rejects a close the pre-check allowed.
func txHasOpenChildren(ctx context.Context, tx *sql.Tx, parentIssueID int64) (bool, error) {
	var total int
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*)
		 FROM links l
		 JOIN issues child ON child.id = l.from_issue_id
		 JOIN projects cp ON cp.id = child.project_id
		 WHERE l.type = 'parent'
		   AND l.to_issue_id = ?
		   AND child.status = 'open'
		   AND child.deleted_at IS NULL
		   AND cp.deleted_at IS NULL`,
		parentIssueID).Scan(&total); err != nil {
		return false, fmt.Errorf("open children check: %w", err)
	}
	return total > 0, nil
}

// txParentIdentity returns the parent UID and short_id for childIssueID
// at the moment of the close transaction. UID is the stable identity
// (immutable across project merges and federation reshuffles); short_id
// is the close-time display value. ok=false signals "no parent set" so
// CloseIssue can write empty markers into the payload rather than
// dropping the fields entirely (the audit projection uses field
// presence to distinguish "no parent at close" from "legacy event that
// predates this freezing").
func txParentIdentity(ctx context.Context, tx *sql.Tx, childIssueID int64) (uid, shortID string, ok bool, err error) {
	err = tx.QueryRowContext(ctx,
		`SELECT parent.uid, parent.short_id
		 FROM links l
		 JOIN issues parent ON parent.id = l.to_issue_id
		 WHERE l.from_issue_id = ? AND l.type = 'parent'`,
		childIssueID).Scan(&uid, &shortID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", false, nil
	}
	if err != nil {
		return "", "", false, fmt.Errorf("close-time parent lookup: %w", err)
	}
	return uid, shortID, true, nil
}

// OpenChildrenOf returns up to limit non-deleted, non-closed children of
// parentIssueID, plus the total open-children count. Used by the parent-
// close completeness check: the truncated slice feeds the error listing,
// and the full count drives the "(N more)" suffix. Links are
// project-independent edges (storage v16), so a child in another active
// project is still listed and counted — but a child whose project is
// archived (projects.deleted_at IS NOT NULL) is excluded, so an active
// parent is not blocked from closing by a child hidden behind an archived
// project.
func (d *Store) OpenChildrenOf(
	ctx context.Context, parentIssueID int64, limit int,
) ([]db.Issue, int, error) {
	var total int
	if err := d.QueryRowContext(ctx,
		`SELECT COUNT(*)
		 FROM links l
		 JOIN issues child ON child.id = l.from_issue_id
		 JOIN projects cp ON cp.id = child.project_id
		 WHERE l.type = 'parent'
		   AND l.to_issue_id = ?
		   AND child.status = 'open'
		   AND child.deleted_at IS NULL
		   AND cp.deleted_at IS NULL`,
		parentIssueID).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("open children count: %w", err)
	}
	if total == 0 {
		return nil, 0, nil
	}
	rows, err := d.QueryContext(ctx, issueSelect+`
		JOIN links l ON l.from_issue_id = i.id
		WHERE l.type = 'parent'
		  AND l.to_issue_id = ?
		  AND i.status = 'open'
		  AND i.deleted_at IS NULL
		  AND p.deleted_at IS NULL
		ORDER BY i.created_at ASC
		LIMIT ?`,
		parentIssueID, limit)
	if err != nil {
		return nil, 0, fmt.Errorf("open children: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []db.Issue
	for rows.Next() {
		issue, err := scanIssue(ctx, rows)
		if err != nil {
			return nil, 0, err
		}
		out = append(out, issue)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("iterate open children: %w", err)
	}
	return out, total, nil
}

// ChildrenOfIssue returns direct, non-deleted children for parentIssueID in
// the same order as ListIssues. Links are project-independent edges (storage
// v16), so a child in another active project is still returned — but a child
// whose project is archived (projects.deleted_at IS NOT NULL) is excluded so
// the surface listing matches the archived-project visibility contract.
func (d *Store) ChildrenOfIssue(ctx context.Context, parentIssueID int64) ([]db.Issue, error) {
	args := []any{parentIssueID}
	query := issueSelect + `
		JOIN links l ON l.from_issue_id = i.id
		WHERE l.type = 'parent'
		  AND l.to_issue_id = ?
		  AND ` + authorizedLinkPredicate(ctx, "l.", &args) + `
		  AND i.deleted_at IS NULL
		  AND p.deleted_at IS NULL
		ORDER BY i.updated_at DESC, i.id DESC`
	rows, err := d.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("children of issue: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []db.Issue
	for rows.Next() {
		issue, err := scanIssue(ctx, rows)
		if err != nil {
			return nil, err
		}
		out = append(out, issue)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate children of issue: %w", err)
	}
	return out, nil
}

func relationshipChunkPlaceholders(chunk []int64) (string, []any) {
	placeholders := make([]string, len(chunk))
	args := make([]any, 0, len(chunk))
	for i, id := range chunk {
		placeholders[i] = "?"
		args = append(args, id)
	}
	return strings.Join(placeholders, ","), args
}

// LinksByIssue returns every link involving issueID (either endpoint), ordered
// by id ASC. Used to build the show-issue response and to back the
// list-then-delete flow used by `kata edit --remove-*`.
func (d *Store) LinksByIssue(ctx context.Context, issueID int64) ([]db.Link, error) {
	args := []any{issueID, issueID}
	statement := linkSelect + ` WHERE (from_issue_id = ? OR to_issue_id = ?) AND ` + authorizedLinkPredicate(ctx, "", &args) + ` ORDER BY id ASC`
	rows, err := d.QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, fmt.Errorf("list links: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []db.Link
	for rows.Next() {
		l, err := scanLink(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

// DeleteLinkByID removes a links row. Returns ErrNotFound when no row exists.
func (d *Store) DeleteLinkByID(ctx context.Context, linkID int64) error {
	return d.RetryTransient(ctx, func() error {
		res, err := d.ExecContext(ctx, `DELETE FROM links WHERE id = ?`, linkID)
		if err != nil {
			return fmt.Errorf("delete link: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("delete link rows affected: %w", err)
		}
		if n == 0 {
			return db.ErrNotFound
		}
		return nil
	})
}

const linkSelect = `SELECT id, from_issue_id, from_issue_uid, to_issue_id, to_issue_uid, type, author, created_at FROM links`

func scanLink(r rowScanner) (db.Link, error) {
	var l db.Link
	err := r.Scan(&l.ID, &l.FromIssueID, &l.FromIssueUID, &l.ToIssueID, &l.ToIssueUID, &l.Type, &l.Author, &l.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return db.Link{}, db.ErrNotFound
	}
	if err != nil {
		return db.Link{}, fmt.Errorf("scan link: %w", err)
	}
	return l, nil
}

// CreateLinkAndEvent inserts a link, emits the matching issue.linked event,
// and bumps the URL issue's updated_at — all in one TX. Returns the new link
// and the event row. Typed errors (ErrLinkExists, ErrParentAlreadySet,
// ErrSelfLink) flow up unchanged from the underlying INSERT classification.
//
// The DB-layer methods CreateLinkAndEvent and DeleteLinkAndEvent split "the
// link's storage endpoints" (from_issue_id/to_issue_id, possibly canonicalized
// for related) from "the issue the user acted on" (the URL ref, which
// determines events.issue_id and the updated_at bump).
//
// Used by the daemon's POST /links handler so the link insert and its event
// are atomic — there's no window where the row exists without an event.
//
// Storage endpoints come from p (canonicalized for related when fromID > toID
// at the call site); event attribution comes from ev. For parent/blocks the
// two coincide; for related they may differ when canonicalization swapped.
// linkPeerID returns the endpoint of a requested link that is not the issue
// the mutation was requested on.
func linkPeerID(p db.CreateLinkParams, eventIssueID int64) int64 {
	if p.FromIssueID == eventIssueID {
		return p.ToIssueID
	}
	return p.FromIssueID
}

// CreateLinkAndEvent inserts a relationship, records its event, and touches
// the issue on whose surface the mutation was requested.
func (d *Store) CreateLinkAndEvent(ctx context.Context, p db.CreateLinkParams, ev db.LinkEventParams) (db.Link, db.Event, error) {
	return retryWrite2(ctx, d, func() (db.Link, db.Event, error) {
		return d.createLinkAndEvent(ctx, p, ev)
	})
}

func (d *Store) createLinkAndEvent(ctx context.Context, p db.CreateLinkParams, ev db.LinkEventParams) (db.Link, db.Event, error) {
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return db.Link{}, db.Event{}, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	eventIssue, projectName, err := lookupIssueForEvent(ctx, tx, ev.EventIssueID)
	if err != nil {
		return db.Link{}, db.Event{}, err
	}
	if ev.IfMatchRev != nil && *ev.IfMatchRev != eventIssue.Revision {
		return db.Link{}, db.Event{}, &db.RevisionConflictError{CurrentRevision: eventIssue.Revision}
	}
	if err := checkLinkEndpointsProjectAccessTx(ctx, tx, p.FromIssueID, p.ToIssueID); err != nil {
		return db.Link{}, db.Event{}, err
	}
	requestedActor := strings.TrimSpace(ev.Actor)
	if requestedActor == "" {
		requestedActor = p.Author
	}
	effectiveActor, err := d.effectiveLocalMutationActorTx(ctx, tx, eventIssue.ProjectID, requestedActor)
	if err != nil {
		return db.Link{}, db.Event{}, err
	}
	p.Author = effectiveActor
	ev.Actor = effectiveActor

	if p.Type == "parent" {
		// Same in-tx cycle guard as the edit path: FromIssueID is the child,
		// ToIssueID is the prospective parent. Rejects an insert that would
		// close a parent loop (#1 → #2 → #1), including chains spanning
		// projects (storage v16 links are project-independent edges).
		if err := assertNoParentCycleTx(ctx, tx, p.FromIssueID, p.ToIssueID); err != nil {
			return db.Link{}, db.Event{}, err
		}
	}
	// The peer of the event issue is the add-side target; its project must
	// still be live at commit time.
	if err := requireAddableLinkTargetTx(ctx, tx, linkPeerID(p, ev.EventIssueID)); err != nil {
		return db.Link{}, db.Event{}, err
	}

	if err := ensureRelayLinkBoundaryTx(ctx, tx, p.FromIssueID, p.ToIssueID); err != nil {
		return db.Link{}, db.Event{}, err
	}
	res, err := tx.ExecContext(ctx,
		`INSERT INTO links(from_issue_id, to_issue_id, from_issue_uid, to_issue_uid, type, author)
		 VALUES(?, ?, (SELECT uid FROM issues WHERE id = ?), (SELECT uid FROM issues WHERE id = ?), ?, ?)`,
		p.FromIssueID, p.ToIssueID, p.FromIssueID, p.ToIssueID, p.Type, p.Author)
	if err != nil {
		classified := classifyLinkInsertError(err)
		// Same exact-duplicate-parent disambiguation as the non-TX CreateLink:
		// the partial-parent UNIQUE index produces the same error text whether
		// it's a different parent (409) or the exact same parent (200 no-op).
		// Re-query to tell them apart inside the same TX.
		if errors.Is(classified, db.ErrParentAlreadySet) && p.Type == "parent" {
			var n int
			qErr := tx.QueryRowContext(ctx,
				`SELECT 1 FROM links WHERE from_issue_id = ? AND to_issue_id = ? AND type = ?`,
				p.FromIssueID, p.ToIssueID, p.Type).Scan(&n)
			if qErr == nil {
				return db.Link{}, db.Event{}, db.ErrLinkExists
			}
		}
		return db.Link{}, db.Event{}, classified
	}
	linkID, err := res.LastInsertId()
	if err != nil {
		return db.Link{}, db.Event{}, fmt.Errorf("last insert id: %w", err)
	}

	// related_issue_id is the OTHER endpoint of the link (not the URL issue).
	// When the URL issue is one of the link's endpoints, pick the opposite;
	// otherwise default to the link's to_issue_id.
	relatedID := p.ToIssueID
	if relatedID == ev.EventIssueID {
		relatedID = p.FromIssueID
	}
	ts := nowTimestamp()
	payload, err := json.Marshal(map[string]any{
		"link_id":       linkID,
		"type":          p.Type,
		"from_short_id": ev.FromShortID,
		"from_uid":      ev.FromUID,
		"to_short_id":   ev.ToShortID,
		"to_uid":        ev.ToUID,
		"updated_at":    ts,
	})
	if err != nil {
		return db.Link{}, db.Event{}, fmt.Errorf("marshal link payload: %w", err)
	}
	evt, err := d.insertEventTx(ctx, tx, eventInsert{
		ProjectID:      eventIssue.ProjectID,
		ProjectName:    projectName,
		IssueID:        &ev.EventIssueID,
		RelatedIssueID: &relatedID,
		Type:           ev.EventType,
		Actor:          ev.Actor,
		Payload:        string(payload),
	})
	if err != nil {
		return db.Link{}, db.Event{}, err
	}

	if _, err := tx.ExecContext(ctx,
		`UPDATE issues SET updated_at = ?, revision = revision + 1 WHERE id = ?`,
		ts, ev.EventIssueID); err != nil {
		return db.Link{}, db.Event{}, fmt.Errorf("touch issue: %w", err)
	}
	if relatedID != ev.EventIssueID {
		if _, err := tx.ExecContext(ctx,
			`UPDATE issues SET revision = revision + 1 WHERE id = ?`,
			relatedID); err != nil {
			return db.Link{}, db.Event{}, fmt.Errorf("bump link peer revision: %w", err)
		}
	}

	// Re-fetch the inserted row INSIDE the TX so a post-commit failure
	// (context cancellation, concurrent deletion) can't leave the caller with
	// a 500 after the mutation has already committed.
	link, err := scanLink(tx.QueryRowContext(ctx, linkSelect+` WHERE id = ?`, linkID))
	if err != nil {
		return db.Link{}, db.Event{}, fmt.Errorf("re-fetch link inside tx: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return db.Link{}, db.Event{}, fmt.Errorf("commit: %w", err)
	}
	return link, evt, nil
}

// DeleteLinkAndEvent deletes a link and emits the matching issue.unlinked
// event in one TX. The link to delete comes from the link argument; event
// attribution (events.issue_id, updated_at bump, payload
// from_short_id/to_short_id/uid) comes from ev. Returns ErrNotFound if the
// link is already gone — caller maps to 200 no-op envelope per spec §4.5.
func (d *Store) DeleteLinkAndEvent(ctx context.Context, link db.Link, ev db.LinkEventParams) (db.Event, error) {
	return retryWrite1(ctx, d, func() (db.Event, error) {
		return d.deleteLinkAndEvent(ctx, link, ev)
	})
}

func (d *Store) deleteLinkAndEvent(ctx context.Context, link db.Link, ev db.LinkEventParams) (db.Event, error) {
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return db.Event{}, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	eventIssue, projectName, err := lookupIssueForEvent(ctx, tx, ev.EventIssueID)
	if err != nil {
		return db.Event{}, err
	}
	if ev.IfMatchRev != nil && *ev.IfMatchRev != eventIssue.Revision {
		return db.Event{}, &db.RevisionConflictError{CurrentRevision: eventIssue.Revision}
	}
	if err := checkLinkEndpointsProjectAccessTx(ctx, tx, link.FromIssueID, link.ToIssueID); err != nil {
		return db.Event{}, err
	}

	res, err := tx.ExecContext(ctx, `DELETE FROM links WHERE id = ?`, link.ID)
	if err != nil {
		return db.Event{}, fmt.Errorf("delete link: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return db.Event{}, fmt.Errorf("delete link rows affected: %w", err)
	}
	if n == 0 {
		return db.Event{}, db.ErrNotFound
	}
	relatedID := link.ToIssueID
	if relatedID == ev.EventIssueID {
		relatedID = link.FromIssueID
	}
	ts := nowTimestamp()
	payload, err := json.Marshal(map[string]any{
		"link_id":       link.ID,
		"type":          link.Type,
		"from_short_id": ev.FromShortID,
		"from_uid":      ev.FromUID,
		"to_short_id":   ev.ToShortID,
		"to_uid":        ev.ToUID,
		"link_from_uid": link.FromIssueUID,
		"link_to_uid":   link.ToIssueUID,
		"updated_at":    ts,
	})
	if err != nil {
		return db.Event{}, fmt.Errorf("marshal unlink payload: %w", err)
	}
	evt, err := d.insertEventTx(ctx, tx, eventInsert{
		ProjectID:      eventIssue.ProjectID,
		ProjectName:    projectName,
		IssueID:        &ev.EventIssueID,
		RelatedIssueID: &relatedID,
		Type:           ev.EventType,
		Actor:          ev.Actor,
		Payload:        string(payload),
	})
	if err != nil {
		return db.Event{}, err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE issues SET updated_at = ?, revision = revision + 1 WHERE id = ?`,
		ts, ev.EventIssueID); err != nil {
		return db.Event{}, fmt.Errorf("touch issue: %w", err)
	}
	if relatedID != ev.EventIssueID {
		if _, err := tx.ExecContext(ctx,
			`UPDATE issues SET revision = revision + 1 WHERE id = ?`,
			relatedID); err != nil {
			return db.Event{}, fmt.Errorf("bump link peer revision: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return db.Event{}, fmt.Errorf("commit: %w", err)
	}
	return evt, nil
}

// VerifyMissingLinkIfMatch atomically checks that issueID is active, writable,
// and still at ifMatchRev while linkID does not exist.
func (d *Store) VerifyMissingLinkIfMatch(
	ctx context.Context,
	issueID, linkID, ifMatchRev int64,
) (db.Issue, error) {
	return retryWrite1(ctx, d, func() (db.Issue, error) {
		tx, err := d.BeginTx(ctx, nil)
		if err != nil {
			return db.Issue{}, fmt.Errorf("begin: %w", err)
		}
		defer func() { _ = tx.Rollback() }()

		current, _, err := lookupIssueForEvent(ctx, tx, issueID)
		if err != nil {
			return db.Issue{}, err
		}
		if current.Revision != ifMatchRev {
			return db.Issue{}, &db.RevisionConflictError{CurrentRevision: current.Revision}
		}
		var existing int64
		err = tx.QueryRowContext(ctx, `SELECT id FROM links WHERE id = ?`, linkID).Scan(&existing)
		if err == nil {
			return db.Issue{}, db.ErrLinkExists
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return db.Issue{}, fmt.Errorf("check missing link: %w", err)
		}
		if err := tx.Commit(); err != nil {
			return db.Issue{}, fmt.Errorf("commit: %w", err)
		}
		return current, nil
	})
}
