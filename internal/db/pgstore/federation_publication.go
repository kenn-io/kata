package pgstore

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"

	"go.kenn.io/kata/internal/db"
)

var _ db.FederationPublicationStore = (*Store)(nil)

// The marker is immutable and account-bound. It carries no credential and is
// never portable content. Retries resolve its project by numeric ID and UID,
// independently of subsequent project names, edits, or relay configuration.
type publicationCompletion struct {
	OperationUID, Digest, SourceInstanceUID, ProjectUID, TargetInstanceUID, Account string
	ProjectID                                                                       int64
}

// errPublicationRolledBack ends a preflight transaction after every check passed.
var errPublicationRolledBack = errors.New("publication preflight rolled back")

// PublishFederationProject writes the project and frozen history in one transaction.
func (s *Store) PublishFederationProject(ctx context.Context, p db.FederationPublication, account string) (db.FederationPublicationResult, error) {
	return s.publishFederationProject(ctx, p, account, true)
}

// publishFederationProject commits the publication, or rolls it back after
// every check has passed when commit is false.
func (s *Store) publishFederationProject(ctx context.Context, p db.FederationPublication, account string, commit bool) (db.FederationPublicationResult, error) {
	if err := db.ValidateFederationPublicationRequest(p, account, s.instanceUID); err != nil {
		return db.FederationPublicationResult{}, err
	}
	// The wire codec owns canonical digest/64 MiB validation. Pure record and
	// projection checks happen above, before the native writer/event locks.
	var result db.FederationPublicationResult
	err := s.withSerializableTx(ctx, func(tx *sql.Tx) error {
		result = db.FederationPublicationResult{}
		// Preserve the native policy coordination order and reserve its eventual
		// revision update before taking the event ordering lock.
		if err := lockProjectAccessExclusive(ctx, tx); err != nil {
			return err
		}
		var err error
		result, err = s.publishFederationProjectTx(ctx, tx, p, account)
		if err == nil && !commit {
			err = errPublicationRolledBack
		}
		return err
	})
	var state interface{ SQLState() string }
	if errors.As(err, &state) && state.SQLState() == "23505" {
		err = db.ErrFederationPublicationConflict
	}
	if errors.Is(err, errPublicationRolledBack) {
		err = nil
	}
	return result, err
}

