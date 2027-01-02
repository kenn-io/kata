package sqlitestore

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/crondb"
	"go.kenn.io/kata/internal/db/feddb"
	"go.kenn.io/kata/internal/metadata"
	"go.kenn.io/kata/internal/teammate"
	"go.kenn.io/kata/internal/transcript"
	katauid "go.kenn.io/kata/internal/uid"
)

// composeCreateMetadata validates the initial metadata map against
// metadata.IssueRegistry and marshals it into a canonical JSON object for the
// issues.metadata column. Reserved keys go through their type validator;
// unknown keys pass opaquely (mirrors PatchIssueMetadata). A JSON null value
// is rejected — at creation there is nothing to clear, so null is a caller
// error rather than a delete. An absent/empty map yields '{}' so the schema
// default behavior is preserved.
func composeCreateMetadata(in map[string]jsontext.Value) (jsontext.Value, error) {
	if len(in) == 0 {
		return jsontext.Value(`{}`), nil
	}
	m := make(map[string]jsontext.Value, len(in))
	for key, raw := range in {
		if err := metadata.ValidateCreateValue(metadata.IssueRegistry, key, raw); err != nil {
			return nil, fmt.Errorf("metadata %q: %w", key, err)
		}
		m[key] = raw
	}
	blob, err := json.Marshal(m)
	if err != nil {
		return nil, fmt.Errorf("marshal create metadata: %w", err)
	}
	return blob, nil
}

// CreateProject inserts a new projects row.
func (d *Store) CreateProject(ctx context.Context, name string) (db.Project, error) {
	project, _, err := d.CreateProjectAndEvent(ctx, name, db.SystemActor)
	return project, err
}

// CreateProjectAndEvent inserts a project and returns its committed event.
func (d *Store) CreateProjectAndEvent(ctx context.Context, name, actor string) (db.Project, db.Event, error) {
	if actor == "" {
		actor = db.SystemActor
	}
	if name == db.SystemProjectName {
		return db.Project{}, db.Event{}, fmt.Errorf("create project: reserved project name %q", name)
	}
	projectUID, err := katauid.New()
	if err != nil {
		return db.Project{}, db.Event{}, fmt.Errorf("generate project uid: %w", err)
	}
	return retryWrite2(ctx, d, func() (db.Project, db.Event, error) {
		return d.createProjectWithUID(ctx, name, projectUID, actor)
	})
}

// CreateProjectWithUID inserts a project with a caller-supplied stable UID.
// Live local callers should use CreateProject; federation replica setup uses
// this to make the local spoke project carry the hub project UID.
func (d *Store) CreateProjectWithUID(ctx context.Context, name, projectUID string) (db.Project, error) {
	project, _, err := d.CreateProjectWithUIDAndEvent(ctx, name, projectUID, db.SystemActor)
	return project, err
}

// CreateProjectWithUIDAndEvent inserts a stable-UID project and returns its committed event.
func (d *Store) CreateProjectWithUIDAndEvent(ctx context.Context, name, projectUID, actor string) (db.Project, db.Event, error) {
	if actor == "" {
		actor = db.SystemActor
	}
	return retryWrite2(ctx, d, func() (db.Project, db.Event, error) {
		return d.createProjectWithUID(ctx, name, projectUID, actor)
	})
}

