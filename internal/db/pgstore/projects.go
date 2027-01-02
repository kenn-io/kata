package pgstore

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"time"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/feddb"
	katauid "go.kenn.io/kata/internal/uid"
)

const projectSelect = `SELECT id, uid, name, metadata, revision, created_at, deleted_at FROM projects`

var projectSelectWithInbox = `SELECT id, uid, name, metadata, revision, created_at, deleted_at, ` + db.EffectiveInboxProjectUIDSubquery(true) + ` FROM projects`

const storedTimeFormat = "2006-01-02T15:04:05.000Z"
const externalObservationTimeFormat = "2006-01-02T15:04:05.000000000Z"

// importedCommentTimeFormat preserves sub-millisecond comment ordering at
// PostgreSQL's timestamptz resolution. Imported comment storage and their
// issue.commented payloads must use the same formatter so replay and
// federation consumers reconstruct the stored instant exactly.
const importedCommentTimeFormat = "2006-01-02T15:04:05.000000Z"

func formatImportedCommentTime(value time.Time) string {
	return value.UTC().Truncate(time.Microsecond).Format(importedCommentTimeFormat)
}

type rowScanner interface {
	Scan(...any) error
}

// CreateProject inserts a project with a new stable UID.
func (s *Store) CreateProject(ctx context.Context, name string) (db.Project, error) {
	project, _, err := s.CreateProjectAndEvent(ctx, name, db.SystemActor)
	return project, err
}

// CreateProjectAndEvent inserts a project and returns its committed event.
func (s *Store) CreateProjectAndEvent(ctx context.Context, name, actor string) (db.Project, db.Event, error) {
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
	return s.createProjectWithUID(ctx, name, projectUID, actor)
}

// CreateProjectWithUID inserts a project with a caller-supplied stable UID.
func (s *Store) CreateProjectWithUID(ctx context.Context, name, projectUID string) (db.Project, error) {
	project, _, err := s.CreateProjectWithUIDAndEvent(ctx, name, projectUID, db.SystemActor)
	return project, err
}

// CreateProjectWithUIDAndEvent inserts a stable-UID project and returns its committed event.
func (s *Store) CreateProjectWithUIDAndEvent(ctx context.Context, name, projectUID, actor string) (db.Project, db.Event, error) {
	if actor == "" {
		actor = db.SystemActor
	}
	return s.createProjectWithUID(ctx, name, projectUID, actor)
}

func (s *Store) createProjectWithUID(ctx context.Context, name, projectUID, actor string) (db.Project, db.Event, error) {
	if name == db.SystemProjectName {
		return db.Project{}, db.Event{}, fmt.Errorf("create project: reserved project name %q", name)
	}
	if projectUID == db.SystemProjectUID {
		return db.Project{}, db.Event{}, fmt.Errorf("create project: reserved project uid %q", projectUID)
	}
	if !katauid.Valid(projectUID) {
		return db.Project{}, db.Event{}, fmt.Errorf("invalid project uid %q", projectUID)
	}
	var (
		project db.Project
		event   db.Event
	)
	err := s.withSerializableTx(ctx, func(tx *sql.Tx) error {
		var err error
		project, err = scanProject(tx.QueryRowContext(ctx,
			`INSERT INTO projects(uid, name) VALUES($1, $2) `+
				`RETURNING id, uid, name, metadata, revision, created_at, deleted_at`,
			projectUID, name))
		if err != nil {
			return err
		}
		payload, err := json.Marshal(struct {
			Name string `json:"name"`
		}{Name: project.Name})
		if err != nil {
			return fmt.Errorf("marshal project created event: %w", err)
		}
		event, err = s.insertEventTx(ctx, tx, eventInsert{
			ProjectID: project.ID, ProjectUID: project.UID, ProjectName: project.Name,
			Type: "project.created", Actor: actor, Payload: string(payload),
		})
		if err != nil {
			return err
		}
		if err := bumpProjectAccess(ctx, tx); err != nil {
			return fmt.Errorf("advance project access revision after project creation: %w", err)
		}
		return nil
	})
	return project, event, err
}

