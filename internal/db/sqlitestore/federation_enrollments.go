package sqlitestore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"go.kenn.io/kata/internal/db"
)

// CreateFederationEnrollment inserts an active enrollment. When p.Token is
// empty, a fresh plaintext token is generated and returned without persisting.
func (d *Store) CreateFederationEnrollment(
	ctx context.Context,
	p db.CreateFederationEnrollmentParams,
) (db.CreatedFederationEnrollment, error) {
	prepared, err := db.PrepareFederationEnrollmentParams(p)
	if err != nil {
		return db.CreatedFederationEnrollment{}, err
	}
	return retryWrite1(ctx, d, func() (db.CreatedFederationEnrollment, error) {
		return d.createFederationEnrollment(ctx, prepared)
	})
}

// CreateProjectFederationEnrollment enables one hub project and creates its
// scoped enrollment in the same transaction.
func (d *Store) CreateProjectFederationEnrollment(
	ctx context.Context,
	p db.CreateFederationEnrollmentParams,
) (db.CreatedFederationEnrollment, error) {
	prepared, err := db.PrepareFederationEnrollmentParams(p)
	if err != nil {
		return db.CreatedFederationEnrollment{}, err
	}
	if prepared.Params.ProjectID == nil || *prepared.Params.ProjectID <= 0 {
		return db.CreatedFederationEnrollment{}, fmt.Errorf("project-scoped federation enrollment requires project id")
	}
	return retryWrite1(ctx, d, func() (db.CreatedFederationEnrollment, error) {
		return d.createProjectFederationEnrollment(ctx, prepared)
	})
}

// RotateFederationEnrollment revokes active grants for one spoke and project
// before inserting the caller-supplied replacement in the same transaction.
func (d *Store) RotateFederationEnrollment(
	ctx context.Context,
	p db.CreateFederationEnrollmentParams,
) (db.CreatedFederationEnrollment, error) {
	if p.Token == "" {
		return db.CreatedFederationEnrollment{}, fmt.Errorf("federation enrollment rotation requires replacement token")
	}
	prepared, err := db.PrepareFederationEnrollmentParams(p)
	if err != nil {
		return db.CreatedFederationEnrollment{}, err
	}
	if prepared.Params.ProjectID == nil || *prepared.Params.ProjectID <= 0 {
		return db.CreatedFederationEnrollment{}, fmt.Errorf(
			"federation enrollment rotation requires project id",
		)
	}
	return retryWrite1(ctx, d, func() (db.CreatedFederationEnrollment, error) {
		return d.rotateFederationEnrollment(ctx, prepared)
	})
}

func (d *Store) createFederationEnrollment(
	ctx context.Context,
	prepared db.PreparedFederationEnrollment,
) (db.CreatedFederationEnrollment, error) {
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return db.CreatedFederationEnrollment{}, err
	}
	defer func() { _ = tx.Rollback() }()
	created, err := createFederationEnrollmentTx(ctx, tx, prepared)
	if err != nil {
		return db.CreatedFederationEnrollment{}, err
	}
	if err := tx.Commit(); err != nil {
		return db.CreatedFederationEnrollment{}, err
	}
	return created, nil
}

