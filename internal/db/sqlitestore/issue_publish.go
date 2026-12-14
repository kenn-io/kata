package sqlitestore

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
	Time: func(t time.Time) any { return t.UTC().Format(sqliteTimeFormat) },
	Binding: func(ctx context.Context, tx db.Transaction, projectID int64) (db.IssueSyncBinding, error) {
		return issueSyncBindingByProject(ctx, tx, projectID)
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
		return importMappingBySource(ctx, tx, projectID, source, "issue", externalID)
	},
	AdoptMapping: func(ctx context.Context, tx *sql.Tx, projectID int64, source, externalID string, legacy []string) (db.ImportMapping, bool, error) {
		return adoptImportMapping(ctx, tx, projectID, source, "issue", externalID, legacy)
	},
}

func (d *Store) publicationSQL() db.IssuePublicationSQL {
	a := publications
	a.Transact = func(ctx context.Context, projectID int64, run func(*sql.Tx) error) error {
		return d.RetryTransient(ctx, func() error {
			tx, err := d.BeginTx(ctx, nil)
			if err != nil {
				return err
			}
			defer func() { _ = tx.Rollback() }()
			// Take the write lock before reading the journal.
			if _, err := tx.ExecContext(ctx, `UPDATE projects SET id=id WHERE id=$1`, projectID); err != nil {
				return err
			}
			if err := run(tx); err != nil {
				return err
			}
			return tx.Commit()
		})
	}
	a.InsertEvent = func(ctx context.Context, tx *sql.Tx, g db.IssuePublicationGuard, eventType, actor, payload string) (db.Event, error) {
		return d.insertEventTx(ctx, tx, eventInsert{ProjectID: g.ProjectID, ProjectUID: g.ProjectUID, IssueID: &g.IssueID, IssueUID: &g.IssueUID, Type: eventType, Actor: actor, Payload: payload, SkipRelay: true})
	}
	return a
}

// PendingIssuePublication reads the project's unfinished publication, if any.
func (d *Store) PendingIssuePublication(ctx context.Context, projectID int64) (*db.IssuePublication, error) {
	return publications.PendingIssuePublication(ctx, d, projectID)
}

// ClaimIssuePublication claims the binding for publishing or recovering one issue.
func (d *Store) ClaimIssuePublication(ctx context.Context, in db.IssuePublicationClaimParams) (db.IssuePublicationClaim, error) {
	return d.publicationSQL().ClaimIssuePublication(ctx, in)
}

// BeginIssuePublication records the attempt before its single remote create.
func (d *Store) BeginIssuePublication(ctx context.Context, g db.IssuePublicationGuard, attemptUID string) (db.IssuePublication, error) {
	return d.publicationSQL().BeginIssuePublication(ctx, g, attemptUID)
}

// RecordIssuePublicationCreated keeps a confirmed remote identity.
func (d *Store) RecordIssuePublicationCreated(ctx context.Context, g db.IssuePublicationGuard, attemptUID string, remote db.IssuePublicationRemote) error {
	return d.publicationSQL().RecordIssuePublicationCreated(ctx, g, attemptUID, remote)
}

// AttachIssuePublication links the verified remote object to the claimed issue.
func (d *Store) AttachIssuePublication(ctx context.Context, in db.IssuePublicationAttach) (db.ImportMapping, []db.Event, error) {
	return d.publicationSQL().AttachIssuePublication(ctx, in)
}

// ResolveIssuePublication clears an attempt attested to have created nothing.
func (d *Store) ResolveIssuePublication(ctx context.Context, in db.IssuePublicationResolve) ([]db.Event, error) {
	return d.publicationSQL().ResolveIssuePublication(ctx, in)
}

// ReleaseIssuePublication returns the guard's sync claim.
func (d *Store) ReleaseIssuePublication(ctx context.Context, g db.IssuePublicationGuard) error {
	return d.publicationSQL().ReleaseIssuePublication(ctx, g)
}

// LinkIssueStatus attaches an existing block to a native issue.
func (d *Store) LinkIssueStatus(ctx context.Context, p db.IssueStatusLinkParams) (db.ImportMapping, []db.Event, error) {
	return d.publicationSQL().LinkIssueStatus(ctx, p)
}

// UnlinkIssueStatus removes an issue’s block mapping and pending intent.
func (d *Store) UnlinkIssueStatus(ctx context.Context, p db.IssueStatusLinkParams) (db.ImportMapping, []db.Event, error) {
	return d.publicationSQL().UnlinkIssueStatus(ctx, p)
}