func attachLocalInbox(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, project db.Project, err error) (db.Project, error) {
	if err != nil {
		return db.Project{}, err
	}
	inboxUID, err := db.EffectiveInboxProjectUID(ctx, q, true)
	if err != nil {
		return db.Project{}, mapSQLError(err, nil)
	}
	db.OverlayLocalInboxMetadata(&project, inboxUID)
	return project, nil
}

// ProjectByID returns active or archived projects while hiding the system row.
func (s *Store) ProjectByID(ctx context.Context, id int64) (db.Project, error) {
	return visibleProject(scanProjectWithInbox(s.QueryRowContext(ctx, projectSelectWithInbox+` WHERE id = $1`, id)))
}

// ProjectByName returns only active projects.
func (s *Store) ProjectByName(ctx context.Context, name string) (db.Project, error) {
	return visibleProject(scanProjectWithInbox(s.QueryRowContext(ctx,
		projectSelectWithInbox+` WHERE name = $1 AND deleted_at IS NULL`, name)))
}

// ProjectByNameIncludingArchived returns active or archived projects.
func (s *Store) ProjectByNameIncludingArchived(ctx context.Context, name string) (db.Project, error) {
	return visibleProject(scanProjectWithInbox(s.QueryRowContext(ctx, projectSelectWithInbox+` WHERE name = $1`, name)))
}

// IsFederationRetainedProject reports whether a project is a retained placeholder.
func (s *Store) IsFederationRetainedProject(ctx context.Context, uid string) (bool, error) {
	return feddb.IsFederationRetainedProject(ctx, s, uid)
}

// ProjectByUID returns active or archived projects by stable identity.
func (s *Store) ProjectByUID(ctx context.Context, uid string) (db.Project, error) {
	return visibleProject(scanProjectWithInbox(s.QueryRowContext(ctx, projectSelectWithInbox+` WHERE uid = $1`, uid)))
}

// ProjectByUIDTx resolves a project on the caller's transaction.
func (s *Store) ProjectByUIDTx(ctx context.Context, tx db.Transaction, uid string) (db.Project, error) {
	return visibleProject(scanProjectWithInbox(tx.QueryRowContext(ctx, projectSelectWithInbox+` WHERE uid = $1`, uid)))
}

// projectNameConstraint maps the unique project name to its domain error.
var projectNameConstraint = map[string]error{"projects_name_key": db.ErrProjectNameExists}

// RenameProject changes only the canonical name.
func (s *Store) RenameProject(ctx context.Context, id int64, name string) (db.Project, error) {
	project, _, _, err := s.RenameProjectAndEvent(ctx, id, name, db.SystemActor)
	return project, err
}

// RenameProjectAndEvent renames a project and returns its committed event.
func (s *Store) RenameProjectAndEvent(ctx context.Context, id int64, name, actor string) (db.Project, *db.Event, bool, error) {
	if actor == "" {
		actor = db.SystemActor
	}
	if name == db.SystemProjectName {
		return db.Project{}, nil, false, fmt.Errorf("rename project: reserved project name %q", name)
	}
	var (
		project db.Project
		event   *db.Event
		changed bool
	)
	err := s.withSerializableTx(ctx, func(tx *sql.Tx) error {
		current, err := scanProject(tx.QueryRowContext(ctx,
			projectSelect+` WHERE id = $1 FOR UPDATE`, id))
		if err != nil {
			return err
		}
		if current.Name == db.SystemProjectName || current.UID == db.SystemProjectUID {
			return db.ErrNotFound
		}
		if current.Name == name {
			project, err = attachLocalInbox(ctx, tx, current, nil)
			return err
		}
		project, err = scanProject(tx.QueryRowContext(ctx,
			`UPDATE projects SET name = $1 WHERE id = $2 `+
				`RETURNING id, uid, name, metadata, revision, created_at, deleted_at`, name, id))
		if err != nil {
			return mapSQLError(err, projectNameConstraint)
		}
		payload, err := json.Marshal(struct {
			From string `json:"from"`
			To   string `json:"to"`
		}{From: current.Name, To: project.Name})
		if err != nil {
			return fmt.Errorf("marshal project renamed event: %w", err)
		}
		inserted, err := s.insertEventTx(ctx, tx, eventInsert{
			ProjectID: project.ID, ProjectUID: project.UID, ProjectName: project.Name,
			Type: "project.renamed", Actor: actor, Payload: string(payload),
		})
		if err != nil {
			return err
		}
		project, err = attachLocalInbox(ctx, tx, project, nil)
		if err != nil {
			return err
		}
		event = &inserted
		changed = true
		return nil
	})
	project, err = visibleProject(project, err)
	return project, event, changed, err
}