func (d *Store) createProjectWithUID(ctx context.Context, name, projectUID, actor string) (db.Project, db.Event, error) {
	if projectUID == db.SystemProjectUID {
		return db.Project{}, db.Event{}, fmt.Errorf("create project: reserved project uid %q", projectUID)
	}
	if !katauid.Valid(projectUID) {
		return db.Project{}, db.Event{}, fmt.Errorf("invalid project uid %q", projectUID)
	}
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return db.Project{}, db.Event{}, err
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(ctx,
		`INSERT INTO projects(uid, name) VALUES(?, ?)`, projectUID, name)
	if err != nil {
		return db.Project{}, db.Event{}, fmt.Errorf("insert project: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return db.Project{}, db.Event{}, fmt.Errorf("last id: %w", err)
	}
	project, err := projectByIDTx(ctx, tx, id)
	if err != nil {
		return db.Project{}, db.Event{}, err
	}
	payload, err := json.Marshal(struct {
		Name string `json:"name"`
	}{Name: project.Name})
	if err != nil {
		return db.Project{}, db.Event{}, fmt.Errorf("marshal project created event: %w", err)
	}
	event, err := d.insertEventTx(ctx, tx, eventInsert{
		ProjectID: project.ID, ProjectUID: project.UID, ProjectName: project.Name,
		Type: "project.created", Actor: actor, Payload: string(payload),
	})
	if err != nil {
		return db.Project{}, db.Event{}, err
	}
	if err := bumpProjectAccess(ctx, tx); err != nil {
		return db.Project{}, db.Event{}, fmt.Errorf("advance project access revision after project creation: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return db.Project{}, db.Event{}, err
	}
	return project, event, nil
}

func attachLocalInbox(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, p db.Project, err error) (db.Project, error) {
	if err != nil {
		return db.Project{}, err
	}
	inboxUID, err := db.EffectiveInboxProjectUID(ctx, q, false)
	if err != nil {
		return db.Project{}, err
	}
	db.OverlayLocalInboxMetadata(&p, inboxUID)
	return p, nil
}

// ProjectByID fetches one project by its rowid. Archived (deleted_at != NULL)
// projects are returned as-is so callers like the merge / restore paths can
// see them; surface-level callers (HTTP handlers, CLI) inspect DeletedAt
// themselves.
func (d *Store) ProjectByID(ctx context.Context, id int64) (db.Project, error) {
	row := d.QueryRowContext(ctx, projectSelectWithInbox+` WHERE id = ?`, id)
	return hideSystemProject(scanProjectWithInbox(row))
}

func projectByIDTx(ctx context.Context, tx *sql.Tx, id int64) (db.Project, error) {
	row := tx.QueryRowContext(ctx, projectSelect+` WHERE id = ?`, id)
	return hideSystemProject(scanProject(row))
}

// ProjectByName fetches one project by its UNIQUE name. Archived projects are
// excluded — resolve flow uses this and an archived project must look gone
// from the active surface. Callers needing the row even when archived can
// follow up with ProjectByNameIncludingArchived.
func (d *Store) ProjectByName(ctx context.Context, name string) (db.Project, error) {
	row := d.QueryRowContext(ctx,
		projectSelectWithInbox+` WHERE name = ? AND deleted_at IS NULL`, name)
	return hideSystemProject(scanProjectWithInbox(row))
}

// ProjectByNameIncludingArchived returns the project even when archived.
// Used by error-message paths that want to distinguish "no project at all"
// from "project was archived".
func (d *Store) ProjectByNameIncludingArchived(ctx context.Context, name string) (db.Project, error) {
	row := d.QueryRowContext(ctx, projectSelectWithInbox+` WHERE name = ?`, name)
	return hideSystemProject(scanProjectWithInbox(row))
}

// ProjectByUID fetches one project by its stable UID. Archived
// (deleted_at != NULL) projects are returned as-is so callers can decide
// how to surface the archived state; surface-level handlers should
// inspect DeletedAt themselves. Returns ErrNotFound when no row matches.
func (d *Store) ProjectByUID(ctx context.Context, uid string) (db.Project, error) {
	row := d.QueryRowContext(ctx, projectSelectWithInbox+` WHERE uid = ?`, uid)
	return hideSystemProject(scanProjectWithInbox(row))
}

// ProjectByUIDTx resolves a project on the caller's transaction.
func (d *Store) ProjectByUIDTx(ctx context.Context, tx db.Transaction, uid string) (db.Project, error) {
	return hideSystemProject(scanProjectWithInbox(tx.QueryRowContext(ctx, projectSelectWithInbox+` WHERE uid = ?`, uid)))
}

// HardDeleteProject permanently removes a project row by id and returns the
// reset cursor reserved for its deleted lifecycle events. It exists for the
// init-race orphan-cleanup path (a freshly created project whose alias attach
// then failed); it is NOT the user-facing archival path (see RemoveProject).
func (d *Store) HardDeleteProject(ctx context.Context, id int64) (int64, error) {
	var resetID int64
	err := d.RetryTransient(ctx, func() error {
		var err error
		resetID, err = d.hardDeleteProject(ctx, id)
		return err
	})
	return resetID, err
}

// IsFederationRetainedProject reports whether a project is a retained placeholder.
func (d *Store) IsFederationRetainedProject(ctx context.Context, uid string) (bool, error) {
	return feddb.IsFederationRetainedProject(ctx, d, uid)
}

// projectNameError names a taken project name in place of the raw constraint
// error. projects.name is the only UNIQUE column a rename writes.
func projectNameError(err error) error {
	if isUniqueConstraint(err) {
		return db.ErrProjectNameExists
	}
	return err
}

// RenameProject updates a project's canonical name without changing aliases or
// issue numbering.
func (d *Store) RenameProject(ctx context.Context, id int64, name string) (db.Project, error) {
	project, _, _, err := d.RenameProjectAndEvent(ctx, id, name, db.SystemActor)
	return project, err
}

// RenameProjectAndEvent renames a project and returns its committed event.
func (d *Store) RenameProjectAndEvent(ctx context.Context, id int64, name, actor string) (db.Project, *db.Event, bool, error) {
	if actor == "" {
		actor = db.SystemActor
	}
	return retryWrite3(ctx, d, func() (db.Project, *db.Event, bool, error) {
		return d.renameProject(ctx, id, name, actor)
	})
}

func (d *Store) renameProject(ctx context.Context, id int64, name, actor string) (db.Project, *db.Event, bool, error) {
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return db.Project{}, nil, false, err
	}
	defer func() { _ = tx.Rollback() }()

	current, err := projectByIDTx(ctx, tx, id)
	if err != nil {
		return db.Project{}, nil, false, err
	}
	if current.Name == name {
		current, err = attachLocalInbox(ctx, tx, current, nil)
		if err != nil {
			return db.Project{}, nil, false, err
		}
		if err := tx.Commit(); err != nil {
			return db.Project{}, nil, false, err
		}
		return current, nil, false, nil
	}
	res, err := tx.ExecContext(ctx, `UPDATE projects SET name = ? WHERE id = ?`, name, id)
	if err != nil {
		return db.Project{}, nil, false, fmt.Errorf("rename project: %w", projectNameError(err))
	}
	n, err := res.RowsAffected()
	if err != nil {
		return db.Project{}, nil, false, fmt.Errorf("rename project rows affected: %w", err)
	}
	if n == 0 {
		return db.Project{}, nil, false, db.ErrNotFound
	}
	project, err := projectByIDTx(ctx, tx, id)
	if err != nil {
		return db.Project{}, nil, false, err
	}
	payload, err := json.Marshal(struct {
		From string `json:"from"`
		To   string `json:"to"`
	}{From: current.Name, To: project.Name})
	if err != nil {
		return db.Project{}, nil, false, fmt.Errorf("marshal project renamed event: %w", err)
	}
	event, err := d.insertEventTx(ctx, tx, eventInsert{
		ProjectID: project.ID, ProjectUID: project.UID, ProjectName: project.Name,
		Type: "project.renamed", Actor: actor, Payload: string(payload),
	})
	if err != nil {
		return db.Project{}, nil, false, err
	}
	project, err = attachLocalInbox(ctx, tx, project, nil)
	if err != nil {
		return db.Project{}, nil, false, err
	}
	if err := tx.Commit(); err != nil {
		return db.Project{}, nil, false, err
	}
	return project, &event, true, nil
}

// ListProjects returns every active project ordered by id ASC. Archived
// projects (deleted_at != NULL) are excluded; callers needing them too can
// use ListProjectsIncludingArchived.
func (d *Store) ListProjects(ctx context.Context) ([]db.Project, error) {
	return listProjects(ctx, d.QueryContext, false)
}

// ListProjectsIncludingArchived returns every project including archived
// rows. Used by surfaces that want to render archived state explicitly
// (e.g. operator inspection or restore tooling).
func (d *Store) ListProjectsIncludingArchived(ctx context.Context) ([]db.Project, error) {
	return listProjects(ctx, d.QueryContext, true)
}

// ListProjectsIncludingArchivedTx returns every project including archived
// rows on the caller's transaction.
func (d *Store) ListProjectsIncludingArchivedTx(ctx context.Context, tx db.Transaction) ([]db.Project, error) {
	return listProjects(ctx, tx.QueryContext, true)
}

func listProjects(ctx context.Context, queryContext func(context.Context, string, ...any) (*sql.Rows, error), includeArchived bool) ([]db.Project, error) {
	q := projectSelectWithInbox
	if !includeArchived {
		q += ` WHERE deleted_at IS NULL AND name <> ?`
	} else {
		q += ` WHERE name <> ?`
	}
	args := []any{db.SystemProjectName}
	q += " AND " + authorizedProjectPredicate(ctx, "uid", &args)
	q += ` ORDER BY id ASC`
	rows, err := queryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("list projects: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []db.Project
	for rows.Next() {
		p, err := scanProjectWithInbox(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

const batchProjectStatsSQL = `
SELECT
  p.id,
  (SELECT count(*) FROM issues i WHERE i.project_id = p.id AND i.status = 'open' AND i.deleted_at IS NULL),
  (SELECT count(*) FROM issues i WHERE i.project_id = p.id AND i.status = 'closed' AND i.deleted_at IS NULL),
  (SELECT e.created_at FROM events e WHERE e.id = (SELECT max(m.id) FROM events m WHERE m.project_id = p.id))
FROM projects p
WHERE p.deleted_at IS NULL AND p.name <> ?
ORDER BY p.id`

// BatchProjectStats returns aggregate stats for every active project, including
// projects with zero issues or events. Correlated per-project subqueries cannot
// multiply issue rows by event rows and inflate counts (spec §6.1).
// LastEventAt follows the newest event by id, as in readUIProjectStats.
func (d *Store) BatchProjectStats(ctx context.Context) (map[int64]db.ProjectStats, error) {
	rows, err := d.QueryContext(ctx, batchProjectStatsSQL, db.SystemProjectName)
	if err != nil {
		return nil, fmt.Errorf("batch project stats: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := map[int64]db.ProjectStats{}
	for rows.Next() {
		var (
			id     int64
			open   int
			closed int
			ts     sql.NullString
		)
		if err := rows.Scan(&id, &open, &closed, &ts); err != nil {
			return nil, fmt.Errorf("scan project stats: %w", err)
		}
		s := db.ProjectStats{Open: open, Closed: closed}
		if ts.Valid {
			t, err := parseSQLiteTimestamp(ts.String)
			if err != nil {
				return nil, fmt.Errorf("parse last_event_at %q: %w", ts.String, err)
			}
			t = t.UTC()
			s.LastEventAt = &t
		}
		out[id] = s
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("rows: %w", err)
	}
	return out, nil
}

// BatchProjectAliases returns aliases for every active, authorized project,
// grouped by project ID in creation order.
func (d *Store) BatchProjectAliases(ctx context.Context) (map[int64][]db.ProjectAlias, error) {
	q := `SELECT a.id, a.project_id, a.alias_identity, a.alias_kind, a.created_at ` +
		`FROM project_aliases a ` +
		`JOIN projects p ON p.id = a.project_id ` +
		`WHERE p.deleted_at IS NULL AND p.name <> ?`
	args := []any{db.SystemProjectName}
	q += " AND " + authorizedProjectPredicate(ctx, "p.uid", &args)
	q += ` ORDER BY a.project_id ASC, a.id ASC`
	rows, err := d.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("batch project aliases: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := map[int64][]db.ProjectAlias{}
	for rows.Next() {
		a, err := scanAlias(rows)
		if err != nil {
			return nil, err
		}
		out[a.ProjectID] = append(out[a.ProjectID], a)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("rows: %w", err)
	}
	return out, nil
}

// parseSQLiteTimestamp parses a TIMESTAMP-typed column value returned as a
// driver string. The current schema's strftime('%Y-%m-%dT%H:%M:%fZ','now')
// produces RFC3339 with millisecond precision and a 'Z' zone, but databases
// imported from older snapshots may carry SQLite's other supported text
// layouts: bare ("YYYY-MM-DD HH:MM:SS[.SSS]") or zoned with an explicit
// offset suffix (matching jsonl.parseExportTime). Fall through the layouts
// in order; surface the original error when none match so a corrupt value
// still returns an actionable wrap.
func parseSQLiteTimestamp(s string) (time.Time, error) {
	layouts := []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02 15:04:05.999999999-07:00",
		"2006-01-02 15:04:05.999999999",
		"2006-01-02 15:04:05",
	}
	var firstErr error
	for _, layout := range layouts {
		t, err := time.Parse(layout, s)
		if err == nil {
			return t, nil
		}
		if firstErr == nil {
			firstErr = err
		}
	}
	return time.Time{}, firstErr
}

// AttachAlias inserts a project_aliases row.
func (d *Store) AttachAlias(ctx context.Context, projectID int64, identity, kind string) (db.ProjectAlias, error) {
	return retryWrite1(ctx, d, func() (db.ProjectAlias, error) {
		return d.attachAlias(ctx, projectID, identity, kind)
	})
}

func (d *Store) attachAlias(ctx context.Context, projectID int64, identity, kind string) (db.ProjectAlias, error) {
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return db.ProjectAlias{}, err
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(ctx,
		`INSERT INTO project_aliases(project_id, alias_identity, alias_kind)
		 VALUES(?, ?, ?)`, projectID, identity, kind)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE constraint failed: project_aliases.alias_identity") {
			return db.ProjectAlias{}, db.ErrAliasExists
		}
		return db.ProjectAlias{}, fmt.Errorf("insert alias: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return db.ProjectAlias{}, err
	}
	alias, err := aliasByIDTx(ctx, tx, id)
	if err != nil {
		return db.ProjectAlias{}, err
	}
	if err := tx.Commit(); err != nil {
		return db.ProjectAlias{}, err
	}
	return alias, nil
}

// AliasByIdentity returns the alias for a given alias_identity.
func (d *Store) AliasByIdentity(ctx context.Context, identity string) (db.ProjectAlias, error) {
	row := d.QueryRowContext(ctx, aliasSelect+` WHERE alias_identity = ?`, identity)
	return scanAlias(row)
}

// AliasByID returns the project_aliases row with the given id.
func (d *Store) AliasByID(ctx context.Context, id int64) (db.ProjectAlias, error) {
	row := d.QueryRowContext(ctx, aliasSelect+` WHERE id = ?`, id)
	return scanAlias(row)
}

func aliasByIDTx(ctx context.Context, tx *sql.Tx, id int64) (db.ProjectAlias, error) {
	row := tx.QueryRowContext(ctx, aliasSelect+` WHERE id = ?`, id)
	return scanAlias(row)
}

// ReassignAlias moves an existing alias row to a different project.
func (d *Store) ReassignAlias(ctx context.Context, aliasID, projectID int64) error {
	return d.RetryTransient(ctx, func() error {
		_, err := d.ExecContext(ctx,
			`UPDATE project_aliases
			 SET project_id = ?
			 WHERE id = ?`,
			projectID, aliasID)
		return err
	})
}

// ProjectAliases returns every alias attached to a project ordered by id ASC.
func (d *Store) ProjectAliases(ctx context.Context, projectID int64) ([]db.ProjectAlias, error) {
	rows, err := d.QueryContext(ctx, aliasSelect+` WHERE project_id = ? ORDER BY id ASC`, projectID)
	if err != nil {
		return nil, fmt.Errorf("list aliases: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []db.ProjectAlias
	for rows.Next() {
		a, err := scanAlias(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// projectSelect is the canonical SELECT list for projects rows.
const projectSelect = `SELECT id, uid, name, metadata, revision, created_at, deleted_at FROM projects`

var projectSelectWithInbox = `SELECT id, uid, name, metadata, revision, created_at, deleted_at, ` + db.EffectiveInboxProjectUIDSubquery(false) + ` FROM projects`

// rowScanner is the subset of *sql.Row / *sql.Rows used by scan helpers.
type rowScanner interface {
	Scan(...any) error
}

func scanProject(r rowScanner) (db.Project, error) {
	var p db.Project
	err := r.Scan(&p.ID, &p.UID, &p.Name, &p.Metadata, &p.Revision, &p.CreatedAt, &p.DeletedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return db.Project{}, db.ErrNotFound
	}
	if err != nil {
		return db.Project{}, fmt.Errorf("scan project: %w", err)
	}
	return p, nil
}

func scanProjectWithInbox(r rowScanner) (db.Project, error) {
	var p db.Project
	var inboxUID string
	err := r.Scan(&p.ID, &p.UID, &p.Name, &p.Metadata, &p.Revision, &p.CreatedAt, &p.DeletedAt, &inboxUID)
	if errors.Is(err, sql.ErrNoRows) {
		return db.Project{}, db.ErrNotFound
	}
	if err != nil {
		return db.Project{}, fmt.Errorf("scan project: %w", err)
	}
	db.OverlayLocalInboxMetadata(&p, inboxUID)
	return p, nil
}

// aliasSelect is the canonical SELECT list for project_aliases rows.
const aliasSelect = `SELECT id, project_id, alias_identity, alias_kind, created_at FROM project_aliases`

func scanAlias(r rowScanner) (db.ProjectAlias, error) {
	var a db.ProjectAlias
	err := r.Scan(&a.ID, &a.ProjectID, &a.AliasIdentity, &a.AliasKind, &a.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return db.ProjectAlias{}, db.ErrNotFound
	}
	if err != nil {
		return db.ProjectAlias{}, fmt.Errorf("scan alias: %w", err)
	}
	return a, nil
}

// CreateIssue inserts an issue, applies optional initial labels/links/owner,
// and appends a single issue.created event whose payload describes the initial
// state. All mutation steps and the returned row's read run in one TX, so the
// caller sees exactly what its authorized transaction committed.
func (d *Store) CreateIssue(ctx context.Context, p db.CreateIssueParams) (db.Issue, db.Event, error) {
	var issue db.Issue
	var evt db.Event
	err := d.RetryTransient(ctx, func() error {
		var err error
		issue, evt, err = d.createIssue(ctx, p)
		return err
	})
	if err != nil {
		return db.Issue{}, db.Event{}, err
	}
	return issue, evt, nil
}

func (d *Store) createIssue(ctx context.Context, p db.CreateIssueParams) (db.Issue, db.Event, error) {
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return db.Issue{}, db.Event{}, err
	}
	defer func() { _ = tx.Rollback() }()
	id, event, err := d.createIssueTx(ctx, tx, p)
	if err != nil {
		return db.Issue{}, db.Event{}, err
	}
	issue, err := issueByIDTx(ctx, tx, id)
	if err != nil {
		return db.Issue{}, db.Event{}, err
	}
	if err := tx.Commit(); err != nil {
		return db.Issue{}, db.Event{}, err
	}
	return issue, event, nil
}

func (d *Store) createIssueTx(ctx context.Context, tx *sql.Tx, p db.CreateIssueParams) (int64, db.Event, error) {
	if err := crondb.CheckRecurringMetadataWrite(ctx, p.Metadata); err != nil {
		return 0, db.Event{}, err
	}
	// Normalize: a non-nil pointer to "" is treated as no owner. The payload
	// already drops empty owner via omitempty; making the DB column NULL keeps
	// the two views consistent and matches the unassigned semantic.
	owner := p.Owner
	if owner != nil && *owner == "" {
		owner = nil
	}

	// Dedupe links by (type, to_number) before validation so the validation
	// switch still rejects bad types and downstream insertion + payload both
	// reflect the same deduped slice.
	links := dedupeLinks(p.Links)

	// Link types are validated client-side (small fixed set) so a bad type
	// returns immediately without opening a transaction. Label charset is
	// validated server-side via classifyLabelInsertError because mirroring
	// the schema's GLOB pattern in Go would risk drift; a bad label rolls
	// back the whole TX, which is acceptable for an all-or-nothing create.
	for _, l := range links {
		switch l.Type {
		case "parent":
			if l.Incoming {
				// No inverse parent direction is exposed: a child-side link
				// is filed from the child's POV via type=parent. Reject the
				// nonsensical "this issue is the parent of N" form rather
				// than silently swap directions.
				return 0, db.Event{}, db.ErrInitialLinkInvalidType
			}
		case "blocks", "related":
		default:
			return 0, db.Event{}, db.ErrInitialLinkInvalidType
		}
	}

	// Validate + compose the initial metadata blob before opening a tx. A bad
	// key/value never starts a transaction, mirroring PatchIssueMetadata.
	// JSON null is rejected here: at creation there is nothing to clear, so a
	// null value is a caller error rather than a delete.
	metadataBlob, err := composeCreateMetadata(p.Metadata)
	if err != nil {
		return 0, db.Event{}, err
	}

	var (
		projectName string
		projectUID  string
	)
	if err := tx.QueryRowContext(ctx,
		`SELECT name, uid FROM projects WHERE id = ? AND deleted_at IS NULL`, p.ProjectID).
		Scan(&projectName, &projectUID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, db.Event{}, db.ErrNotFound
		}
		return 0, db.Event{}, fmt.Errorf("lookup project for create: %w", err)
	}
	if err := ensureProjectWritableTx(ctx, tx, p.ProjectID); err != nil {
		return 0, db.Event{}, err
	}
	p.Author, err = d.effectiveLocalMutationActorTx(ctx, tx, p.ProjectID, p.Author)
	if err != nil {
		return 0, db.Event{}, err
	}

	issueUID := p.UID
	if issueUID == "" {
		issueUID, err = katauid.New()
		if err != nil {
			return 0, db.Event{}, fmt.Errorf("generate issue uid: %w", err)
		}
	} else if !katauid.Valid(issueUID) {
		return 0, db.Event{}, fmt.Errorf("invalid issue uid %q", issueUID)
	}

	shortID, err := resolveShortID(ctx, tx, p.ProjectID, issueUID, p.ShortIDOverride)
	if err != nil {
		return 0, db.Event{}, err
	}
	createdAt := time.Now().UTC().Format(sqliteTimeFormat)

	// Insert issue + optional owner/priority/metadata columns in one statement.
	res, err := tx.ExecContext(ctx,
		`INSERT INTO issues(uid, project_id, short_id, title, body, author, owner, priority, metadata, created_at, updated_at)
		 VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		issueUID, p.ProjectID, shortID, p.Title, p.Body, p.Author, owner, p.Priority, string(metadataBlob), createdAt, createdAt)
	if err != nil {
		return 0, db.Event{}, fmt.Errorf("insert issue: %w", err)
	}
	issueID, err := res.LastInsertId()
	if err != nil {
		return 0, db.Event{}, err
	}

	// Initial labels — dedupe (preserve first occurrence), then alphabetize
	// for stable payload + storage order.
	labels := dedupeStrings(p.Labels)
	sortStrings(labels)
	for _, label := range labels {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO issue_labels(issue_id, label, author) VALUES(?, ?, ?)`,
			issueID, label, p.Author); err != nil {
			return 0, db.Event{}, classifyLabelInsertError(err)
		}
	}

	// Initial links — resolve to_number → (to_issue_id, to_issue_uid,
	// to_issue_short_id), excluding soft-deleted targets. Targets may live
	// in any project (links span projects since storage v16); the daemon
	// resolves refs and gates archived peer projects before calling in, so
	// this is the in-tx existence and project-liveness re-check. We surface
	// typed errors rather than letting a constraint failure propagate. The
	// peer UID and short_id are captured here and folded into the
	// issue.created event payload: UID is canonical, short_id is the
	// rendered display value (spec §11).
	resolvedTargets := make([]createdLinkTarget, 0, len(links))
	linkedTargetIDs := make([]int64, 0, len(links))
	for _, l := range links {
		var (
			toIssueID       int64
			toIssueUID      string
			toIssueShortID  string
			toProjectUID    string
			toProjectName   string
			projectArchived bool
		)
		err := tx.QueryRowContext(ctx,
			`SELECT i.id, i.uid, i.short_id, p.uid, p.name, p.deleted_at IS NOT NULL
			   FROM issues i
			   JOIN projects p ON p.id = i.project_id
			  WHERE i.id = ? AND i.deleted_at IS NULL`,
			l.ToNumber).Scan(&toIssueID, &toIssueUID, &toIssueShortID, &toProjectUID, &toProjectName, &projectArchived)
		if errors.Is(err, sql.ErrNoRows) {
			return 0, db.Event{}, db.ErrInitialLinkTargetNotFound
		}
		if err != nil {
			return 0, db.Event{}, fmt.Errorf("resolve initial link target: %w", err)
		}
		if l.ExpectedProjectUID != "" && toProjectUID != l.ExpectedProjectUID {
			return 0, db.Event{}, db.ErrInitialLinkTargetNotFound
		}
		if err := db.CheckProjectAccessTransaction(ctx, tx, toProjectUID); err != nil {
			return 0, db.Event{}, err
		}
		if projectArchived {
			return 0, db.Event{}, &db.LinkTargetArchivedError{Number: toIssueID, ShortID: toIssueShortID, Project: toProjectName}
		}
		resolvedTargets = append(resolvedTargets, createdLinkTarget{UID: toIssueUID, ShortID: toIssueShortID})
		// Canonical ordering is a storage concern: the payload reports the
		// peer's stable identity (UID + short_id), not a numeric ref.
		if err := ensureRelayLinkBoundaryTx(ctx, tx, issueID, toIssueID); err != nil {
			return 0, db.Event{}, err
		}
		fromID, toID := issueID, toIssueID
		if l.Incoming && l.Type == "blocks" {
			// "this issue is blocked by N" → link runs FROM N TO new issue.
			fromID, toID = toIssueID, issueID
		}
		if l.Type == "related" && fromID > toID {
			fromID, toID = toID, fromID
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO links(from_issue_id, to_issue_id, from_issue_uid, to_issue_uid, type, author)
			 VALUES(?, ?, (SELECT uid FROM issues WHERE id = ?), (SELECT uid FROM issues WHERE id = ?), ?, ?)`,
			fromID, toID, fromID, toID, l.Type, p.Author); err != nil {
			return 0, db.Event{}, classifyLinkInsertError(err)
		}
		linkedTargetIDs = append(linkedTargetIDs, toIssueID)
	}
	if err := bumpIssueRevisionsTx(ctx, tx, linkedTargetIDs); err != nil {
		return 0, db.Event{}, err
	}

	payload, err := buildIssueCreatedPayload(db.IssueDocumentPayload{
		UID:                    issueUID,
		ShortID:                shortID,
		Title:                  p.Title,
		Body:                   p.Body,
		Author:                 p.Author,
		Owner:                  owner,
		Priority:               p.Priority,
		Status:                 "open",
		Metadata:               metadataBlob,
		Labels:                 labels,
		Links:                  createdLinkPayloads(links, resolvedTargets, p.Author),
		CreatedAt:              createdAt,
		IdempotencyKey:         p.IdempotencyKey,
		IdempotencyFingerprint: p.IdempotencyFingerprint,
	})
	if err != nil {
		return 0, db.Event{}, err
	}

	evt, err := d.insertEventTx(ctx, tx, eventInsert{
		ProjectID:   p.ProjectID,
		ProjectUID:  projectUID,
		ProjectName: projectName,
		IssueID:     &issueID,
		IssueUID:    &issueUID,
		Type:        "issue.created",
		Actor:       p.Author,
		Payload:     payload,
	})
	if err != nil {
		return 0, db.Event{}, err
	}

	return issueID, evt, nil
}

// createdLinkTarget captures the (uid, short_id) pair for one resolved
// initial-link peer. The pair is folded into the issue.created event
// payload (spec §11): UIDs are canonical, short_ids are display snapshots.
type createdLinkTarget struct {
	UID     string
	ShortID string
}

func createdLinkPayloads(links []db.InitialLink, targets []createdLinkTarget, author string) []db.IssueDocumentLink {
	if len(links) == 0 {
		return nil
	}
	out := make([]db.IssueDocumentLink, 0, len(links))
	for i, l := range links {
		var t createdLinkTarget
		if i < len(targets) {
			t = targets[i]
		}
		out = append(out, db.IssueDocumentLink{
			Type:       l.Type,
			ToShortID:  t.ShortID,
			ToIssueUID: t.UID,
			Incoming:   l.Incoming,
			Author:     author,
		})
	}
	return out
}

func buildIssueCreatedPayload(p db.IssueDocumentPayload) (string, error) {
	if len(p.Metadata) == 0 {
		p.Metadata = jsontext.Value(`{}`)
	}
	bs, err := json.Marshal(p)
	if err != nil {
		return "", fmt.Errorf("marshal issue.created payload: %w", err)
	}
	return string(bs), nil
}

func formatOptionalSQLiteTime(t *time.Time) *string {
	if t == nil {
		return nil
	}
	v := t.UTC().Format(sqliteTimeFormat)
	return &v
}

func dedupeStrings(in []string) []string {
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if _, ok := seen[s]; ok {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	return out
}

// dedupeLinks removes repeated (type, to_number, incoming) entries while
// preserving first-occurrence order. Used by CreateIssue to avoid hitting
// the schema's links UNIQUE on duplicate initial links and to keep the
// issue.created event payload aligned with what was actually inserted.
//
// Incoming is part of the key because (type=blocks, to=5, incoming=false)
// and (type=blocks, to=5, incoming=true) describe distinct links: the new
// issue blocking #5 vs. the new issue being blocked by #5.
//
// For type=related the link is symmetric and canonical-ordered by storage,
// so an inbound and outbound entry for the same target produce the same
// row. We normalize Incoming → false for related entries before keying so
// (related, 5, false) and (related, 5, true) collapse to one — without
// this, the second insert would hit the schema's UNIQUE and surface as
// a 500 instead of the documented no-op.
func dedupeLinks(in []db.InitialLink) []db.InitialLink {
	type key struct {
		Type     string
		ToNumber int64
		Incoming bool
	}
	seen := make(map[key]struct{}, len(in))
	out := make([]db.InitialLink, 0, len(in))
	for _, l := range in {
		normalized := l
		if l.Type == "related" {
			normalized.Incoming = false
		}
		k := key{Type: normalized.Type, ToNumber: normalized.ToNumber, Incoming: normalized.Incoming}
		if _, ok := seen[k]; ok {
			continue
		}
		seen[k] = struct{}{}
		out = append(out, normalized)
	}
	return out
}

func sortStrings(in []string) {
	sort.Strings(in)
}

// IssueByID fetches an issue by rowid. Includes soft-deleted rows; callers
// that want only live issues must filter on the returned issue's DeletedAt.
// (The destructive ladder and the idempotency-deleted path both need to see
// soft-deleted rows, which is why the filter isn't pushed into the query.)
func (d *Store) IssueByID(ctx context.Context, id int64) (db.Issue, error) {
	args := []any{id}
	query := issueSelect + ` WHERE i.id=? AND ` + authorizedIssuePredicate(ctx, "i.project_id", &args)
	row := d.QueryRowContext(ctx, query, args...)
	return scanIssue(ctx, row)
}

func issueByIDTx(ctx context.Context, tx *sql.Tx, id int64) (db.Issue, error) {
	row := tx.QueryRowContext(ctx, issueSelect+` WHERE i.id = ?`, id)
	return scanIssue(ctx, row)
}

// IssueByShortID resolves a project-scoped short_id. Soft-deleted issues are
// returned only when include == IncludeDeletedYes (spec §6: used by restore,
// idempotent re-delete, purge confirmation, and idempotency-key collision
// detection). Returns ErrNotFound when no row matches the filter.
func (d *Store) IssueByShortID(ctx context.Context, projectID int64, shortID string, include db.IncludeDeleted) (db.Issue, error) {
	q := issueSelect + ` WHERE i.project_id = ? AND i.short_id = ?`
	if include == db.IncludeDeletedNo {
		q += ` AND i.deleted_at IS NULL`
	}
	args := []any{projectID, shortID}
	q += " AND " + authorizedIssuePredicate(ctx, "i.project_id", &args)
	row := d.QueryRowContext(ctx, q, args...)
	issue, err := scanIssue(ctx, row)
	if !errors.Is(err, db.ErrNotFound) {
		return issue, err
	}
	uid, err := db.MovedIssueUID(ctx, d, projectID, shortID, false)
	if err != nil {
		return db.Issue{}, err
	}
	return d.IssueByUID(ctx, uid, include)
}

// IssueByUID fetches an issue by stable UID. Soft-deleted rows are returned
// only when include == IncludeDeletedYes (spec §6 carveout, matching
// IssueByShortID). Returns ErrNotFound when no row matches the filter.
func (d *Store) IssueByUID(ctx context.Context, issueUID string, include db.IncludeDeleted) (db.Issue, error) {
	q := issueSelect + ` WHERE i.uid = ?`
	if include == db.IncludeDeletedNo {
		q += ` AND i.deleted_at IS NULL`
	}
	args := []any{issueUID}
	q += " AND " + authorizedIssuePredicate(ctx, "i.project_id", &args)
	row := d.QueryRowContext(ctx, q, args...)
	return scanIssue(ctx, row)
}

// IssuesByUIDs applies IssueByUID's filters to a batch, keyed by UID.
func (d *Store) IssuesByUIDs(ctx context.Context, issueUIDs []string, include db.IncludeDeleted) (map[string]db.Issue, error) {
	out := make(map[string]db.Issue, len(issueUIDs))
	const chunk = 500
	for start := 0; start < len(issueUIDs); start += chunk {
		slice := issueUIDs[start:min(start+chunk, len(issueUIDs))]
		q, args := issuesByUIDsQuery(ctx, slice, include)
		if err := d.scanIssuesByUID(ctx, out, q, args); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func issuesByUIDsQuery(ctx context.Context, issueUIDs []string, include db.IncludeDeleted) (string, []any) {
	args := make([]any, 0, len(issueUIDs))
	for _, uid := range issueUIDs {
		args = append(args, uid)
	}
	q := issueSelect + ` WHERE i.uid IN (` + strings.TrimSuffix(strings.Repeat("?,", len(issueUIDs)), ",") + `)`
	if include == db.IncludeDeletedNo {
		q += ` AND i.deleted_at IS NULL`
	}
	// Keep SQLite on the UID index instead of scanning the authorized project for each batch.
	q += " AND " + authorizedIssuePredicate(ctx, "+i.project_id", &args)
	return q, args
}

func (d *Store) scanIssuesByUID(ctx context.Context, out map[string]db.Issue, q string, args []any) error {
	rows, err := d.QueryContext(ctx, q, args...)
	if err != nil {
		return fmt.Errorf("issues by uids: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		issue, err := scanIssue(ctx, rows)
		if err != nil {
			return err
		}
		out[issue.UID] = issue
	}
	return rows.Err()
}

// IssueQualifiersByUIDs resolves each requested issue UID to its current
// project (id + name) and short_id, across ALL projects — UIDs are
// globally unique, so no project scope is applied. UIDs that don't
// resolve (purged or never existed) are omitted from the result. Used by
// the audit projection to map a close-time parent UID to the parent's
// CURRENT short_id (stable across project-merge collision reshuffles) and
// to its owning project so a foreign parent renders qualified
// ("project#short_id") rather than as an ambiguous bare suffix.
func (d *Store) IssueQualifiersByUIDs(
	ctx context.Context, uids []string,
) (map[string]db.IssueQualifier, error) {
	out := map[string]db.IssueQualifier{}
	if len(uids) == 0 {
		return out, nil
	}
	const chunk = 500
	for i := 0; i < len(uids); i += chunk {
		end := min(i+chunk, len(uids))
		slice := uids[i:end]
		placeholders := make([]string, len(slice))
		args := make([]any, 0, len(slice))
		for j, u := range slice {
			placeholders[j] = "?"
			args = append(args, u)
		}
		q := `SELECT i.uid, i.project_id, p.name, i.short_id
		      FROM issues i JOIN projects p ON p.id = i.project_id
		      WHERE i.uid IN (` + strings.Join(placeholders, ",") + `)`
		rows, err := d.QueryContext(ctx, q, args...)
		if err != nil {
			return nil, fmt.Errorf("issue qualifiers by uids: %w", err)
		}
		for rows.Next() {
			var uid string
			var qual db.IssueQualifier
			if err := rows.Scan(&uid, &qual.ProjectID, &qual.ProjectName, &qual.ShortID); err != nil {
				_ = rows.Close()
				return nil, fmt.Errorf("scan issue qualifier by uid: %w", err)
			}
			out[uid] = qual
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("iterate issue qualifiers by uids: %w", err)
		}
		_ = rows.Close()
	}
	return out, nil
}

// IssueUIDPrefixMatch returns issues whose UID starts with prefix, ordered by
// UID for deterministic ambiguity reporting. Soft-deleted rows are returned
// only when include == IncludeDeletedYes (spec §6 carveout, matching
// IssueByUID).
func (d *Store) IssueUIDPrefixMatch(ctx context.Context, prefix string, limit int, include db.IncludeDeleted) ([]db.Issue, error) {
	if limit <= 0 {
		limit = 20
	}
	q := issueSelect + ` WHERE i.uid LIKE ?`
	args := []any{prefix + "%"}
	if _, restricted := db.AuthorizedProjects(ctx); restricted {
		// Bound each project's candidates before combining the authorized projects.
		q = `SELECT ` + issueColumns + ` FROM projects p JOIN issues i ON i.id IN (
SELECT candidate.id FROM issues candidate WHERE candidate.project_id = p.id AND candidate.uid LIKE ?`
		if include == db.IncludeDeletedNo {
			q += ` AND candidate.deleted_at IS NULL`
		}
		q += ` ORDER BY candidate.uid COLLATE NOCASE, candidate.uid LIMIT ?) WHERE `
		args = append(args, limit)
		q += authorizedProjectPredicate(ctx, "p.uid", &args)
	} else if include == db.IncludeDeletedNo {
		q += ` AND i.deleted_at IS NULL`
	}
	q += ` ORDER BY i.uid COLLATE NOCASE, i.uid LIMIT ?`
	args = append(args, limit)
	rows, err := d.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("issue uid prefix match: %w", err)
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
	return out, rows.Err()
}

func buildListIssuesQuery(ctx context.Context, p db.ListIssuesParams, count bool) (string, []any) {
	var q strings.Builder
	selection := issueSelect
	if count {
		selection = `SELECT COUNT(*) FROM issues i JOIN projects p ON p.id = i.project_id`
	}
	q.WriteString(selection + ` WHERE i.project_id = ? AND i.deleted_at IS NULL`)
	args := []any{p.ProjectID}
	appendAllowedIssueIDsSQLite(&q, &args, p.AllowedIssueIDs)
	q.WriteString(" AND " + authorizedIssuePredicate(ctx, "i.project_id", &args))
	appendIssueScopeSQLite(&q, &args, p.IssueScope)
	if p.ExactTitle != "" {
		q.WriteString(` AND i.title = ? COLLATE BINARY`)
		args = append(args, p.ExactTitle)
	}
	if p.Status != "" {
		q.WriteString(` AND i.status = ?`)
		args = append(args, p.Status)
	}
	if p.PriorityUnset {
		q.WriteString(` AND i.priority IS NULL`)
	}
	if p.Priority != nil {
		q.WriteString(` AND i.priority = ?`)
		args = append(args, *p.Priority)
	}
	if p.MaxPriority != nil {
		q.WriteString(` AND i.priority IS NOT NULL AND i.priority <= ?`)
		args = append(args, *p.MaxPriority)
	}
	// Apply owner filters
	if p.Unowned {
		q.WriteString(` AND i.owner IS NULL`)
	} else if p.Owner != "" {
		q.WriteString(` AND i.owner = ?`)
		args = append(args, p.Owner)
	}
	// Apply label filters (must have ALL these labels)
	for _, label := range p.Labels {
		q.WriteString(` AND EXISTS (SELECT 1 FROM issue_labels il WHERE il.issue_id = i.id AND il.label = ?)`)
		args = append(args, strings.ToLower(label))
	}
	// Apply exclude label filters (must NOT have any of these labels)
	for _, label := range p.ExcludeLabels {
		q.WriteString(` AND NOT EXISTS (SELECT 1 FROM issue_labels il WHERE il.issue_id = i.id AND il.label = ?)`)
		args = append(args, strings.ToLower(label))
	}
	// Apply metadata filters (AND logic). Each predicate iterates only the
	// top-level keys of the metadata object via json_each, so a flat dotted
	// key (e.g. "work.branch") is compared as a literal key and never
	// traverses into a nested object like {"work":{"branch":...}}. The key is
	// a bound parameter, so there is no path syntax and no injection surface.
	// Equality targets string-valued keys (the common conventions case):
	// json_each.value yields the JSON string's text, matched against the raw
	// bound value.
	for _, mf := range p.Meta {
		if mf.HasValue {
			q.WriteString(` AND EXISTS (SELECT 1 FROM json_each(i.metadata) je WHERE je.key = ? AND je.value = ?)`)
			args = append(args, mf.Key, mf.Value)
		} else {
			q.WriteString(` AND EXISTS (SELECT 1 FROM json_each(i.metadata) je WHERE je.key = ?)`)
			args = append(args, mf.Key)
		}
	}
	if count {
		return q.String(), args
	}
	if p.After != nil {
		op := "<"
		if p.OldestFirst {
			op = ">"
		}
		key := creationKeySQL("i")
		// The inclusive bound lets SQLite seek while the OR preserves ties.
		fmt.Fprintf(&q, " AND %s %s= ? AND (%s %s ? OR (%s = ? AND i.id %s ?))", key, op, key, op, key, op)
		stamp := p.After.CreatedAt.UTC().Format(creationCursorTimeFormat)
		args = append(args, stamp, stamp, stamp, p.After.ID)
	}

	if p.ShortestBodyFirst {
		q.WriteString(" ORDER BY length(i.body), i.id")
	} else if p.OldestFirst {
		q.WriteString(" ORDER BY " + creationKeySQL("i") + " ASC, i.id ASC")
	} else if p.CreatedFirst {
		q.WriteString(" ORDER BY " + creationKeySQL("i") + " DESC, i.id DESC")
	} else {
		q.WriteString(` ORDER BY i.updated_at DESC, i.id DESC`)
	}
	if p.Limit > 0 {
		fmt.Fprintf(&q, ` LIMIT %d`, p.Limit)
	}
	return q.String(), args
}

// ListIssues returns active issues matching the project filters and requested order.
func (d *Store) ListIssues(ctx context.Context, p db.ListIssuesParams) ([]db.Issue, error) {
	query, args := buildListIssuesQuery(ctx, p, false)
	rows, err := d.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list issues: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []db.Issue
	for rows.Next() {
		i, err := scanIssue(ctx, rows)
		if err != nil {
			return nil, err
		}
		out = append(out, i)
	}
	return out, rows.Err()
}

// CountIssues counts matching project issues independently of the cursor and limit.
func (d *Store) CountIssues(ctx context.Context, p db.ListIssuesParams) (int64, error) {
	query, args := buildListIssuesQuery(ctx, p, true)
	var total int64
	err := d.QueryRowContext(ctx, query, args...).Scan(&total)
	return total, err
}

func buildListAllIssuesQuery(ctx context.Context, p db.ListAllIssuesParams, count bool) (string, []any) {
	var q strings.Builder
	selection := issueSelect
	if count {
		selection = `SELECT COUNT(*) FROM issues i JOIN projects p ON p.id = i.project_id`
	}
	q.WriteString(selection + ` WHERE i.deleted_at IS NULL AND p.deleted_at IS NULL`)
	var args []any
	appendAllowedIssueIDsSQLite(&q, &args, p.AllowedIssueIDs)
	q.WriteString(" AND " + authorizedIssuePredicate(ctx, "i.project_id", &args))
	appendIssueScopeSQLite(&q, &args, p.IssueScope)
	if p.AllowedProjectIDs != nil {
		if len(p.AllowedProjectIDs) == 0 {
			q.WriteString(` AND 0=1`)
		} else {
			q.WriteString(` AND i.project_id IN (`)
			for i, id := range p.AllowedProjectIDs {
				if i > 0 {
					q.WriteString(",")
				}
				q.WriteString("?")
				args = append(args, id)
			}
			q.WriteString(")")
		}
	}

	if p.ProjectID > 0 {
		q.WriteString(` AND i.project_id = ?`)
		args = append(args, p.ProjectID)
	}
	if p.Status != "" {
		q.WriteString(` AND i.status = ?`)
		args = append(args, p.Status)
	}
	if p.PriorityUnset {
		q.WriteString(` AND i.priority IS NULL`)
	}
	if p.Priority != nil {
		q.WriteString(` AND i.priority = ?`)
		args = append(args, *p.Priority)
	}
	if p.MaxPriority != nil {
		q.WriteString(` AND i.priority IS NOT NULL AND i.priority <= ?`)
		args = append(args, *p.MaxPriority)
	}
	if p.Unowned {
		q.WriteString(` AND i.owner IS NULL`)
	} else if p.Owner != "" {
		q.WriteString(` AND i.owner = ?`)
		args = append(args, p.Owner)
	}
	for _, label := range p.Labels {
		q.WriteString(` AND EXISTS (SELECT 1 FROM issue_labels il WHERE il.issue_id = i.id AND il.label = ?)`)
		args = append(args, strings.ToLower(label))
	}
	for _, label := range p.ExcludeLabels {
		q.WriteString(` AND NOT EXISTS (SELECT 1 FROM issue_labels il WHERE il.issue_id = i.id AND il.label = ?)`)
		args = append(args, strings.ToLower(label))
	}
	for _, mf := range p.Meta {
		if mf.HasValue {
			q.WriteString(` AND EXISTS (SELECT 1 FROM json_each(i.metadata) je WHERE je.key = ? AND je.value = ?)`)
			args = append(args, mf.Key, mf.Value)
		} else {
			q.WriteString(` AND EXISTS (SELECT 1 FROM json_each(i.metadata) je WHERE je.key = ?)`)
			args = append(args, mf.Key)
		}
	}
	if count {
		return q.String(), args
	}
	if p.After != nil {
		op := "<"
		if p.OldestFirst {
			op = ">"
		}
		key := creationKeySQL("i")
		// The inclusive bound lets SQLite seek while the OR preserves ties.
		fmt.Fprintf(&q, " AND %s %s= ? AND (%s %s ? OR (%s = ? AND i.id %s ?))", key, op, key, op, key, op)
		stamp := p.After.CreatedAt.UTC().Format(creationCursorTimeFormat)
		args = append(args, stamp, stamp, stamp, p.After.ID)
	}

	if p.OldestFirst {
		q.WriteString(" ORDER BY " + creationKeySQL("i") + " ASC, i.id ASC")
	} else if p.CreatedFirst || p.After != nil {
		q.WriteString(" ORDER BY " + creationKeySQL("i") + " DESC, i.id DESC")
	} else {
		q.WriteString(` ORDER BY i.created_at DESC, i.id DESC`)
	}
	if p.Limit > 0 {
		fmt.Fprintf(&q, ` LIMIT %d`, p.Limit)
	}
	return q.String(), args
}

// ListAllIssues returns active issues across the permitted projects in creation order.
func (d *Store) ListAllIssues(ctx context.Context, p db.ListAllIssuesParams) ([]db.Issue, error) {
	query, args := buildListAllIssuesQuery(ctx, p, false)
	rows, err := d.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list all issues: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []db.Issue
	for rows.Next() {
		i, err := scanIssue(ctx, rows)
		if err != nil {
			return nil, err
		}
		out = append(out, i)
	}
	return out, rows.Err()
}

// CountAllIssues counts permitted matching issues independently of the cursor and limit.
func (d *Store) CountAllIssues(ctx context.Context, p db.ListAllIssuesParams) (int64, error) {
	query, args := buildListAllIssuesQuery(ctx, p, true)
	var total int64
	err := d.QueryRowContext(ctx, query, args...).Scan(&total)
	return total, err
}

func commentRowByUIDForIssueTx(ctx context.Context, tx *sql.Tx, issueID int64, commentUID string) (db.Comment, error) {
	c, err := scanComment(tx.QueryRowContext(ctx,
		`SELECT `+commentColumns+` FROM comments WHERE issue_id = ? AND uid = ?`,
		issueID, commentUID))
	if errors.Is(err, sql.ErrNoRows) {
		return db.Comment{}, db.ErrNotFound
	}
	if err != nil {
		return db.Comment{}, fmt.Errorf("lookup comment: %w", err)
	}
	return c, nil
}

func commentByUIDForIssueTx(ctx context.Context, tx *sql.Tx, issueID int64, commentUID string) (db.Comment, error) {
	c, err := commentRowByUIDForIssueTx(ctx, tx, issueID, commentUID)
	if err != nil {
		return c, err
	}
	return hydrateCommentTx(ctx, tx, c)
}

func hydrateCommentTx(ctx context.Context, tx *sql.Tx, c db.Comment) (db.Comment, error) {
	err := db.HydrateCommentDisplays(ctx, tx.QueryContext, []*db.Comment{&c}, func(int) string { return "?" }, db.SQLiteCommentUIDExpr)
	return c, err
}

func commentByIDTx(ctx context.Context, tx *sql.Tx, commentID int64) (db.Comment, error) {
	c, err := scanComment(tx.QueryRowContext(ctx,
		`SELECT `+commentColumns+` FROM comments WHERE id = ?`,
		commentID))
	if errors.Is(err, sql.ErrNoRows) {
		return db.Comment{}, db.ErrNotFound
	}
	if err != nil {
		return db.Comment{}, fmt.Errorf("read comment: %w", err)
	}
	return hydrateCommentTx(ctx, tx, c)
}

// CreateComment appends a comment + issue.commented event in one tx, bumping
// issues.updated_at.
func (d *Store) CreateComment(ctx context.Context, p db.CreateCommentParams) (db.Comment, db.Event, error) {
	db.RetainCommentEvents(ctx)
	if err := teammate.Validate(p.Teammate); err != nil {
		return db.Comment{}, db.Event{}, err
	}
	if err := db.ValidateCommentReply("", p.ReplyToUID, p.ReplyKind); err != nil {
		return db.Comment{}, db.Event{}, err
	}
	comment, evt, err := retryWrite2(ctx, d, func() (db.Comment, db.Event, error) {
		return d.createComment(ctx, p)
	})
	if err != nil {
		return db.Comment{}, db.Event{}, err
	}
	return comment, evt, nil
}

// createComment returns the committed row read inside the same transaction,
// so the caller sees exactly what its authorized transaction committed.
func (d *Store) createComment(ctx context.Context, p db.CreateCommentParams) (db.Comment, db.Event, error) {
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return db.Comment{}, db.Event{}, err
	}
	defer func() { _ = tx.Rollback() }()

	projectUID, err := issueProjectUIDTx(ctx, tx, p.IssueID)
	if err != nil {
		return db.Comment{}, db.Event{}, err
	}
	if err := db.CheckProjectAccessTransaction(ctx, tx, projectUID); err != nil {
		return db.Comment{}, db.Event{}, err
	}
	issue, projectName, err := lookupIssueForEvent(ctx, tx, p.IssueID)
	if err != nil {
		return db.Comment{}, db.Event{}, err
	}
	if err := ensureProjectWritableTx(ctx, tx, issue.ProjectID); err != nil {
		return db.Comment{}, db.Event{}, err
	}
	p.Author, err = d.effectiveLocalMutationActorTx(ctx, tx, issue.ProjectID, p.Author)
	if err != nil {
		return db.Comment{}, db.Event{}, err
	}

	commentUID, err := katauid.New()
	if err != nil {
		return db.Comment{}, db.Event{}, fmt.Errorf("generate comment uid: %w", err)
	}
	if err := validateLocalCommentReplyTx(ctx, tx, commentUID, p, issue); err != nil {
		return db.Comment{}, db.Event{}, err
	}
	commentAt := time.Now().UTC()
	createdAt := commentAt.Format(sqliteCommentTimeFormat)
	mutationAt := commentAt.Format(sqliteTimeFormat)
	res, err := tx.ExecContext(ctx,
		`INSERT INTO comments(uid, issue_id, author, body, created_at, teammate, reply_to_uid, reply_kind) VALUES(?, ?, ?, ?, ?, NULLIF(?, ''), NULLIF(?, ''), NULLIF(?, ''))`,
		commentUID, p.IssueID, p.Author, p.Body, createdAt, p.Teammate, p.ReplyToUID, p.ReplyKind)
	if err != nil {
		return db.Comment{}, db.Event{}, fmt.Errorf("insert comment: %w", err)
	}
	commentID, err := res.LastInsertId()
	if err != nil {
		return db.Comment{}, db.Event{}, err
	}

	if _, err := tx.ExecContext(ctx,
		`UPDATE issues SET updated_at = ? WHERE id = ?`,
		mutationAt, p.IssueID); err != nil {
		return db.Comment{}, db.Event{}, fmt.Errorf("touch issue: %w", err)
	}

	payloadBytes, err := json.Marshal(struct {
		ReplyToUID             string `json:"reply_to_uid,omitempty"`
		ReplyKind              string `json:"reply_kind,omitempty"`
		CommentUID             string `json:"comment_uid"`
		Author                 string `json:"author"`
		Teammate               string `json:"teammate,omitempty"`
		Body                   string `json:"body"`
		CreatedAt              string `json:"created_at"`
		IdempotencyKey         string `json:"idempotency_key,omitempty"`
		IdempotencyFingerprint string `json:"idempotency_fingerprint,omitempty"`
	}{
		ReplyToUID: p.ReplyToUID, ReplyKind: p.ReplyKind,
		CommentUID:             commentUID,
		Author:                 p.Author,
		Teammate:               p.Teammate,
		Body:                   p.Body,
		CreatedAt:              createdAt,
		IdempotencyKey:         p.IdempotencyKey,
		IdempotencyFingerprint: p.IdempotencyFingerprint,
	})
	if err != nil {
		return db.Comment{}, db.Event{}, fmt.Errorf("marshal comment payload: %w", err)
	}
	var relatedID *int64
	if p.ReplyToUID != "" {
		var targetIssueID int64
		err := tx.QueryRowContext(ctx, `SELECT i.id FROM comments c JOIN issues i ON i.id=c.issue_id WHERE c.uid=? AND i.project_id=?`, p.ReplyToUID, issue.ProjectID).Scan(&targetIssueID)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return db.Comment{}, db.Event{}, fmt.Errorf("lookup reply target issue: %w", err)
		}
		if err == nil && targetIssueID != issue.ID {
			relatedID = &targetIssueID
		}
	}
	evt, err := d.insertEventTx(ctx, tx, eventInsert{
		ProjectID:      issue.ProjectID,
		ProjectName:    projectName,
		IssueID:        &issue.ID,
		RelatedIssueID: relatedID,
		Type:           "issue.commented",
		Actor:          p.Author,
		Payload:        string(payloadBytes),
	})
	if err != nil {
		return db.Comment{}, db.Event{}, err
	}

	comment, err := commentByIDTx(ctx, tx, commentID)
	if err != nil {
		return db.Comment{}, db.Event{}, err
	}
	committedEvents := []db.Event{evt}
	if hook := db.CommentMetadataPolicy(ctx); hook != nil {
		updates, err := hook(ctx, tx, issue, comment)
		if err != nil {
			return db.Comment{}, db.Event{}, err
		}
		for _, update := range db.CoalesceCommentMetadataUpdates(updates) {
			result, err := d.patchIssueMetadataTx(ctx, tx, db.PatchIssueMetadataIn{
				IssueID: update.IssueID, Actor: p.Author, Patch: update.Patch,
			})
			if err != nil {
				return db.Comment{}, db.Event{}, err
			}
			if result.Changed {
				committedEvents = append(committedEvents, result.Event)
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return db.Comment{}, db.Event{}, err
	}
	db.RetainCommentEvents(ctx, committedEvents...)
	return comment, evt, nil
}

// EditComment overwrites one comment body in place and emits
// issue.comment_edited. Author and created_at are preserved so redaction keeps
// the thread position and attribution intact.
func (d *Store) EditComment(ctx context.Context, p db.EditCommentParams) (db.Comment, *db.Event, bool, error) {
	return retryWrite3(ctx, d, func() (db.Comment, *db.Event, bool, error) {
		return d.editComment(ctx, p)
	})
}

func (d *Store) editComment(ctx context.Context, p db.EditCommentParams) (db.Comment, *db.Event, bool, error) {
	p.CommentUID = strings.TrimSpace(p.CommentUID)
	if p.CommentUID == "" {
		return db.Comment{}, nil, false, db.ErrNotFound
	}
	if strings.TrimSpace(p.Body) == "" {
		return db.Comment{}, nil, false, fmt.Errorf("comment body is required")
	}
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return db.Comment{}, nil, false, err
	}
	defer func() { _ = tx.Rollback() }()

	issue, projectName, err := lookupIssueForEvent(ctx, tx, p.IssueID)
	if err != nil {
		return db.Comment{}, nil, false, err
	}
	actor, err := d.effectiveLocalMutationActorTx(ctx, tx, issue.ProjectID, p.Actor)
	if err != nil {
		return db.Comment{}, nil, false, err
	}
	comment, err := commentRowByUIDForIssueTx(ctx, tx, p.IssueID, p.CommentUID)
	if err != nil {
		return db.Comment{}, nil, false, err
	}
	if comment.Body == p.Body {
		comment, err = hydrateCommentTx(ctx, tx, comment)
		if err != nil {
			return db.Comment{}, nil, false, err
		}
		if err := tx.Commit(); err != nil {
			return db.Comment{}, nil, false, err
		}
		return comment, nil, false, nil
	}
	var externalOwners int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*)
		FROM import_mappings m
		JOIN comments c ON c.id = m.comment_id AND c.issue_id = m.issue_id
		JOIN external_root_bindings b
		  ON b.project_id = m.project_id
		 AND b.issue_id = m.issue_id
		 AND m.source = 'connector:' || b.connector_instance || ':binding:' || b.uid
		WHERE m.object_type = 'comment' AND m.comment_id = ? AND b.active = 1`,
		comment.ID,
	).Scan(&externalOwners); err != nil {
		return db.Comment{}, nil, false, fmt.Errorf("check external comment ownership: %w", err)
	}
	if externalOwners > 0 {
		return db.Comment{}, nil, false, db.ErrExternalCommentContentOwned
	}

	editedAt := nowTimestamp()
	if _, err := tx.ExecContext(ctx,
		`UPDATE comments SET body = ?, edited_at = ? WHERE id = ?`, p.Body, editedAt, comment.ID); err != nil {
		return db.Comment{}, nil, false, fmt.Errorf("update comment: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE issues SET updated_at = ? WHERE id = ?`, editedAt, p.IssueID); err != nil {
		return db.Comment{}, nil, false, fmt.Errorf("touch issue: %w", err)
	}
	payloadBytes, err := json.Marshal(struct {
		CommentUID string `json:"comment_uid"`
		Body       string `json:"body"`
		EditedAt   string `json:"edited_at"`
	}{
		CommentUID: comment.UID,
		Body:       p.Body,
		EditedAt:   editedAt,
	})
	if err != nil {
		return db.Comment{}, nil, false, fmt.Errorf("marshal comment edit payload: %w", err)
	}
	evt, err := d.insertEventTx(ctx, tx, eventInsert{
		ProjectID:   issue.ProjectID,
		ProjectName: projectName,
		IssueID:     &issue.ID,
		Type:        "issue.comment_edited",
		Actor:       actor,
		Payload:     string(payloadBytes),
		CreatedAt:   editedAt,
	})
	if err != nil {
		return db.Comment{}, nil, false, err
	}
	updated, err := commentByIDTx(ctx, tx, comment.ID)
	if err != nil {
		return db.Comment{}, nil, false, err
	}
	if err := tx.Commit(); err != nil {
		return db.Comment{}, nil, false, err
	}
	return updated, &evt, true, nil
}

// CommentsByIssue returns every comment on issueID in chronological order
// (created_at, then id as a stable tiebreaker).
func (d *Store) CommentsByIssue(ctx context.Context, issueID int64) ([]db.Comment, error) {
	tx, err := d.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	rows, err := tx.QueryContext(ctx,
		`SELECT `+commentColumns+` FROM comments WHERE issue_id = ?`, issueID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []db.Comment
	for rows.Next() {
		c, err := scanComment(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if len(out) > 0 {
		comments := make([]*db.Comment, len(out))
		for i := range out {
			comments[i] = &out[i]
		}
		if err := db.HydrateIssueCommentDisplays(ctx, tx.QueryContext, issueID, comments, func(int) string { return "?" }); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	slices.SortFunc(out, func(a, b db.Comment) int {
		if order := a.CreatedAt.Compare(b.CreatedAt); order != 0 {
			return order
		}
		return cmp.Compare(a.ID, b.ID)
	})
	return out, nil
}

// CommentIssueIDsByUIDs maps existing comment UIDs to their owning issue IDs.
func (d *Store) CommentIssueIDsByUIDs(ctx context.Context, uids []string) (map[string]int64, error) {
	out := make(map[string]int64, len(uids))
	const chunk = 500
	for i := 0; i < len(uids); i += chunk {
		end := min(i+chunk, len(uids))
		slice := uids[i:end]
		placeholders := make([]string, len(slice))
		args := make([]any, 0, len(slice))
		for j, commentUID := range slice {
			placeholders[j] = "?"
			args = append(args, commentUID)
		}
		rows, err := d.QueryContext(ctx,
			`SELECT uid, issue_id FROM comments WHERE uid IN (`+strings.Join(placeholders, ",")+")", args...)
		if err != nil {
			return nil, fmt.Errorf("comment issue ids by uids: %w", err)
		}
		for rows.Next() {
			var commentUID string
			var issueID int64
			if err := rows.Scan(&commentUID, &issueID); err != nil {
				_ = rows.Close()
				return nil, fmt.Errorf("scan comment issue id: %w", err)
			}
			out[commentUID] = issueID
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("iterate comment issue ids: %w", err)
		}
		_ = rows.Close()
	}
	return out, nil
}

func scanComment(row rowScanner) (db.Comment, error) {
	var comment db.Comment
	var teammate, replyTo, replyKind sql.NullString
	var editedAt sql.NullTime
	if err := row.Scan(
		&comment.ID, &comment.UID, &comment.IssueID, &comment.Author, &comment.Body,
		&comment.CreatedAt, &teammate, &replyTo, &replyKind, &editedAt, &comment.AttributionView,
	); err != nil {
		return db.Comment{}, err
	}
	comment.Teammate = teammate.String
	comment.ReplyToUID, comment.ReplyKind = replyTo.String, replyKind.String
	if editedAt.Valid {
		comment.EditedAt = &editedAt.Time
	}
	comment.SourceFallback(comment.Author, comment.Teammate)
	return comment, nil
}

// CloseIssue sets status=closed unless already closed. The message and
// evidence are persisted on the issue.closed event payload (spec §3.3
// storage scope), not on the issue row.
//
// Returns ErrOpenChildren if the issue has open children at commit time.
// Daemon handlers run the user-friendly completeness check first for a
// good error message; this in-transaction re-check exists to close the
// race where a child link is inserted between the read-side guard and the
// close write.
func (d *Store) CloseIssue(
	ctx context.Context,
	issueID int64,
	reason, actor, message string,
	evidence []db.Evidence,
) (db.Issue, *db.Event, bool, error) {
	updated, events, changed, err := d.CloseIssueWithEvents(ctx, issueID, reason, actor, message, evidence)
	if err != nil || len(events) == 0 {
		return updated, nil, changed, err
	}
	return updated, &events[0], changed, nil
}

// CloseIssueWithEvents is CloseIssue plus generated claim audit events that
// callers must deliver after commit. The returned events are ordered by
// insertion id, with issue.closed first and generated claim audit events
// following it.
func (d *Store) CloseIssueWithEvents(
	ctx context.Context,
	issueID int64,
	reason, actor, message string,
	evidence []db.Evidence,
) (db.Issue, []db.Event, bool, error) {
	return d.CloseIssueGuarded(ctx, db.CloseIssueParams{
		IssueID: issueID, Reason: reason, Actor: actor, Message: message, Evidence: evidence,
	})
}

// CloseIssueGuarded applies the close and its optional revision precondition in
// the same transaction, then returns every event committed by that mutation.
func (d *Store) CloseIssueGuarded(
	ctx context.Context, p db.CloseIssueParams,
) (db.Issue, []db.Event, bool, error) {
	return retryWrite3(ctx, d, func() (db.Issue, []db.Event, bool, error) {
		return d.closeIssueGuarded(ctx, p)
	})
}

func (d *Store) closeIssueGuarded(
	ctx context.Context, p db.CloseIssueParams,
) (db.Issue, []db.Event, bool, error) {
	if p.Reason == "" {
		return db.Issue{}, nil, false, fmt.Errorf("close: reason is required")
	}
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return db.Issue{}, nil, false, err
	}
	defer func() { _ = tx.Rollback() }()

	issue, projectName, err := lookupIssueForEvent(ctx, tx, p.IssueID)
	if err != nil {
		return db.Issue{}, nil, false, err
	}
	if p.ExpectedProjectID != 0 && issue.ProjectID != p.ExpectedProjectID {
		return db.Issue{}, nil, false, db.ErrIssueProjectChanged
	}
	if p.IfMatchRev != nil && issue.Revision != *p.IfMatchRev {
		return db.Issue{}, nil, false, &db.RevisionConflictError{CurrentRevision: issue.Revision}
	}
	if issue.Status == "closed" {
		if err := tx.Commit(); err != nil {
			return db.Issue{}, nil, false, err
		}
		return issue, nil, false, nil
	}
	if p.DisallowRecurrenceEffects && p.Reason == "done" && issue.RecurrenceID != nil && issue.OccurrenceKey != nil {
		return db.Issue{}, nil, false, db.ErrRecurrenceEffectsForbidden
	}
	if hasOpen, err := txHasOpenChildren(ctx, tx, p.IssueID); err != nil {
		return db.Issue{}, nil, false, err
	} else if hasOpen {
		return db.Issue{}, nil, false, db.ErrOpenChildren
	}
	if err := db.CheckEvidenceTargetsTx(ctx, tx, p.Evidence, p.EvidenceChain); err != nil {
		return db.Issue{}, nil, false, err
	}
	evidence, err := db.ResolveAttachmentEvidence(issue, p.Evidence)
	if err != nil {
		return db.Issue{}, nil, false, err
	}
	if err := db.ValidateFileEvidence(evidence); err != nil {
		return db.Issue{}, nil, false, err
	}
	if err := db.CheckCloseVerificationTx(
		ctx, tx, issue, p.Reason, evidence, p.VerificationFenceEventID,
		`json_extract(payload, '$.from_project_uid')`,
		func(int) string { return "?" },
	); err != nil {
		return db.Issue{}, nil, false, err
	}
	closedAt := time.Now().UTC().Format(sqliteTimeFormat)
	if _, err := tx.ExecContext(ctx,
		`UPDATE issues
		 SET status        = 'closed',
		     revision      = revision + 1,
		     assignment_expires_on = NULL,
		     closed_reason = ?,
		     closed_at     = ?,
		     updated_at    = ?
		 WHERE id = ?`, p.Reason, closedAt, closedAt, p.IssueID); err != nil {
		return db.Issue{}, nil, false, fmt.Errorf("close: %w", err)
	}

	// Freeze the close-time parent identity onto the payload so audit
	// history survives a later reparent / remove-parent AND a
	// project-merge collision rewrite of the parent's short_id. UID is
	// the immutable identity; short_id is the close-time display value
	// kept as a fallback when the parent has since been purged and the
	// UID no longer resolves. Pointer presence distinguishes "no parent
	// at close" (non-nil empty) from "legacy event that predates these
	// fields" (nil) — the audit projection falls back to a live links
	// lookup only for the legacy case.
	parentUID, parentSID, hasParent, err := txParentIdentity(ctx, tx, p.IssueID)
	if err != nil {
		return db.Issue{}, nil, false, err
	}
	parentUIDForPayload, parentSIDForPayload := new(string), new(string)
	if hasParent {
		*parentUIDForPayload = parentUID
		*parentSIDForPayload = parentSID
	}
	payloadBytes, err := json.Marshal(struct {
		Reason                 string                 `json:"reason"`
		ClosedAt               string                 `json:"closed_at"`
		ActorSubject           string                 `json:"actor_subject,omitempty"`
		Message                string                 `json:"message,omitempty"`
		Evidence               []db.Evidence          `json:"evidence,omitempty"`
		Transcript             *transcript.Transcript `json:"transcript,omitempty"`
		ParentUID              *string                `json:"parent_uid,omitzero"`
		ParentShortID          *string                `json:"parent_short_id,omitzero"`
		IdempotencyKey         string                 `json:"idempotency_key,omitempty"`
		IdempotencyFingerprint string                 `json:"idempotency_fingerprint,omitempty"`
	}{
		Reason:                 p.Reason,
		ClosedAt:               closedAt,
		ActorSubject:           db.CloseActorSubject(p.ActorSubject),
		Message:                p.Message,
		Evidence:               evidence,
		Transcript:             p.Transcript,
		ParentUID:              parentUIDForPayload,
		ParentShortID:          parentSIDForPayload,
		IdempotencyKey:         p.IdempotencyKey,
		IdempotencyFingerprint: p.IdempotencyFingerprint,
	})
	if err != nil {
		return db.Issue{}, nil, false, fmt.Errorf("close payload: %w", err)
	}

	evt, err := d.insertEventTx(ctx, tx, eventInsert{
		ProjectID:   issue.ProjectID,
		ProjectName: projectName,
		IssueID:     &issue.ID,
		Type:        "issue.closed",
		Actor:       p.Actor,
		Payload:     string(payloadBytes),
	})
	if err != nil {
		return db.Issue{}, nil, false, err
	}
	if err := enqueueIssueStatusIntentTx(ctx, tx, evt); err != nil {
		return db.Issue{}, nil, false, err
	}

	events := []db.Event{evt}
	auditEvents, err := d.annotateClaimWorkMutationTx(ctx, tx, claimWorkMutationInput{
		ProjectID:         issue.ProjectID,
		ProjectName:       projectName,
		IssueID:           issue.ID,
		IssueUID:          issue.UID,
		EventType:         "issue.closed",
		Actor:             p.Actor,
		HolderInstanceUID: d.InstanceUID(),
	})
	if err != nil {
		return db.Issue{}, nil, false, err
	}
	lastEventID := evt.ID
	if len(auditEvents) > 0 {
		events = append(events, auditEvents...)
		lastEventID = auditEvents[len(auditEvents)-1].ID
	}
	if p.Reason == "done" {
		generated, err := d.advanceRecurrenceTx(ctx, tx, issue, p.Actor, lastEventID)
		if err != nil {
			return db.Issue{}, nil, false, err
		}
		events = append(events, generated...)
	}
	unlabeled, err := d.detachLabelTx(ctx, tx, issue, projectName, "issue.unlabeled", "needs-review", p.Actor, closedAt)
	if err != nil && !errors.Is(err, db.ErrNotFound) {
		return db.Issue{}, nil, false, err
	}
	if err == nil {
		events = append(events, unlabeled)
	}

	updated, err := issueByIDTx(ctx, tx, p.IssueID)
	if err != nil {
		return db.Issue{}, nil, false, err
	}
	if hasParent {
		err = tx.QueryRowContext(ctx, `SELECT parent.id FROM issues parent JOIN projects p ON p.id = parent.project_id
			WHERE parent.uid = ? AND parent.status = 'open' AND parent.deleted_at IS NULL AND p.deleted_at IS NULL
			AND NOT EXISTS (SELECT 1 FROM links l JOIN issues child ON child.id = l.from_issue_id
			JOIN projects cp ON cp.id = child.project_id WHERE l.type = 'parent' AND l.to_issue_id = parent.id
			AND child.status = 'open' AND child.deleted_at IS NULL AND cp.deleted_at IS NULL)`, parentUID).Scan(&events[0].ReadyParentID)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return db.Issue{}, nil, false, err
		}
	}
	if err := tx.Commit(); err != nil {
		// Preserve the attempted result so the daemon can match its keyed
		// receipt after an ambiguous commit response and publish every event.
		return updated, events, true, err
	}
	return updated, events, true, nil
}

// InsertCloseThrottledEvent records a close.throttled audit event for the
// refused close. The event is attached to the refused issue (issueID) so
// audit/replay tools can render it inline with that issue's other events.
// Returns the inserted event on success.
func (d *Store) InsertCloseThrottledEvent(
	ctx context.Context, issueID int64, actor string, payload db.CloseThrottledPayload,
) (db.Event, error) {
	return retryWrite1(ctx, d, func() (db.Event, error) {
		return d.insertCloseThrottledEvent(ctx, issueID, actor, payload)
	})
}

func (d *Store) insertCloseThrottledEvent(
	ctx context.Context, issueID int64, actor string, payload db.CloseThrottledPayload,
) (db.Event, error) {
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return db.Event{}, err
	}
	defer func() { _ = tx.Rollback() }()

	issue, projectName, err := lookupIssueForEvent(ctx, tx, issueID)
	if err != nil {
		return db.Event{}, err
	}

	payloadBytes, err := json.Marshal(payload)
	if err != nil {
		return db.Event{}, fmt.Errorf("marshal close.throttled payload: %w", err)
	}

	evt, err := d.insertEventTx(ctx, tx, eventInsert{
		ProjectID:   issue.ProjectID,
		ProjectName: projectName,
		IssueID:     &issue.ID,
		Type:        "close.throttled",
		Actor:       actor,
		Payload:     string(payloadBytes),
	})
	if err != nil {
		return db.Event{}, err
	}
	if err := tx.Commit(); err != nil {
		return db.Event{}, err
	}
	return evt, nil
}

// ReopenIssue clears status=closed unless already open.
func (d *Store) ReopenIssue(
	ctx context.Context, issueID int64, actor string,
) (db.Issue, *db.Event, bool, error) {
	return d.ReopenIssueGuarded(ctx, db.ReopenIssueParams{IssueID: issueID, Actor: actor})
}

// ReopenIssueGuarded clears status=closed with an optional revision guard.
func (d *Store) ReopenIssueGuarded(
	ctx context.Context, p db.ReopenIssueParams,
) (db.Issue, *db.Event, bool, error) {
	return retryWrite3(ctx, d, func() (db.Issue, *db.Event, bool, error) {
		return d.reopenIssue(ctx, p)
	})
}

func (d *Store) reopenIssue(
	ctx context.Context, p db.ReopenIssueParams,
) (db.Issue, *db.Event, bool, error) {
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return db.Issue{}, nil, false, err
	}
	defer func() { _ = tx.Rollback() }()

	issue, projectName, err := lookupIssueForEvent(ctx, tx, p.IssueID)
	if err != nil {
		return db.Issue{}, nil, false, err
	}
	if p.IfMatchRev != nil && *p.IfMatchRev != issue.Revision {
		return db.Issue{}, nil, false, &db.RevisionConflictError{CurrentRevision: issue.Revision}
	}
	if issue.Status == "open" {
		if err := tx.Commit(); err != nil {
			return db.Issue{}, nil, false, err
		}
		return issue, nil, false, nil
	}
	if err := rejectReopenDuringExternalRootClaimTx(ctx, tx, issue.ID); err != nil {
		return db.Issue{}, nil, false, err
	}
	reopenedAt := time.Now().UTC().Format(sqliteTimeFormat)
	if _, err := tx.ExecContext(ctx,
		`UPDATE issues
		 SET status        = 'open',
		     revision      = revision + 1,
		     closed_reason = NULL,
		     closed_at     = NULL,
		     updated_at    = ?
		 WHERE id = ?`, reopenedAt, p.IssueID); err != nil {
		return db.Issue{}, nil, false, fmt.Errorf("reopen: %w", err)
	}
	payloadBytes, err := json.Marshal(struct {
		ReopenedAt string `json:"reopened_at"`
		UpdatedAt  string `json:"updated_at"`
	}{ReopenedAt: reopenedAt, UpdatedAt: reopenedAt})
	if err != nil {
		return db.Issue{}, nil, false, fmt.Errorf("reopen payload: %w", err)
	}
	evt, err := d.insertEventTx(ctx, tx, eventInsert{
		ProjectID:   issue.ProjectID,
		ProjectName: projectName,
		IssueID:     &issue.ID,
		Type:        "issue.reopened",
		Actor:       p.Actor,
		Payload:     string(payloadBytes),
	})
	if err != nil {
		return db.Issue{}, nil, false, err
	}
	if err := enqueueIssueStatusIntentTx(ctx, tx, evt); err != nil {
		return db.Issue{}, nil, false, err
	}

	updated, err := issueByIDTx(ctx, tx, p.IssueID)
	if err != nil {
		return db.Issue{}, nil, false, err
	}
	if err := tx.Commit(); err != nil {
		return db.Issue{}, nil, false, err
	}
	return updated, &evt, true, nil
}

// EditIssue mutates title/body/owner. ErrNoFields if none are set.
func (d *Store) EditIssue(ctx context.Context, p db.EditIssueParams) (db.Issue, *db.Event, bool, error) {
	return retryWrite3(ctx, d, func() (db.Issue, *db.Event, bool, error) {
		return d.editIssue(ctx, p)
	})
}

func (d *Store) editIssue(ctx context.Context, p db.EditIssueParams) (db.Issue, *db.Event, bool, error) {
	if p.Title == nil && p.Body == nil && p.Owner == nil {
		return db.Issue{}, nil, false, db.ErrNoFields
	}
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return db.Issue{}, nil, false, err
	}
	defer func() { _ = tx.Rollback() }()

	issue, projectName, err := lookupIssueForEvent(ctx, tx, p.IssueID)
	if err != nil {
		return db.Issue{}, nil, false, err
	}

	ts := nowTimestamp()
	sets, args, payload, changed, err := issueFieldUpdatePlan(issue, p.Title, p.Body, p.Owner, ts)
	if err != nil {
		return db.Issue{}, nil, false, err
	}
	if err := rejectExternalRootContentMutationTx(ctx, tx, issue.ID, contentFieldsChanged(issue, p.Title, p.Body)); err != nil {
		return db.Issue{}, nil, false, err
	}
	if !changed {
		if err := tx.Commit(); err != nil {
			return db.Issue{}, nil, false, err
		}
		return issue, nil, false, nil
	}
	sets = append([]string{`updated_at = ?`}, sets...)
	args = append([]any{ts}, args...)
	if slices.Contains(sets, `owner = ?`) {
		sets = append(sets, `revision = revision + 1`)
	}
	if contentFieldsChanged(issue, p.Title, p.Body) {
		sets = append(sets, `content_revision = content_revision + 1`)
	}
	args = append(args, p.IssueID)
	// `sets` only contains string literals chosen above; user-provided values
	// are parameterized via `args`. Safe to concatenate.
	q := `UPDATE issues SET ` + joinComma(sets) + ` WHERE id = ?` // #nosec G202
	if _, err := tx.ExecContext(ctx, q, args...); err != nil {
		return db.Issue{}, nil, false, fmt.Errorf("update issue: %w", err)
	}
	evt, err := d.insertEventTx(ctx, tx, eventInsert{
		ProjectID:   issue.ProjectID,
		ProjectName: projectName,
		IssueID:     &issue.ID,
		Type:        "issue.updated",
		Actor:       p.Actor,
		Payload:     payload,
	})
	if err != nil {
		return db.Issue{}, nil, false, err
	}
	updated, err := issueByIDTx(ctx, tx, p.IssueID)
	if err != nil {
		return db.Issue{}, nil, false, err
	}
	if err := tx.Commit(); err != nil {
		return db.Issue{}, nil, false, err
	}
	return updated, &evt, true, nil
}

// nowTimestamp returns the canonical UTC millisecond timestamp string used as
// the single source for a mutation's issues.updated_at and the matching event
// payload "updated_at", so replay reproduces the directly written value instead
// of falling back to the event's independently clocked created_at.
func nowTimestamp() string {
	return time.Now().UTC().Format(sqliteTimeFormat)
}

// contentFieldsChanged reports whether a title or body edit actually changes
// the embeddable content of issue. It is the precise trigger for bumping
// issues.content_revision; owner, priority, status, comments, links, and
// metadata deliberately do not bump it. See docs/design/semantic-search.md.
func contentFieldsChanged(issue db.Issue, title, body *string) bool {
	plan, err := db.PlanIssueFieldEdit(issue, title, body, nil, "")
	return err == nil && plan.ContentChanged()
}

func issueFieldUpdatePlan(issue db.Issue, title, body, owner *string, ts string) ([]string, []any, string, bool, error) {
	plan, err := db.PlanIssueFieldEdit(issue, title, body, owner, ts)
	if err != nil {
		return nil, nil, "", false, err
	}
	sets := []string{}
	args := []any{}
	if plan.TitleChanged {
		sets = append(sets, `title = ?`)
		args = append(args, *title)
	}
	if plan.BodyChanged {
		sets = append(sets, `body = ?`)
		args = append(args, *body)
	}
	if plan.OwnerChanged {
		sets = append(sets, `owner = ?`)
		args = append(args, plan.Owner)
		sets = append(sets, `assignment_expires_on = NULL`)
	}
	if !plan.Changed() {
		return nil, nil, "", false, nil
	}
	return sets, args, plan.Payload, true, nil
}

func joinComma(parts []string) string {
	var out strings.Builder
	for i, p := range parts {
		if i > 0 {
			out.WriteString(", ")
		}
		out.WriteString(p)
	}
	return out.String()
}

// lookupIssueForEvent fetches the issue + its project's name for event
// snapshotting. Used inside transactions. Soft-deleted issues are excluded so
// lifecycle mutations (close/reopen/edit/comment) cannot operate on hidden
// rows; callers see ErrNotFound for both nonexistent and deleted issues.
func lookupIssueForEvent(ctx context.Context, tx *sql.Tx, issueID int64) (db.Issue, string, error) {
	const q = `SELECT ` + issueColumns + `, p.name
		FROM issues i
		JOIN projects p ON p.id = i.project_id
		WHERE i.id = ? AND i.deleted_at IS NULL AND p.deleted_at IS NULL`
	var i db.Issue
	var projectName string
	err := tx.QueryRowContext(ctx, q, issueID).
		Scan(&i.ID, &i.UID, &i.ProjectID, &i.ProjectUID, &i.ShortID, &i.Title, &i.Body, &i.Status, &i.ClosedReason, &i.Owner, &i.AssignmentExpiresOn, &i.Priority, &i.Author, &i.Metadata, &i.Revision, &i.ContentRevision, &i.RecurrenceID, &i.OccurrenceKey, &i.CreatedAt, &i.UpdatedAt, &i.ClosedAt, &i.DeletedAt, &i.AttributionView, &projectName)
	if errors.Is(err, sql.ErrNoRows) {
		return db.Issue{}, "", db.ErrNotFound
	}
	if err != nil {
		return db.Issue{}, "", fmt.Errorf("lookup issue: %w", err)
	}
	if err := db.CheckProjectAccessTransaction(ctx, tx, i.ProjectUID); err != nil {
		return db.Issue{}, "", err
	}
	if err := ensureProjectWritableTx(ctx, tx, i.ProjectID); err != nil {
		return db.Issue{}, "", err
	}
	handle, _ := db.IssueTeammate(i.Metadata)
	i.SourceFallback(i.Author, handle)
	db.RecordExposedIssue(ctx, i.ID)
	return i, projectName, nil
}

const issueColumns = `i.id, i.uid, i.project_id, p.uid, i.short_id, i.title, i.body, i.status, i.closed_reason, i.owner, i.assignment_expires_on, i.priority, i.author, i.metadata, i.revision, i.content_revision, i.recurrence_id, i.occurrence_key, i.created_at, i.updated_at, i.closed_at, i.deleted_at, ` + issueAttributionColumn

const issueSelect = `SELECT ` + issueColumns + ` FROM issues i JOIN projects p ON p.id = i.project_id`

const scheduledIssueSelect = `SELECT ` + issueColumns + `, schedule_recurrence.timezone
	FROM issues i
	JOIN projects p ON p.id = i.project_id
	LEFT JOIN recurrences schedule_recurrence ON schedule_recurrence.id = i.recurrence_id`

func scanIssue(ctx context.Context, r rowScanner) (db.Issue, error) {
	var i db.Issue
	err := r.Scan(&i.ID, &i.UID, &i.ProjectID, &i.ProjectUID, &i.ShortID, &i.Title, &i.Body, &i.Status, &i.ClosedReason, &i.Owner, &i.AssignmentExpiresOn, &i.Priority, &i.Author, &i.Metadata, &i.Revision, &i.ContentRevision, &i.RecurrenceID, &i.OccurrenceKey, &i.CreatedAt, &i.UpdatedAt, &i.ClosedAt, &i.DeletedAt, &i.AttributionView)
	if errors.Is(err, sql.ErrNoRows) {
		return db.Issue{}, db.ErrNotFound
	}
	if err != nil {
		return db.Issue{}, fmt.Errorf("scan issue: %w", err)
	}
	handle, _ := db.IssueTeammate(i.Metadata)
	i.SourceFallback(i.Author, handle)
	db.RecordExposedIssue(ctx, i.ID)
	return i, nil
}

func scanScheduledIssue(ctx context.Context, r rowScanner) (db.Issue, string, error) {
	var i db.Issue
	var recurrenceTimezone sql.NullString
	err := r.Scan(&i.ID, &i.UID, &i.ProjectID, &i.ProjectUID, &i.ShortID, &i.Title, &i.Body, &i.Status, &i.ClosedReason, &i.Owner, &i.AssignmentExpiresOn, &i.Priority, &i.Author, &i.Metadata, &i.Revision, &i.ContentRevision, &i.RecurrenceID, &i.OccurrenceKey, &i.CreatedAt, &i.UpdatedAt, &i.ClosedAt, &i.DeletedAt, &i.AttributionView, &recurrenceTimezone)
	if errors.Is(err, sql.ErrNoRows) {
		return db.Issue{}, "", db.ErrNotFound
	}
	if err != nil {
		return db.Issue{}, "", fmt.Errorf("scan scheduled issue: %w", err)
	}
	handle, _ := db.IssueTeammate(i.Metadata)
	i.SourceFallback(i.Author, handle)
	db.RecordExposedIssue(ctx, i.ID)
	return i, recurrenceTimezone.String, nil
}

// eventInsert is the tx-internal payload used by insertEventTx.
type eventInsert struct {
	ProjectID         int64
	ProjectUID        string
	ProjectName       string
	IssueID           *int64
	IssueUID          *string
	RelatedIssueID    *int64
	RelatedIssueUID   *string
	Type              string
	Actor             string
	Payload           string
	UID               string
	OriginInstanceUID string
	HLC               *db.EventHLCTimestamp
	CreatedAt         string
	ContentHash       string
	SkipRelay         bool
}

// UpdateOwner sets issues.owner to the new value and emits the matching
// assigned/unassigned event. newOwner == nil means unassign. No-op when the
// new value matches the current value (returns nil event, changed=false).
func (d *Store) UpdateOwner(ctx context.Context, issueID int64, newOwner *string, actor string) (db.Issue, *db.Event, bool, error) {
	return d.UpdateOwnerGuarded(ctx, db.UpdateOwnerParams{
		IssueID: issueID, Owner: newOwner, Actor: actor,
	})
}

// UnassignOwner clears ownership only when expectedOwner is nil or matches the
// current owner. A mismatch returns the current issue without an event.
func (d *Store) UnassignOwner(ctx context.Context, issueID int64, actor string, expectedOwner *string) (db.Issue, *db.Event, bool, error) {
	return d.UpdateOwnerGuarded(ctx, db.UpdateOwnerParams{
		IssueID: issueID, Actor: actor, ExpectedOwner: expectedOwner,
	})
}

// UpdateOwnerGuarded changes or clears ownership with optional revision and
// expected-owner guards.
func (d *Store) UpdateOwnerGuarded(ctx context.Context, p db.UpdateOwnerParams) (db.Issue, *db.Event, bool, error) {
	return retryWrite3(ctx, d, func() (db.Issue, *db.Event, bool, error) {
		return d.updateOwner(ctx, p)
	})
}

func (d *Store) updateOwner(ctx context.Context, p db.UpdateOwnerParams) (db.Issue, *db.Event, bool, error) {
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return db.Issue{}, nil, false, err
	}
	defer func() { _ = tx.Rollback() }()

	issue, projectName, err := lookupIssueForEvent(ctx, tx, p.IssueID)
	if err != nil {
		return db.Issue{}, nil, false, err
	}
	if p.IfMatchRev != nil && *p.IfMatchRev != issue.Revision {
		return db.Issue{}, nil, false, &db.RevisionConflictError{CurrentRevision: issue.Revision}
	}
	if p.ExpectedOwner != nil && !ownerEqual(issue.Owner, p.ExpectedOwner) {
		return issue, nil, false, db.ErrOwnerMismatch
	}
	// No-op: same owner.
	if ownerEqual(issue.Owner, p.Owner) && issue.AssignmentExpiresOn == nil {
		if err := tx.Commit(); err != nil {
			return db.Issue{}, nil, false, err
		}
		return issue, nil, false, nil
	}

	ts := nowTimestamp()
	if _, err := tx.ExecContext(ctx,
		`UPDATE issues
		 SET owner      = ?,
		     revision   = revision + 1,
		     assignment_expires_on = NULL,
		     updated_at = ?
		 WHERE id = ?`, p.Owner, ts, p.IssueID); err != nil {
		return db.Issue{}, nil, false, fmt.Errorf("update owner: %w", err)
	}

	eventType := "issue.unassigned"
	ownerPayload := map[string]any{"owner": nil, "updated_at": ts}
	if p.Owner != nil {
		eventType = "issue.assigned"
		ownerPayload["owner"] = *p.Owner
	}
	bs, marshalErr := json.Marshal(ownerPayload)
	if marshalErr != nil {
		return db.Issue{}, nil, false, fmt.Errorf("marshal owner payload: %w", marshalErr)
	}
	payload := string(bs)
	evt, err := d.insertEventTx(ctx, tx, eventInsert{
		ProjectID:   issue.ProjectID,
		ProjectName: projectName,
		IssueID:     &issue.ID,
		Type:        eventType,
		Actor:       p.Actor,
		Payload:     payload,
	})
	if err != nil {
		return db.Issue{}, nil, false, err
	}
	updated, err := issueByIDTx(ctx, tx, p.IssueID)
	if err != nil {
		return db.Issue{}, nil, false, err
	}
	if err := tx.Commit(); err != nil {
		return db.Issue{}, nil, false, err
	}
	return updated, &evt, true, nil
}

// ownerEqual returns true when two *string owners reference the same value
// (both nil = equal; nil vs non-nil = different; otherwise compare strings).
func ownerEqual(a, b *string) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return *a == *b
}

// ownerHandedOffTx reports whether p.HandoffActor handed the issue to someone
// else, going by the newest event that wrote the issue's owner.
func ownerHandedOffTx(ctx context.Context, tx *sql.Tx, issue db.Issue, p db.ClaimOwnerParams) (bool, error) {
	if issue.Owner == nil || p.HandoffActor == "" {
		return false, nil
	}
	var eventType, actor, assignedOwner string
	err := tx.QueryRowContext(ctx, `SELECT type, actor,
		    COALESCE(json_extract(payload, '$.owner'), '')
		FROM events
		WHERE issue_id = ?
		  AND (type IN ('issue.assigned', 'issue.assignment_renewed', 'issue.unassigned')
		    OR (type = 'issue.updated' AND json_type(payload, '$.owner') IS NOT NULL))
		ORDER BY id DESC LIMIT 1`, issue.ID).Scan(&eventType, &actor, &assignedOwner)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read last owner event: %w", err)
	}
	// The current owner can differ from the recorded one after an author rewrite.
	return assignedOwner != "" && assignedOwner != p.HandoffActor &&
		eventType == "issue.assigned" && actor == p.HandoffActor, nil
}

// ClaimOwner atomically acquires or renews an assignment. Expired assignments
// are cleared and recorded before the new assignment is written.
func (d *Store) ClaimOwner(ctx context.Context, p db.ClaimOwnerParams) (db.ClaimResult, error) {
	return retryWrite1(ctx, d, func() (db.ClaimResult, error) {
		return d.claimOwner(ctx, p)
	})
}

func (d *Store) claimOwner(ctx context.Context, p db.ClaimOwnerParams) (db.ClaimResult, error) {
	if p.TTL < 0 {
		return db.ClaimResult{}, fmt.Errorf("assignment timeout must not be negative")
	}
	p.Now = db.ClaimNow(p.Now)
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return db.ClaimResult{}, err
	}
	defer func() { _ = tx.Rollback() }()

	// Read current state to get previous owner and check for no-op
	issue, projectName, err := lookupIssueForEvent(ctx, tx, p.IssueID)
	if err != nil {
		return db.ClaimResult{}, err
	}

	result, err := d.claimOwnerTx(ctx, tx, p, issue, projectName)
	if err != nil {
		return result, err
	}
	if err := tx.Commit(); err != nil {
		return db.ClaimResult{}, err
	}
	return result, nil
}

// claimOwnerTx writes ownership and its event batch from the stored row.
// The caller commits only after the entire batch succeeds.
func (d *Store) claimOwnerTx(
	ctx context.Context, tx *sql.Tx, p db.ClaimOwnerParams,
	issue db.Issue, projectName string,
) (db.ClaimResult, error) {
	p.Actor = strings.TrimSpace(p.Actor)
	now := p.Now
	nowText := now.Format(sqliteTimeFormat)
	var newExpiry *time.Time
	var newExpiryText any
	if p.TTL > 0 {
		expiresOn := now.Add(p.TTL).UTC()
		newExpiry = &expiresOn
		newExpiryText = expiresOn.Format(sqliteTimeFormat)
	}

	var previousOwner *string
	if issue.Owner != nil {
		prev := *issue.Owner
		previousOwner = &prev
	}

	events := make([]db.Event, 0, 2)
	appendEvent := func(eventType, eventActor string, payload map[string]any) error {
		body, marshalErr := json.Marshal(payload)
		if marshalErr != nil {
			return fmt.Errorf("marshal %s payload: %w", eventType, marshalErr)
		}
		event, insertErr := d.insertEventTx(ctx, tx, eventInsert{
			ProjectID: issue.ProjectID, ProjectName: projectName, IssueID: &issue.ID,
			Type: eventType, Actor: eventActor, Payload: string(body),
		})
		if insertErr == nil {
			events = append(events, event)
		}
		return insertErr
	}

	if issue.Owner != nil && issue.AssignmentExpiresOn != nil && !issue.AssignmentExpiresOn.After(now) {
		oldOwner := *issue.Owner
		oldExpiry := issue.AssignmentExpiresOn.UTC().Format(sqliteTimeFormat)
		res, updateErr := tx.ExecContext(ctx, `UPDATE issues
			SET owner = NULL, assignment_expires_on = NULL, revision = revision + 1, updated_at = ?
			WHERE id = ? AND owner = ? AND assignment_expires_on = ? AND deleted_at IS NULL`,
			nowText, issue.ID, oldOwner, oldExpiry)
		if updateErr != nil {
			return db.ClaimResult{}, fmt.Errorf("expire assignment: %w", updateErr)
		}
		matched, rowsErr := res.RowsAffected()
		if rowsErr != nil {
			return db.ClaimResult{}, fmt.Errorf("expire assignment rows affected: %w", rowsErr)
		}
		if matched == 0 {
			return db.ClaimResult{Issue: issue, CurrentOwner: issue.Owner}, db.ErrAlreadyAssigned
		}
		if err := appendEvent("issue.assignment_expired", "system", map[string]any{
			"previous_owner": oldOwner, "owner": nil,
			"assignment_expires_on": oldExpiry, "updated_at": nowText,
		}); err != nil {
			return db.ClaimResult{}, err
		}
		issue.Owner = nil
		issue.AssignmentExpiresOn = nil
	}

	handedOff, err := ownerHandedOffTx(ctx, tx, issue, p)
	if err != nil {
		return db.ClaimResult{}, err
	}
	// A handed-off owner is open to any claimant, so none of the checks against
	// the current owner apply.
	if p.IfUnowned && issue.Owner != nil && !handedOff {
		return db.ClaimResult{Issue: issue, CurrentOwner: issue.Owner}, db.ErrAlreadyAssigned
	}
	if issue.Owner != nil && *issue.Owner == p.Actor && p.TTL == 0 && !handedOff {
		return db.ClaimResult{Issue: issue}, nil
	}
	if issue.Owner != nil && *issue.Owner != p.Actor && !p.Force && !handedOff {
		return db.ClaimResult{Issue: issue, CurrentOwner: issue.Owner}, db.ErrAlreadyAssigned
	}

	eventType := "issue.assigned"
	payload := map[string]any{"owner": p.Actor, "updated_at": nowText}
	if p.IdempotencyKey != "" {
		payload["idempotency_key"] = p.IdempotencyKey
		payload["idempotency_fingerprint"] = p.IdempotencyFingerprint
	}
	if newExpiry != nil {
		payload["assignment_expires_on"] = newExpiry.UTC().Format(sqliteTimeFormat)
	}
	if issue.Owner != nil && *issue.Owner == p.Actor && issue.AssignmentExpiresOn != nil {
		eventType = "issue.assignment_renewed"
		payload["old_assignment_expires_on"] = issue.AssignmentExpiresOn.UTC().Format(sqliteTimeFormat)
	}
	var observedOwner any
	if issue.Owner != nil {
		observedOwner = *issue.Owner
	}
	var observedExpiry any
	if issue.AssignmentExpiresOn != nil {
		observedExpiry = issue.AssignmentExpiresOn.UTC().Format(sqliteTimeFormat)
	}
	res, err := tx.ExecContext(ctx, `UPDATE issues
		SET owner = ?, assignment_expires_on = ?, revision = revision + 1, updated_at = ?
		WHERE id = ? AND deleted_at IS NULL
		  AND owner IS ? AND assignment_expires_on IS ?`,
		p.Actor, newExpiryText, nowText, issue.ID, observedOwner, observedExpiry)
	if err != nil {
		return db.ClaimResult{}, fmt.Errorf("update assignment: %w", err)
	}
	matched, err := res.RowsAffected()
	if err != nil {
		return db.ClaimResult{}, fmt.Errorf("assignment rows affected: %w", err)
	}
	if matched == 0 {
		return db.ClaimResult{Issue: issue, CurrentOwner: issue.Owner}, db.ErrAlreadyAssigned
	}
	if err := appendEvent(eventType, p.Actor, payload); err != nil {
		return db.ClaimResult{}, err
	}
	issue, _, err = lookupIssueForEvent(ctx, tx, p.IssueID)
	if err != nil {
		return db.ClaimResult{}, err
	}

	result := db.ClaimResult{
		Issue:         issue,
		Events:        events,
		Changed:       true,
		PreviousOwner: previousOwner,
	}
	result.Event = &result.Events[len(result.Events)-1]
	return result, nil
}

const readyPriorityOrderBy = ` ORDER BY COALESCE(i.priority, 5), i.updated_at DESC, i.id DESC`

func buildReadyIssuesQuery(ctx context.Context, projectID int64, filter db.ReadyIssuesFilter, at time.Time) (string, []any) {
	args := []any{projectID}
	var q strings.Builder
	q.WriteString(scheduledIssueSelect + `
		WHERE i.project_id = ? AND i.status = 'open' AND i.deleted_at IS NULL
		  AND COALESCE(json_extract(i.metadata, '$.someday'), 0) != 1
		  AND NOT EXISTS (
		    SELECT 1 FROM links l
		    JOIN issues blocker ON blocker.id = l.from_issue_id
		    JOIN projects bp ON bp.id = blocker.project_id
		    WHERE l.type = 'blocks' AND l.to_issue_id = i.id
		      AND ` + authorizedLinkPredicate(ctx, "l.", &args) + `
		      AND blocker.status = 'open' AND blocker.deleted_at IS NULL
		      AND bp.deleted_at IS NULL
		  )`)
	appendAllowedIssueIDsSQLite(&q, &args, filter.AllowedIssueIDs)
	q.WriteString(" AND " + authorizedIssuePredicate(ctx, "i.project_id", &args))
	appendIssueScopeSQLite(&q, &args, filter.IssueScope)

	// Apply owner filters
	if filter.Unowned {
		q.WriteString(` AND (i.owner IS NULL OR i.assignment_expires_on <= ?)`)
		args = append(args, at.UTC().Format(sqliteTimeFormat))
	} else if filter.Owner != "" {
		q.WriteString(` AND i.owner = ? AND (i.assignment_expires_on IS NULL OR i.assignment_expires_on > ?)`)
		args = append(args, filter.Owner, at.UTC().Format(sqliteTimeFormat))
	}

	// Apply label filters (must have ALL these labels)
	for _, label := range filter.Labels {
		q.WriteString(` AND EXISTS (SELECT 1 FROM issue_labels il WHERE il.issue_id = i.id AND il.label = ?)`)
		args = append(args, strings.ToLower(label))
	}

	// Apply exclude label filters (must NOT have any of these labels)
	for _, label := range filter.ExcludeLabels {
		q.WriteString(` AND NOT EXISTS (SELECT 1 FROM issue_labels il WHERE il.issue_id = i.id AND il.label = ?)`)
		args = append(args, strings.ToLower(label))
	}

	if filter.PriorityFirst {
		q.WriteString(readyPriorityOrderBy)
	} else {
		q.WriteString(` ORDER BY i.updated_at DESC, i.id DESC`)
	}
	return q.String(), args
}

// ReadyIssues returns actionable open issues with no open `blocks` predecessor,
// ordered by updated_at DESC. Issues marked someday=true or scheduled after
// their effective local date or instant are parked and excluded. limit==0 means
// no limit. Blockers may live in another project (links span projects, storage
// v16), but a blocker whose project is archived (projects.deleted_at IS NOT
// NULL) does not gate readiness — mirroring the child/close queries'
// archived-project exclusion, so an active issue is not stranded behind hidden
// archived work.
func (d *Store) ReadyIssues(ctx context.Context, projectID int64, limit int, filter db.ReadyIssuesFilter) ([]db.Issue, error) {
	return readyIssues(ctx, d, projectID, limit, filter)
}

func readyIssues(ctx context.Context, q readQuerier, projectID int64, limit int, filter db.ReadyIssuesFilter) ([]db.Issue, error) {
	at := filter.At
	if at.IsZero() {
		at = time.Now()
	}
	query, args := buildReadyIssuesQuery(ctx, projectID, filter, at)
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("ready issues: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []db.Issue
	for rows.Next() {
		i, recurrenceTimezone, err := scanScheduledIssue(ctx, rows)
		if err != nil {
			return nil, err
		}
		due, err := metadata.ScheduledOnDue(
			string(i.Metadata), at, scheduleDefaultTimezone(recurrenceTimezone, filter.DefaultTimezone),
		)
		if err != nil {
			return nil, fmt.Errorf("ready issue %s schedule: %w", i.UID, err)
		}
		if !due {
			continue
		}
		if i.AssignmentExpiresOn != nil && !i.AssignmentExpiresOn.After(at) {
			i.Owner = nil
			i.AssignmentExpiresOn = nil
		}
		out = append(out, i)
		if limit > 0 && len(out) == limit {
			break
		}
	}
	return out, rows.Err()
}

func buildReadyIssuesGlobalQuery(ctx context.Context, filter db.ReadyIssuesFilter, at time.Time) (string, []any) {
	args := []any{}
	var q strings.Builder
	q.WriteString(`SELECT ` + issueColumns + `, p.name AS project_name, schedule_recurrence.timezone
		FROM issues i
		JOIN projects p ON p.id = i.project_id
		LEFT JOIN recurrences schedule_recurrence ON schedule_recurrence.id = i.recurrence_id
		WHERE i.status = 'open' AND i.deleted_at IS NULL
		  AND p.deleted_at IS NULL
		  AND COALESCE(json_extract(i.metadata, '$.someday'), 0) != 1
		  AND NOT EXISTS (
		    SELECT 1 FROM links l
		    JOIN issues blocker ON blocker.id = l.from_issue_id
		    JOIN projects bp ON bp.id = blocker.project_id
		    WHERE l.type = 'blocks' AND l.to_issue_id = i.id
		      AND ` + authorizedLinkPredicate(ctx, "l.", &args) + `
		      AND blocker.status = 'open' AND blocker.deleted_at IS NULL
		      AND bp.deleted_at IS NULL
		  )`)
	appendAllowedIssueIDsSQLite(&q, &args, filter.AllowedIssueIDs)
	q.WriteString(" AND " + authorizedIssuePredicate(ctx, "i.project_id", &args))
	appendIssueScopeSQLite(&q, &args, filter.IssueScope)

	// Apply owner filters (same semantics as ReadyIssues)
	if filter.Unowned {
		q.WriteString(` AND (i.owner IS NULL OR i.assignment_expires_on <= ?)`)
		args = append(args, at.UTC().Format(sqliteTimeFormat))
	} else if filter.Owner != "" {
		q.WriteString(` AND i.owner = ? AND (i.assignment_expires_on IS NULL OR i.assignment_expires_on > ?)`)
		args = append(args, filter.Owner, at.UTC().Format(sqliteTimeFormat))
	}

	// Apply label filters (must have ALL these labels)
	for _, label := range filter.Labels {
		q.WriteString(` AND EXISTS (SELECT 1 FROM issue_labels il WHERE il.issue_id = i.id AND il.label = ?)`)
		args = append(args, strings.ToLower(label))
	}

	// Apply exclude label filters (must NOT have any of these labels)
	for _, label := range filter.ExcludeLabels {
		q.WriteString(` AND NOT EXISTS (SELECT 1 FROM issue_labels il WHERE il.issue_id = i.id AND il.label = ?)`)
		args = append(args, strings.ToLower(label))
	}

	if filter.PriorityFirst {
		q.WriteString(readyPriorityOrderBy)
	} else {
		q.WriteString(` ORDER BY i.updated_at DESC, i.id DESC`)
	}
	return q.String(), args
}

// ReadyIssuesGlobal returns ready issues across every non-archived project,
// each paired with its project name. "Ready" matches ReadyIssues: actionable,
// open, not soft-deleted, and not blocked by an open `blocks` predecessor in
// an active project. Issues from archived projects (projects.deleted_at IS NOT
// NULL) are excluded, and an open blocker in an archived project does not gate
// readiness. Ordering and filter semantics match ReadyIssues so behavior is
// consistent.
func (d *Store) ReadyIssuesGlobal(ctx context.Context, limit int, filter db.ReadyIssuesFilter) ([]db.ReadyGlobalIssue, error) {
	// The global row also carries the project name and linked recurrence
	// timezone, so build this projection from the shared issue columns.
	at := filter.At
	if at.IsZero() {
		at = time.Now()
	}
	query, args := buildReadyIssuesGlobalQuery(ctx, filter, at)
	rows, err := d.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("ready issues global: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []db.ReadyGlobalIssue
	for rows.Next() {
		var r db.ReadyGlobalIssue
		var recurrenceTimezone sql.NullString
		if err := rows.Scan(
			&r.ID, &r.UID, &r.ProjectID, &r.ProjectUID,
			&r.ShortID, &r.Title, &r.Body, &r.Status,
			&r.ClosedReason, &r.Owner, &r.AssignmentExpiresOn, &r.Priority, &r.Author,
			&r.Metadata, &r.Revision, &r.ContentRevision, &r.RecurrenceID, &r.OccurrenceKey,
			&r.CreatedAt, &r.UpdatedAt, &r.ClosedAt, &r.DeletedAt, &r.AttributionView,
			&r.ProjectName, &recurrenceTimezone,
		); err != nil {
			return nil, fmt.Errorf("scan ready global issue: %w", err)
		}
		due, err := metadata.ScheduledOnDue(
			string(r.Metadata), at, scheduleDefaultTimezone(recurrenceTimezone.String, filter.DefaultTimezone),
		)
		if err != nil {
			return nil, fmt.Errorf("ready global issue %s schedule: %w", r.UID, err)
		}
		if !due {
			continue
		}
		if r.AssignmentExpiresOn != nil && !r.AssignmentExpiresOn.After(at) {
			r.Owner = nil
			r.AssignmentExpiresOn = nil
		}
		handle, _ := db.IssueTeammate(r.Metadata)
		r.SourceFallback(r.Author, handle)
		db.RecordExposedIssue(ctx, r.ID)
		out = append(out, r)
		if limit > 0 && len(out) == limit {
			break
		}
	}
	return out, rows.Err()
}

func scheduleDefaultTimezone(recurrenceTimezone, daemonTimezone string) string {
	if recurrenceTimezone != "" {
		return recurrenceTimezone
	}
	return daemonTimezone
}

func (d *Store) insertEventTx(ctx context.Context, tx *sql.Tx, in eventInsert) (db.Event, error) {
	eventUID := in.UID
	var err error
	if eventUID == "" {
		eventUID, err = katauid.New()
		if err != nil {
			return db.Event{}, fmt.Errorf("generate event uid: %w", err)
		}
	}
	originInstanceUID := in.OriginInstanceUID
	if originInstanceUID == "" {
		originInstanceUID = d.instanceUID
	}
	now := time.Now().UTC()
	createdAt := now.Format(sqliteTimeFormat)
	if in.CreatedAt != "" {
		createdAt = in.CreatedAt
	}
	var eventHLC db.EventHLCTimestamp
	if in.HLC != nil {
		eventHLC = *in.HLC
	} else {
		eventHLC, err = nextEventHLC(ctx, tx, now)
		if err != nil {
			return db.Event{}, fmt.Errorf("next event hlc: %w", err)
		}
	}
	projectUID, projectName, err := eventProjectIdentityTx(ctx, tx, in.ProjectID, in.ProjectUID, in.ProjectName)
	if err != nil {
		return db.Event{}, err
	}
	// Explicit event identity belongs to replay/ingest; never rewrite its bytes.
	if in.UID == "" && in.OriginInstanceUID == "" && in.ContentHash == "" {
		in.Payload, err = db.StampEventTeammate(ctx, in.Type, in.Payload)
		if err != nil {
			return db.Event{}, err
		}
		in.Payload, err = db.StampEventTranscript(ctx, in.Type, projectName, in.Payload)
		if err != nil {
			return db.Event{}, err
		}
	}
	issueUID, err := eventIssueUIDTx(ctx, tx, in.IssueID, in.IssueUID)
	if err != nil {
		return db.Event{}, err
	}
	relatedIssueUID, err := eventIssueUIDTx(ctx, tx, in.RelatedIssueID, in.RelatedIssueUID)
	if err != nil {
		return db.Event{}, err
	}
	contentHash := in.ContentHash
	eventActor := in.Actor
	if contentHash == "" {
		if in.Type != db.ProjectScopeResetEventType && in.Type != db.ProjectInboxUpdatedEventType {
			eventActor, err = d.effectiveLocalEventActorTx(ctx, tx, in.ProjectID, originInstanceUID, eventActor)
			if err != nil {
				return db.Event{}, err
			}
		}
		contentHash, err = db.EventContentHash(db.EventHashInput{
			UID:               eventUID,
			OriginInstanceUID: originInstanceUID,
			ProjectUID:        projectUID,
			ProjectName:       projectName,
			IssueUID:          issueUID,
			RelatedIssueUID:   relatedIssueUID,
			Type:              in.Type,
			Actor:             eventActor,
			HLCPhysicalMS:     eventHLC.PhysicalMS,
			HLCCounter:        eventHLC.Counter,
			CreatedAt:         createdAt,
			Payload:           jsontext.Value(in.Payload),
		})
		if err != nil {
			return db.Event{}, fmt.Errorf("content hash: %w", err)
		}
	}
	res, err := tx.ExecContext(ctx,
		`INSERT INTO events(
		   uid, origin_instance_uid, project_id, project_name,
		   issue_id, issue_uid, related_issue_id, related_issue_uid,
		   type, actor, payload, hlc_physical_ms, hlc_counter, content_hash, created_at
		 )
		 VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		eventUID, originInstanceUID,
		in.ProjectID, projectName,
		in.IssueID, stringPtrValue(issueUID),
		in.RelatedIssueID, stringPtrValue(relatedIssueUID),
		in.Type, eventActor, in.Payload,
		eventHLC.PhysicalMS, eventHLC.Counter, contentHash, createdAt)
	if err != nil {
		return db.Event{}, fmt.Errorf("insert event: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return db.Event{}, err
	}
	e, err := scanEvent(tx.QueryRowContext(ctx, eventSelectByID, id))
	if err != nil {
		return db.Event{}, fmt.Errorf("read event: %w", err)
	}
	if in.Type != db.ProjectScopeResetEventType && in.Type != db.ProjectInboxUpdatedEventType && (!in.SkipRelay || in.Type != "issue.close_history") {
		if in.ContentHash == "" {
			if err := d.recordNativeRootAttributionTx(ctx, tx, e); err != nil {
				return db.Event{}, err
			}
		} else if err := d.attachStoredRootReceiptTx(ctx, tx, e); err != nil {
			return db.Event{}, err
		}
	}
	if !in.SkipRelay && in.Type != db.ProjectScopeResetEventType && in.Type != db.ProjectInboxUpdatedEventType {
		if err := d.queueRelaySourceTx(ctx, tx, e); err != nil {
			return db.Event{}, err
		}
	}
	return e, nil
}

type eventScanner interface {
	Scan(dest ...any) error
}

func scanEvent(scanner eventScanner) (db.Event, error) {
	var e db.Event
	err := scanner.Scan(&e.ID, &e.UID, &e.OriginInstanceUID, &e.ProjectID, &e.ProjectUID, &e.ProjectName, &e.IssueID,
		&e.IssueUID, &e.IssueShortID, &e.RelatedIssueID, &e.RelatedIssueUID, &e.RelatedIssueShortID,
		&e.Type, &e.Actor, &e.Payload, &e.HLCPhysicalMS, &e.HLCCounter, &e.ContentHash, &e.CreatedAt)
	return e, err
}

func nextEventHLC(ctx context.Context, tx *sql.Tx, now time.Time) (db.EventHLCTimestamp, error) {
	var last db.EventHLCTimestamp
	err := tx.QueryRowContext(ctx, `
		SELECT hlc_physical_ms, hlc_counter
		  FROM events
		 ORDER BY hlc_physical_ms DESC, hlc_counter DESC
		 LIMIT 1`).Scan(&last.PhysicalMS, &last.Counter)
	if errors.Is(err, sql.ErrNoRows) {
		return db.NextEventHLCValue(db.EventHLCTimestamp{}, now), nil
	}
	if err != nil {
		return db.EventHLCTimestamp{}, err
	}
	return db.NextEventHLCValue(last, now), nil
}

func eventProjectIdentityTx(ctx context.Context, tx *sql.Tx, projectID int64, projectUID, projectName string) (string, string, error) {
	if projectUID != "" && projectName != "" {
		return projectUID, projectName, nil
	}
	var storedUID, storedName string
	if err := tx.QueryRowContext(ctx,
		`SELECT uid, name FROM projects WHERE id = ?`, projectID).
		Scan(&storedUID, &storedName); err != nil {
		return "", "", fmt.Errorf("resolve event project identity: %w", err)
	}
	if projectUID == "" {
		projectUID = storedUID
	}
	if projectName == "" {
		projectName = storedName
	}
	return projectUID, projectName, nil
}

func eventIssueUIDTx(ctx context.Context, tx *sql.Tx, issueID *int64, issueUID *string) (*string, error) {
	if issueUID != nil && *issueUID != "" {
		return issueUID, nil
	}
	if issueID == nil {
		return nil, nil
	}
	var storedUID string
	if err := tx.QueryRowContext(ctx,
		`SELECT uid FROM issues WHERE id = ?`, *issueID).Scan(&storedUID); err != nil {
		return nil, fmt.Errorf("resolve event issue uid: %w", err)
	}
	return &storedUID, nil
}

// eventSelectByID reads a single event by id with the same shape EventsAfter
// and EventsInWindow produce — the issue and related_issue short_ids are
// LEFT JOINed from the live `issues` table so mutation responses (which
// scan their inserted event through this query) carry the same wire shape
// as events streamed via poll/SSE.
const eventSelectByID = eventSelect + `
 WHERE e.id = ?`

const eventSelect = `SELECT e.id, e.uid, e.origin_instance_uid, e.project_id, p.uid, e.project_name,
       e.issue_id, e.issue_uid, i.short_id, e.related_issue_id, e.related_issue_uid, ri.short_id,
       e.type, e.actor, e.payload, e.hlc_physical_ms, e.hlc_counter, e.content_hash, e.created_at
  FROM events e
  JOIN projects p ON p.id = e.project_id
  LEFT JOIN issues i ON i.id = e.issue_id OR (e.issue_id IS NULL AND e.issue_uid IS NOT NULL AND i.uid = e.issue_uid)
  LEFT JOIN issues ri ON ri.id = e.related_issue_id OR (e.related_issue_id IS NULL AND e.related_issue_uid IS NOT NULL AND ri.uid = e.related_issue_uid)`

func stringPtrValue(s *string) any {
	if s == nil {
		return nil
	}
	return *s
}
