package pgstore

import (
	"context"
	"database/sql"
	"time"

	"go.kenn.io/kata/internal/db"
)

var _ db.IssuePublicationStore = (*Store)(nil)

// publications carries the hooks that need no store, so guards inside other
// writers can call it directly.
var publications = db.IssuePublicationSQL{
	Postgres: true,
	Time:     func(t time.Time) any { return storedTime(t) },
	Binding: func(ctx context.Context, tx db.Transaction, projectID int64) (db.IssueSyncBinding, error) {
		return scanIssueSyncBinding(tx.QueryRowContext(ctx, issueSyncBindingSelect+` WHERE b.project_id=$1`, projectID))
	},
	Issue: func(ctx context.Context, tx *sql.Tx, projectID, issueID int64) (db.Issue, error) {
		return scanIssue(ctx, tx.QueryRowContext(ctx, issueSelect+` WHERE i.id=$1 AND i.project_id=$2 AND i.deleted_at IS NULL AND p.deleted_at IS NULL`, issueID, projectID))
	},
	RejectSpoke: func(ctx context.Context, tx *sql.Tx, projectID int64) error {
		return rejectFederationSpokeIssueSyncProject(ctx, tx, projectID)
	},
	MappingByID: func(ctx context.Context, tx *sql.Tx, id int64) (db.ImportMapping, error) {
		return scanImportMapping(tx.QueryRowContext(ctx, importMappingSelect+` WHERE id=$1`, id))
	},
	MappingBySource: func(ctx context.Context, tx *sql.Tx, projectID int64, source, externalID string) (db.ImportMapping, error) {
		return importMappingBySourceTx(ctx, tx, projectID, source, "issue", externalID)
	},
	AdoptMapping: func(ctx context.Context, tx *sql.Tx, projectID int64, source, externalID string, legacy []string) (db.ImportMapping, bool, error) {
		return adoptImportMappingTx(ctx, tx, projectID, source, "issue", externalID, legacy)
	},
}

func (s *Store) publicationSQL() db.IssuePublicationSQL {
	a := publications
	a.Transact = func(ctx context.Context, projectID int64, run func(*sql.Tx) error) error {
		return s.withSerializableTx(ctx, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock($1)`, projectID); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `SELECT id FROM projects WHERE id=$1 FOR UPDATE`, projectID); err != nil {
				return err
			}
			return run(tx)
		})
	}
	a.InsertEvent = func(ctx context.Context, tx *sql.Tx, g db.IssuePublicationGuard, eventType, actor, payload string) (db.Event, error) {
		var projectName string
		if err := tx.QueryRowContext(ctx, `SELECT name FROM projects WHERE id=$1 AND uid=$2`, g.ProjectID, g.ProjectUID).Scan(&projectName); err != nil {
			return db.Event{}, mapSQLError(err, nil)
		}
		return s.insertEventTx(ctx, tx, eventInsert{ProjectID: g.ProjectID, ProjectUID: g.ProjectUID, ProjectName: projectName, IssueID: &g.IssueID, IssueUID: &g.IssueUID, Type: eventType, Actor: actor, Payload: payload, SkipRelay: true})
	}
	return a
}

// PendingIssuePublication reads the project's unfinished publication, if any.
func (s *Store) PendingIssuePublication(ctx context.Context, projectID int64) (*db.IssuePublication, error) {
	return publications.PendingIssuePublication(ctx, s, projectID)
}

// ClaimIssuePublication claims the binding for publishing or recovering one issue.
func (s *Store) ClaimIssuePublication(ctx context.Context, in db.IssuePublicationClaimParams) (db.IssuePublicationClaim, error) {
	return s.publicationSQL().ClaimIssuePublication(ctx, in)
}

// BeginIssuePublication records the attempt before its single remote create.
func (s *Store) BeginIssuePublication(ctx context.Context, g db.IssuePublicationGuard, attemptUID string) (db.IssuePublication, error) {
	return s.publicationSQL().BeginIssuePublication(ctx, g, attemptUID)
}

// RecordIssuePublicationCreated keeps a confirmed remote identity.
func (s *Store) RecordIssuePublicationCreated(ctx context.Context, g db.IssuePublicationGuard, attemptUID string, remote db.IssuePublicationRemote) error {
	return s.publicationSQL().RecordIssuePublicationCreated(ctx, g, attemptUID, remote)
}

// AttachIssuePublication links the verified remote object to the claimed issue.
func (s *Store) AttachIssuePublication(ctx context.Context, in db.IssuePublicationAttach) (db.ImportMapping, []db.Event, error) {
	return s.publicationSQL().AttachIssuePublication(ctx, in)
}

// ResolveIssuePublication clears an attempt attested to have created nothing.
func (s *Store) ResolveIssuePublication(ctx context.Context, in db.IssuePublicationResolve) ([]db.Event, error) {
	return s.publicationSQL().ResolveIssuePublication(ctx, in)
}

// ReleaseIssuePublication returns the guard's sync claim.
func (s *Store) ReleaseIssuePublication(ctx context.Context, g db.IssuePublicationGuard) error {
	return s.publicationSQL().ReleaseIssuePublication(ctx, g)
}

// LinkIssueStatus attaches an existing block to a native issue.
func (s *Store) LinkIssueStatus(ctx context.Context, p db.IssueStatusLinkParams) (db.ImportMapping, []db.Event, error) {
	return s.publicationSQL().LinkIssueStatus(ctx, p)
}

// UnlinkIssueStatus removes an issue’s block mapping and pending intent.
func (s *Store) UnlinkIssueStatus(ctx context.Context, p db.IssueStatusLinkParams) (db.ImportMapping, []db.Event, error) {
	return s.publicationSQL().UnlinkIssueStatus(ctx, p)
}