// ListProjects returns active projects in row identity order.
func (s *Store) ListProjects(ctx context.Context) ([]db.Project, error) {
	return listProjects(ctx, s.QueryContext, false)
}

// ListProjectsIncludingArchived returns active and archived projects.
func (s *Store) ListProjectsIncludingArchived(ctx context.Context) ([]db.Project, error) {
	return listProjects(ctx, s.QueryContext, true)
}

// ListProjectsIncludingArchivedTx returns active and archived projects on the
// caller's transaction.
func (s *Store) ListProjectsIncludingArchivedTx(ctx context.Context, tx db.Transaction) ([]db.Project, error) {
	return listProjects(ctx, tx.QueryContext, true)
}

func listProjects(ctx context.Context, queryContext func(context.Context, string, ...any) (*sql.Rows, error), includeArchived bool) ([]db.Project, error) {
	query := projectSelectWithInbox + ` WHERE name <> $1`
	if !includeArchived {
		query += ` AND deleted_at IS NULL`
	}
	args := []any{db.SystemProjectName}
	query += " AND " + authorizedProjectPredicate(ctx, "uid", &args)
	query += ` ORDER BY id ASC`
	rows, err := queryContext(ctx, query, args...)
	if err != nil {
		return nil, mapSQLError(err, nil)
	}
	defer func() { _ = rows.Close() }()
	var projects []db.Project
	for rows.Next() {
		project, err := scanProjectWithInbox(rows)
		if err != nil {
			return nil, err
		}
		projects = append(projects, project)
	}
	if err := rows.Err(); err != nil {
		return nil, mapSQLError(err, nil)
	}
	return projects, nil
}

func visibleProject(project db.Project, err error) (db.Project, error) {
	if err != nil {
		return db.Project{}, err
	}
	if project.Name == db.SystemProjectName || project.UID == db.SystemProjectUID {
		return db.Project{}, db.ErrNotFound
	}
	return project, nil
}

func scanProject(row rowScanner) (db.Project, error) {
	var project db.Project
	var deletedAt storedNullTime
	err := row.Scan(
		&project.ID,
		&project.UID,
		&project.Name,
		&project.Metadata,
		&project.Revision,
		(*storedTime)(&project.CreatedAt),
		&deletedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return db.Project{}, db.ErrNotFound
	}
	if err != nil {
		return db.Project{}, mapSQLError(err, nil)
	}
	project.DeletedAt = deletedAt.Time
	return project, nil
}

func scanProjectWithInbox(row rowScanner) (db.Project, error) {
	var project db.Project
	var deletedAt storedNullTime
	var inboxUID string
	err := row.Scan(
		&project.ID,
		&project.UID,
		&project.Name,
		&project.Metadata,
		&project.Revision,
		(*storedTime)(&project.CreatedAt),
		&deletedAt,
		&inboxUID,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return db.Project{}, db.ErrNotFound
	}
	if err != nil {
		return db.Project{}, mapSQLError(err, nil)
	}
	project.DeletedAt = deletedAt.Time
	db.OverlayLocalInboxMetadata(&project, inboxUID)
	return project, nil
}

func parseStoredTime(value string) (time.Time, error) {
	for _, layout := range []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02 15:04:05.999999999-07:00",
		"2006-01-02 15:04:05.999999999",
		"2006-01-02 15:04:05",
	} {
		parsed, err := time.Parse(layout, value)
		if err == nil {
			return parsed, nil
		}
	}
	return time.Time{}, fmt.Errorf("invalid stored timestamp %q", value)
}

func formatStoredTime(value time.Time) string { return value.UTC().Format(storedTimeFormat) }

func formatExternalObservationTime(value time.Time) string {
	return value.UTC().Format(externalObservationTimeFormat)
}

func nowStoredTimestamp() string { return formatStoredTime(time.Now()) }