func (d *Store) rotateFederationEnrollment(
	ctx context.Context,
	prepared db.PreparedFederationEnrollment,
) (db.CreatedFederationEnrollment, error) {
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return db.CreatedFederationEnrollment{}, err
	}
	defer func() { _ = tx.Rollback() }()

	p := prepared.Params
	existing, err := scanFederationEnrollment(tx.QueryRowContext(ctx,
		federationEnrollmentSelect+` WHERE token_hash = ?`, db.FederationTokenHash(p.Token)))
	matched := err == nil
	if matched {
		if !db.FederationEnrollmentMatchesCreate(existing, p) {
			return db.CreatedFederationEnrollment{}, db.ErrFederationEnrollmentTokenConflict
		}
	} else if !errors.Is(err, db.ErrNotFound) {
		return db.CreatedFederationEnrollment{}, err
	} else if d.rotationStage != nil {
		if err := d.rotationStage(ctx); err != nil {
			return db.CreatedFederationEnrollment{}, err
		}
	}

	// Legacy rotation cannot revoke or downgrade a negotiated relay.
	if err := lockProjectAccess(ctx, tx); err != nil {
		return db.CreatedFederationEnrollment{}, err
	}
	var relay bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM federation_enrollments WHERE spoke_instance_uid=? AND project_id=? AND revoked_at IS NULL AND relay_protocol_version<>0)`, p.SpokeInstanceUID, *p.ProjectID).Scan(&relay); err != nil {
		return db.CreatedFederationEnrollment{}, err
	}
	if relay {
		return db.CreatedFederationEnrollment{}, db.ErrFederationEnrollmentTokenConflict
	}

	if _, err := tx.ExecContext(ctx, `
		UPDATE federation_enrollments
		   SET revoked_at = strftime('%Y-%m-%dT%H:%M:%fZ','now'),
		       updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
		 WHERE revoked_at IS NULL
		   AND spoke_instance_uid = ?
		   AND project_id = ?
		   AND token_hash <> ?`,
		p.SpokeInstanceUID, *p.ProjectID, db.FederationTokenHash(p.Token)); err != nil {
		return db.CreatedFederationEnrollment{}, fmt.Errorf("revoke federation enrollments for rotation: %w", err)
	}
	if matched {
		if err := tx.Commit(); err != nil {
			return db.CreatedFederationEnrollment{}, err
		}
		return db.CreatedFederationEnrollment{Enrollment: existing, Token: p.Token}, nil
	}
	created, err := createFederationEnrollmentTx(ctx, tx, prepared)
	if err != nil {
		return db.CreatedFederationEnrollment{}, err
	}
	if err := tx.Commit(); err != nil {
		return db.CreatedFederationEnrollment{}, err
	}
	return created, nil
}

func (d *Store) createProjectFederationEnrollment(
	ctx context.Context,
	prepared db.PreparedFederationEnrollment,
) (db.CreatedFederationEnrollment, error) {
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return db.CreatedFederationEnrollment{}, err
	}
	defer func() { _ = tx.Rollback() }()
	p := prepared.Params
	// Exact replay returns retained state without enabling an archived project.
	if prepared.ExplicitToken {
		existing, err := scanFederationEnrollment(tx.QueryRowContext(ctx,
			federationEnrollmentSelect+` WHERE token_hash = ?`, db.FederationTokenHash(p.Token)))
		if err == nil {
			if !db.FederationEnrollmentMatchesCreate(existing, p) {
				return db.CreatedFederationEnrollment{}, db.ErrFederationEnrollmentTokenConflict
			}
			if err := tx.Commit(); err != nil {
				return db.CreatedFederationEnrollment{}, err
			}
			return db.CreatedFederationEnrollment{Enrollment: existing, Token: p.Token}, nil
		}
		if !errors.Is(err, db.ErrNotFound) {
			return db.CreatedFederationEnrollment{}, err
		}
	}
	if _, err := d.enableProjectFederationTx(ctx, tx, *p.ProjectID, p.Actor); err != nil {
		return db.CreatedFederationEnrollment{}, err
	}
	created, err := createFederationEnrollmentTx(ctx, tx, prepared)
	if err != nil {
		return db.CreatedFederationEnrollment{}, err
	}
	if err := tx.Commit(); err != nil {
		return db.CreatedFederationEnrollment{}, err
	}
	return created, nil
}

func createFederationEnrollmentTx(ctx context.Context, tx *sql.Tx, prepared db.PreparedFederationEnrollment) (db.CreatedFederationEnrollment, error) {
	if prepared.Params.SpokeName != "" {
		if err := lockSpokeNames(ctx, tx); err != nil {
			return db.CreatedFederationEnrollment{}, err
		}
	}
	created, err := insertFederationEnrollmentTx(ctx, tx, prepared)
	if err != nil {
		return db.CreatedFederationEnrollment{}, err
	}
	if prepared.Params.SpokeName != "" {
		if err := db.WriteFederationSpokeName(ctx, tx, prepared.Params.SpokeInstanceUID, prepared.Params.SpokeName); err != nil {
			return db.CreatedFederationEnrollment{}, err
		}
	}
	return created, nil
}

func insertFederationEnrollmentTx(
	ctx context.Context,
	tx *sql.Tx,
	prepared db.PreparedFederationEnrollment,
) (db.CreatedFederationEnrollment, error) {
	p := prepared.Params
	if p.ProjectID != nil {
		if err := ensureAdoptionWritableTx(ctx, tx, *p.ProjectID); err != nil {
			return db.CreatedFederationEnrollment{}, err
		}
	}

	var projectID any
	if p.ProjectID != nil {
		projectID = *p.ProjectID
	}

	res, err := tx.ExecContext(ctx, `
		INSERT INTO federation_enrollments(
		  token_hash, spoke_instance_uid, project_id, capabilities, bound_actor,
		  allow_adoption_snapshot_authors
		)
		VALUES(?, ?, ?, ?, ?, ?)
		ON CONFLICT(token_hash) DO NOTHING`,
		db.FederationTokenHash(p.Token), p.SpokeInstanceUID, projectID, p.Capabilities, p.Actor,
		p.AllowAdoptionSnapshotAuthors)
	if err != nil {
		return db.CreatedFederationEnrollment{}, fmt.Errorf("create federation enrollment: %w", err)
	}
	inserted, err := res.RowsAffected()
	if err != nil {
		return db.CreatedFederationEnrollment{}, fmt.Errorf("federation enrollment rows affected: %w", err)
	}
	if inserted == 0 {
		if !prepared.ExplicitToken {
			return db.CreatedFederationEnrollment{}, fmt.Errorf("create federation enrollment: generated token collision")
		}
		enrollment, selectErr := scanFederationEnrollment(tx.QueryRowContext(ctx,
			federationEnrollmentSelect+` WHERE token_hash = ?`, db.FederationTokenHash(p.Token)))
		if selectErr != nil {
			return db.CreatedFederationEnrollment{}, selectErr
		}
		if !db.FederationEnrollmentMatchesCreate(enrollment, p) {
			return db.CreatedFederationEnrollment{}, db.ErrFederationEnrollmentTokenConflict
		}
		return db.CreatedFederationEnrollment{Enrollment: enrollment, Token: p.Token}, nil
	}
	id, err := res.LastInsertId()
	if err != nil {
		return db.CreatedFederationEnrollment{}, fmt.Errorf("federation enrollment last id: %w", err)
	}
	enrollment, err := federationEnrollmentByIDTx(ctx, tx, id)
	if err != nil {
		return db.CreatedFederationEnrollment{}, err
	}
	return db.CreatedFederationEnrollment{Enrollment: enrollment, Token: p.Token}, nil
}

// ListFederationEnrollments returns every enrollment row ordered by id.
func (d *Store) ListFederationEnrollments(ctx context.Context) ([]db.FederationEnrollment, error) {
	rows, err := d.QueryContext(ctx, federationEnrollmentSelect+` ORDER BY id ASC`)
	if err != nil {
		return nil, fmt.Errorf("list federation enrollments: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := []db.FederationEnrollment{}
	for rows.Next() {
		enrollment, err := scanFederationEnrollment(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, enrollment)
	}
	return out, rows.Err()
}

// ListProjectFederationEnrollments returns one project's enrollment rows in
// the same id order the global list emits, revoked rows included. The
// project_id predicate already excludes instance-scoped (NULL) enrollments;
// revoked_at stays out of the WHERE clause so retained history is visible.
func (d *Store) ListProjectFederationEnrollments(
	ctx context.Context, projectID int64,
) ([]db.FederationEnrollment, error) {
	rows, err := d.QueryContext(ctx,
		federationEnrollmentSelect+` WHERE project_id = ? ORDER BY id ASC`, projectID)
	if err != nil {
		return nil, fmt.Errorf("list project federation enrollments: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := []db.FederationEnrollment{}
	for rows.Next() {
		enrollment, err := scanFederationEnrollment(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, enrollment)
	}
	return out, rows.Err()
}

// FindActiveFederationEnrollment returns the newest active enrollment whose
// public correlation fields exactly match the request.
func (d *Store) FindActiveFederationEnrollment(
	ctx context.Context,
	p db.ActiveFederationEnrollmentParams,
) (db.FederationEnrollment, error) {
	return scanFederationEnrollment(d.QueryRowContext(ctx, federationEnrollmentSelect+`
		 WHERE project_id = ?
		   AND spoke_instance_uid = ?
		   AND capabilities = ?
		   AND bound_actor = ?
		   AND allow_adoption_snapshot_authors = ?
		   AND revoked_at IS NULL AND relay_protocol_version=0
		 ORDER BY id DESC
		 LIMIT 1`,
		p.ProjectID, p.SpokeInstanceUID, p.Capabilities, p.Actor,
		p.AllowAdoptionSnapshotAuthors))
}

// RevokeFederationEnrollment marks an enrollment inactive. Revocation is
// one-way; repeated calls leave the original revoked_at intact. A relay
// grant's delivery rows go with its authority in the same transaction.
func (d *Store) RevokeFederationEnrollment(ctx context.Context, id int64) error {
	return d.relayTx(ctx, func(tx *sql.Tx) error {
		var bindingUID sql.NullString
		err := tx.QueryRowContext(ctx, `
			UPDATE federation_enrollments
			   SET revoked_at = COALESCE(revoked_at, strftime('%Y-%m-%dT%H:%M:%fZ','now')),
			       updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
			 WHERE id = ?
			 RETURNING relay_binding_uid`, id).Scan(&bindingUID)
		if errors.Is(err, sql.ErrNoRows) {
			return db.ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("revoke federation enrollment: %w", err)
		}
		if !bindingUID.Valid || bindingUID.String == "" {
			return nil
		}
		return deleteRelayBindingStateTx(ctx, tx, bindingUID.String)
	})
}

// AuthorizeFederationToken returns the active enrollment matching token,
// project scope, capability, and an enabled hub binding on the target project.
func (d *Store) AuthorizeFederationToken(
	ctx context.Context,
	token string,
	projectID int64,
	capability string,
) (db.FederationEnrollment, error) {
	if token == "" {
		return db.FederationEnrollment{}, db.ErrNotFound
	}
	capability = strings.TrimSpace(capability)
	if !db.IsSupportedFederationCapability(capability) {
		return db.FederationEnrollment{}, db.ErrNotFound
	}
	enrollment, err := scanFederationEnrollment(d.QueryRowContext(ctx, federationEnrollmentSelect+`
		 WHERE token_hash = ?
		   AND revoked_at IS NULL
		   AND instr(',' || capabilities || ',', ',' || ? || ',') > 0
		   AND (project_id = ? OR project_id IS NULL)
		   AND EXISTS (
		     SELECT 1
		       FROM federation_bindings
		       JOIN projects ON projects.id = federation_bindings.project_id
		      WHERE project_id = ?
		        AND projects.deleted_at IS NULL
		        AND (role = 'hub' OR federation_enrollments.relay_protocol_version=1)
		        AND enabled = 1
		   )`,
		db.FederationTokenHash(token), capability, projectID, projectID))
	if err != nil {
		return db.FederationEnrollment{}, err
	}
	if enrollment.RelayProtocolVersion != 0 {
		err = d.relayReadAuthority(ctx, enrollment, projectID)
		if err != nil {
			return db.FederationEnrollment{}, err
		}
	}
	if enrollment.ProjectID == nil {
		enrollment.AllowAdoptionSnapshotAuthors = false
		enrollment.AdoptionBaselineOpen = false
		enrollment.AdoptionBaselineNextSourceEventID = 0
		enrollment.AdoptionBaselineEndSourceEventID = 0
	}
	return enrollment, nil
}

// FederationEnrollmentTransactionFence rechecks native credential authority
// in the same transaction as the protected mutation. The binding-before-enrollment
// order matches the PostgreSQL store; see the comment there for why.
func (d *Store) FederationEnrollmentTransactionFence(
	admitted db.FederationEnrollment,
	projectID int64,
	capability string,
) db.TransactionFence {
	return func(ctx context.Context, transaction db.Transaction) error {
		if admitted.RelayProtocolVersion != 0 {
			if err := lockProjectAccess(ctx, transaction); err != nil {
				return err
			}
		}
		_, _, err := d.relayServingBindingTx(ctx, transaction, projectID, admitted.RelayProtocolVersion)
		if err != nil {
			return err
		}
		current, err := scanFederationEnrollment(transaction.QueryRowContext(ctx,
			federationEnrollmentSelect+` WHERE id = ?`, admitted.ID))
		if err != nil {
			return err
		}
		if !db.FederationEnrollmentAuthorizationMatches(current, admitted, projectID, capability) {
			return db.ErrNotFound
		}
		return d.checkRelayParentTx(ctx, transaction, current, projectID)
	}
}

func federationEnrollmentByIDTx(ctx context.Context, tx *sql.Tx, id int64) (db.FederationEnrollment, error) {
	return scanFederationEnrollment(tx.QueryRowContext(ctx,
		federationEnrollmentSelect+` WHERE id = ?`, id))
}

const federationEnrollmentSelect = `SELECT id, token_hash, spoke_instance_uid, project_id,
       capabilities, bound_actor, allow_adoption_snapshot_authors,
       adoption_baseline_open, adoption_baseline_next_source_event_id,
       adoption_baseline_end_source_event_id,
       created_at, updated_at, revoked_at, relay_binding_uid, relay_protocol_version, parent_token_id, relay_reset_epoch, relay_serve_downstream
  FROM federation_enrollments`

func scanFederationEnrollment(r rowScanner) (db.FederationEnrollment, error) {
	var (
		e          db.FederationEnrollment
		projectID  sql.NullInt64
		parentID   sql.NullInt64
		bindingUID sql.NullString
		serve      int
		allow      int
		open       int
		revokedAt  sql.NullTime
	)
	err := r.Scan(&e.ID, &e.TokenHash, &e.SpokeInstanceUID, &projectID,
		&e.Capabilities, &e.Actor, &allow, &open,
		&e.AdoptionBaselineNextSourceEventID, &e.AdoptionBaselineEndSourceEventID,
		&e.CreatedAt, &e.UpdatedAt, &revokedAt, &bindingUID, &e.RelayProtocolVersion, &parentID, &e.RelayResetEpoch, &serve)
	if err == nil {
		e.RelayBindingUID = bindingUID.String
		e.RelayServeDownstream = serve != 0
		if parentID.Valid {
			e.ParentTokenID = &parentID.Int64
		}
		if projectID.Valid {
			v := projectID.Int64
			e.ProjectID = &v
		}
		e.AllowAdoptionSnapshotAuthors = allow != 0
		e.AdoptionBaselineOpen = open != 0
		if revokedAt.Valid {
			e.RevokedAt = &revokedAt.Time
		}
		return e, nil
	}
	if err == sql.ErrNoRows {
		return db.FederationEnrollment{}, db.ErrNotFound
	}
	return db.FederationEnrollment{}, fmt.Errorf("scan federation enrollment: %w", err)
}