func (s *Store) publishFederationProjectTx(ctx context.Context, tx *sql.Tx, p db.FederationPublication, account string) (db.FederationPublicationResult, error) {
	var result db.FederationPublicationResult
	want := publicationCompletion{OperationUID: p.OperationUID, Digest: p.Digest, SourceInstanceUID: p.SourceInstanceUID, ProjectUID: p.ProjectUID, TargetInstanceUID: p.TargetInstanceUID, Account: account}
	var raw string
	err := tx.QueryRowContext(ctx, `SELECT value FROM meta WHERE key=$1`, db.FederationPublicationPrefix+p.OperationUID).Scan(&raw)
	if err == nil {
		var retained publicationCompletion
		if json.Unmarshal([]byte(raw), &retained, json.RejectUnknownMembers(true)) != nil || retained.ProjectID <= 0 {
			return result, db.ErrFederationPublicationConflict
		}
		want.ProjectID = retained.ProjectID
		if retained != want {
			return result, db.ErrFederationPublicationConflict
		}
		result.Project, err = scanProject(tx.QueryRowContext(ctx, projectSelect+` WHERE id=$1`, retained.ProjectID))
		if errors.Is(err, db.ErrNotFound) || (err == nil && result.Project.UID != retained.ProjectUID) {
			return db.FederationPublicationResult{}, db.ErrFederationPublicationConflict
		}
		result.Replayed = true
		return result, err
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return result, err
	}
	var collision int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM projects WHERE uid=$1 OR name=$2`, p.ProjectUID, p.ProjectName).Scan(&collision); err != nil {
		return result, err
	}
	if collision != 0 {
		return result, db.ErrFederationPublicationConflict
	}
	// Explicit source-to-target maps never consult unrelated destination rows.
	// Only numeric keys change; payloads, UIDs, short IDs, hashes and clocks stay.
	issueIDs := map[int64]int64{}
	var projectID int64
	eventsLocked := false
	for _, record := range db.OrderImportRecords(p.Records) {
		switch r := record.(type) {
		case *db.ProjectExport:
			row := *r
			row.ID, err = s.reserveIdentityValue(ctx, tx, "projects", "id")
			if err != nil {
				return result, err
			}
			if err = pgInsertReplayProject(ctx, tx, &row, p.ProjectName); err != nil {
				return result, err
			}
			projectID = row.ID
		case *db.IssueExport:
			row := *r
			row.ProjectID = projectID
			row.ID, err = s.reserveIdentityValue(ctx, tx, "issues", "id")
			if err != nil {
				return result, err
			}
			if err = pgReplayIssue(ctx, tx, &row); err != nil {
				return result, err
			}
			issueIDs[r.ID] = row.ID
		case *db.CommentExport:
			row := *r
			row.IssueID = issueIDs[r.IssueID]
			if row.IssueID == 0 {
				return result, db.ErrFederationPublicationInvalid
			}
			row.ID, err = s.reserveIdentityValue(ctx, tx, "comments", "id")
			if err != nil {
				return result, err
			}
			if err = pgReplayComment(ctx, tx, &row); err != nil {
				return result, err
			}
		case *db.IssueLabelExport:
			row := *r
			row.IssueID = issueIDs[r.IssueID]
			if row.IssueID == 0 {
				return result, db.ErrFederationPublicationInvalid
			}
			if err = pgReplayLabel(ctx, tx, &row); err != nil {
				return result, err
			}
		case *db.LinkExport:
			row := *r
			row.FromIssueID = issueIDs[r.FromIssueID]
			row.ToIssueID = issueIDs[r.ToIssueID]
			if row.FromIssueID == 0 || row.ToIssueID == 0 {
				return result, db.ErrFederationPublicationInvalid
			}
			if row.Type == "related" && row.FromIssueID > row.ToIssueID {
				row.FromIssueID, row.ToIssueID = row.ToIssueID, row.FromIssueID
				row.FromIssueUID, row.ToIssueUID = row.ToIssueUID, row.FromIssueUID
			}
			row.ID, err = s.reserveIdentityValue(ctx, tx, "links", "id")
			if err != nil {
				return result, err
			}
			if err = pgInsertReplayLink(ctx, tx, &row); err != nil {
				return result, err
			}
		case *db.EventExport:
			row := *r
			// All imported IDs are allocated in source order under the native lock.
			if !eventsLocked {
				if err = lockEventSequenceTx(ctx, tx); err != nil {
					return result, err
				}
				eventsLocked = true
			}
			row.ID, err = s.reserveIdentityValue(ctx, tx, "events", "id")
			if err != nil {
				return result, err
			}
			row.ProjectID = projectID
			if r.IssueID != nil {
				mapped := issueIDs[*r.IssueID]
				if mapped == 0 {
					return result, db.ErrFederationPublicationInvalid
				}
				row.IssueID = &mapped
			}
			if r.RelatedIssueID != nil {
				mapped := issueIDs[*r.RelatedIssueID]
				if mapped == 0 {
					return result, db.ErrFederationPublicationInvalid
				}
				row.RelatedIssueID = &mapped
			}
			if err = pgReplayEvent(ctx, tx, &row, db.ImportOptions{}); err != nil {
				return result, err
			}
			// The clock reader sees only committed events, so carry this
			// transaction's imported clocks to the catalog event below.
			if err = recordEventHLCTx(ctx, tx, db.EventHLCTimestamp{PhysicalMS: row.HLCPhysicalMS, Counter: row.HLCCounter}); err != nil {
				return result, err
			}
		default:
			return result, db.ErrFederationPublicationInvalid
		}
	}
	result.Project, err = scanProject(tx.QueryRowContext(ctx, projectSelect+` WHERE id=$1`, projectID))
	if err != nil {
		return result, err
	}
	payload, err := json.Marshal(struct {
		Name string `json:"name"`
	}{Name: p.ProjectName})
	if err != nil {
		return result, err
	}
	event, err := s.insertEventTx(ctx, tx, eventInsert{ProjectID: projectID, ProjectUID: p.ProjectUID, ProjectName: p.ProjectName, Type: "project.created", Actor: account, Payload: string(payload)})
	if err != nil {
		return result, err
	}
	// Enable federation before publication commits and check the resulting
	// checkpoint, so an oversized project is rejected atomically.
	const capacitySavepoint = "federation_publication_capacity"
	if _, err := tx.ExecContext(ctx, `SAVEPOINT `+capacitySavepoint); err != nil {
		return result, err
	}
	if _, err := s.enableProjectFederationTx(ctx, tx, projectID, account); err != nil {
		return result, err
	}
	size, err := s.relayCheckpointSizeTx(ctx, tx, result.Project, account)
	if err != nil {
		return result, err
	}
	if err = size.CapacityError(p.ProjectUID); err != nil {
		return result, fmt.Errorf("%w: %w", db.ErrFederationPublicationTooLarge, err)
	}
	if _, err := tx.ExecContext(ctx, `RELEASE SAVEPOINT `+capacitySavepoint); err != nil {
		return result, err
	}
	want.ProjectID = projectID
	marker, err := json.Marshal(want)
	if err != nil {
		return result, err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO meta(key,value) VALUES($1,$2)`, db.FederationPublicationPrefix+p.OperationUID, string(marker)); err != nil {
		return result, err
	}
	if err = bumpProjectAccess(ctx, tx); err != nil {
		return result, err
	}
	// Only this event is delivered by the caller. Historical rows never become
	// newly emitted hook actions.
	result.CatalogEvent = &event
	return result, nil
}

// CheckFederationPublicationCollisions runs the whole publication, including
// the post-enable capacity check, in a transaction that always rolls back.
func (s *Store) CheckFederationPublicationCollisions(ctx context.Context, p db.FederationPublication) error {
	return db.ErrorOnly(s.publishFederationProject(ctx, p, db.FederationPublicationPreflightAccount, false))
}
