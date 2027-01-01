package sqlitestore

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"reflect"
	"time"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/crondb"
	"go.kenn.io/kata/internal/db/feddb"
	"go.kenn.io/kata/internal/embedding"
)

// MergeProjects moves every project-scoped row from SourceProjectID into
// TargetProjectID, then deletes the source project. Source-side issues whose
// short_ids collide with target-side short_ids are auto-extended in
// ULID-ascending order (spec §5.2); existing target short_ids stay put. The
// returned ShortIDExtensions list reports each shifted issue's pre/post values.
func (d *Store) MergeProjects(ctx context.Context, p db.MergeProjectsParams) (db.ProjectMergeResult, error) {
	return retryWrite1(ctx, d, func() (db.ProjectMergeResult, error) {
		return d.mergeProjects(ctx, p)
	})
}

func (d *Store) mergeProjects(ctx context.Context, p db.MergeProjectsParams) (db.ProjectMergeResult, error) {
	if p.SourceProjectID == p.TargetProjectID {
		return db.ProjectMergeResult{}, db.ErrProjectMergeSameProject
	}
	if p.Actor == "" {
		p.Actor = db.SystemActor
	}
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return db.ProjectMergeResult{}, fmt.Errorf("begin merge projects: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := lockProjectAccess(ctx, tx); err != nil {
		return db.ProjectMergeResult{}, fmt.Errorf("lock project access revision: %w", err)
	}

	source, err := scanProject(tx.QueryRowContext(ctx, projectSelect+` WHERE id = ?`, p.SourceProjectID))
	if err != nil {
		return db.ProjectMergeResult{}, fmt.Errorf("load source project: %w", err)
	}
	target, err := scanProject(tx.QueryRowContext(ctx, projectSelect+` WHERE id = ?`, p.TargetProjectID))
	if err != nil {
		return db.ProjectMergeResult{}, fmt.Errorf("load target project: %w", err)
	}
	for _, projectID := range []int64{source.ID, target.ID} {
		if err := publications.EnsureNoPending(ctx, tx, projectID, 0); err != nil {
			return db.ProjectMergeResult{}, err
		}
	}
	if isSystemProject(source) || isSystemProject(target) {
		return db.ProjectMergeResult{}, db.ErrNotFound
	}
	if source.DeletedAt != nil {
		return db.ProjectMergeResult{}, db.ErrProjectMergeArchivedSource
	}
	if target.DeletedAt != nil {
		return db.ProjectMergeResult{}, db.ErrProjectMergeArchivedTarget
	}
	// Both projects are authorized under the fence; a committed merge is
	// then released even though the source leaves the caller's project set.
	for _, projectUID := range []string{source.UID, target.UID} {
		if err := db.CheckProjectAccessTransaction(ctx, tx, projectUID); err != nil {
			return db.ProjectMergeResult{}, err
		}
	}
	if err := crondb.CheckCronMergeCallerTx(ctx, tx, p.Access, source, target); err != nil {
		return db.ProjectMergeResult{}, err
	}
	// These refusals come before the cron ones, whose advice can start jobs and
	// would not make the merge possible.
	if err := rejectFederatedProjectMerge(ctx, tx, source.ID, target.ID); err != nil {
		return db.ProjectMergeResult{}, err
	}
	if err := db.CheckPrivateIssueMerge(ctx, tx, source.ID, target.UID); err != nil {
		return db.ProjectMergeResult{}, err
	}
	if err := rejectIssueSyncProjectMerge(ctx, tx, source.ID, target.ID); err != nil {
		return db.ProjectMergeResult{}, err
	}
	if err := rejectProjectMergeAccessWideningTx(ctx, tx, source.UID, target.UID); err != nil {
		return db.ProjectMergeResult{}, err
	}
	curInboxUID, err := db.EffectiveInboxProjectUID(ctx, tx, false)
	if err != nil {
		return db.ProjectMergeResult{}, err
	}
	sourceHadLegacyInbox := db.ProjectHasInboxRole(source.Metadata)
	transferInbox := curInboxUID == source.UID
	if db.ProjectHasInboxRole(target.Metadata) {
		if err := db.EnsureInboxProjectUIDInitializedTx(ctx, tx, curInboxUID); err != nil {
			return db.ProjectMergeResult{}, err
		}
		cleanedTarget, _, err := db.StripLegacyInboxRole(target.Metadata)
		if err != nil {
			return db.ProjectMergeResult{}, err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE projects SET metadata = ? WHERE id = ?`, string(cleanedTarget), target.ID); err != nil {
			return db.ProjectMergeResult{}, fmt.Errorf("normalize legacy target inbox metadata: %w", err)
		}
		target.Metadata = cleanedTarget
	}
	metadataEvent, err := d.cronSQL().MergeProjects(ctx, tx, source, target, p.Actor)
	if err != nil {
		return db.ProjectMergeResult{}, err
	}
	if err := feddb.CheckFederationProjectIdentityRetirement(ctx, tx, source); err != nil {
		return db.ProjectMergeResult{}, err
	}
	if err := lockAndRejectFreshExternalRootClaimsForProjectTx(
		ctx, tx, source.ID, time.Now().UTC().Add(-db.ExternalRootClaimStaleAfter),
	); err != nil {
		return db.ProjectMergeResult{}, err
	}

	mappingCollisions, err := projectMergeImportMappingCollisions(ctx, tx, p.SourceProjectID, p.TargetProjectID)
	if err != nil {
		return db.ProjectMergeResult{}, err
	}
	if len(mappingCollisions) > 0 {
		return db.ProjectMergeResult{}, &db.ProjectMergeImportMappingCollisionError{Mappings: mappingCollisions}
	}

	// Reconcile short_id collisions BEFORE the bulk UPDATE moves issues onto
	// the target. The UNIQUE(project_id, short_id) index would otherwise reject
	// the move at the database layer. Each source-side issue is rewritten to
	// its smallest non-colliding length across both projects in ULID-ascending
	// order so the result is deterministic (spec §5.2).
	extensions, err := extendCollidingSourceShortIDs(ctx, tx, source.ID, target.ID, target.UID)
	if err != nil {
		return db.ProjectMergeResult{}, err
	}

	issuesMoved, err := countProjectRows(ctx, tx, "issues", source.ID)
	if err != nil {
		return db.ProjectMergeResult{}, err
	}
	aliasesMoved, err := countProjectRows(ctx, tx, "project_aliases", source.ID)
	if err != nil {
		return db.ProjectMergeResult{}, err
	}
	eventsMoved, err := countProjectRows(ctx, tx, "events", source.ID)
	if err != nil {
		return db.ProjectMergeResult{}, err
	}
	purgeLogsMoved, err := countProjectRows(ctx, tx, "purge_log", source.ID)
	if err != nil {
		return db.ProjectMergeResult{}, err
	}

	if _, err := tx.ExecContext(ctx, `UPDATE recurrences SET project_id = ? WHERE project_id = ?`, target.ID, source.ID); err != nil {
		return db.ProjectMergeResult{}, fmt.Errorf("move recurrences: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE issues SET project_id = ? WHERE project_id = ?`, target.ID, source.ID); err != nil {
		return db.ProjectMergeResult{}, fmt.Errorf("move issues: %w", err)
	}
	if err := rebindProjectEmbeddingArtifactsTx(ctx, tx, source.UID, target.UID); err != nil {
		return db.ProjectMergeResult{}, fmt.Errorf("move embedding artifacts: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE issue_claims SET project_id = ? WHERE project_id = ?`, target.ID, source.ID); err != nil {
		return db.ProjectMergeResult{}, fmt.Errorf("move issue claims: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE pending_claim_requests SET project_id = ? WHERE project_id = ?`, target.ID, source.ID); err != nil {
		return db.ProjectMergeResult{}, fmt.Errorf("move pending claim requests: %w", err)
	}
	// Links are project-independent edges (storage v16): they reference issues
	// by id/uid, so moving the issues above carries every link with them. No
	// link reproject is needed.
	rows, err := tx.QueryContext(ctx,
		`UPDATE events SET project_id = ?, project_name = ? WHERE project_id = ? RETURNING id`,
		target.ID, target.Name, source.ID)
	if err != nil {
		return db.ProjectMergeResult{}, fmt.Errorf("move events: %w", err)
	}
	movedEventIDs, err := collectEventIDs(rows)
	if err != nil {
		return db.ProjectMergeResult{}, err
	}
	if err := recomputeEventContentHashesTx(ctx, tx, movedEventIDs); err != nil {
		return db.ProjectMergeResult{}, err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE purge_log SET project_id = ?, project_uid = ?, project_name = ? WHERE project_id = ?`,
		target.ID, target.UID, target.Name, source.ID); err != nil {
		return db.ProjectMergeResult{}, fmt.Errorf("move purge log: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE import_mappings SET project_id = ? WHERE project_id = ?`, target.ID, source.ID); err != nil {
		return db.ProjectMergeResult{}, fmt.Errorf("move import mappings: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE external_root_bindings SET project_id = ? WHERE project_id = ?`, target.ID, source.ID); err != nil {
		return db.ProjectMergeResult{}, fmt.Errorf("move external root bindings: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE project_aliases SET project_id = ? WHERE project_id = ?`, target.ID, source.ID); err != nil {
		return db.ProjectMergeResult{}, fmt.Errorf("move aliases: %w", err)
	}

	if err := deleteProjectRelayMetadata(ctx, tx, source.UID); err != nil {
		return db.ProjectMergeResult{}, fmt.Errorf("delete source project relay metadata: %w", err)
	}
	if err := feddb.ClearFederationRetainedProject(ctx, tx, source.UID); err != nil {
		return db.ProjectMergeResult{}, err
	}
	if err := db.ReplacePrivateIssueHome(ctx, tx, source.UID, target.UID); err != nil {
		return db.ProjectMergeResult{}, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM projects WHERE id = ?`, source.ID); err != nil {
		return db.ProjectMergeResult{}, fmt.Errorf("delete source project: %w", err)
	}
	// Rename after the delete, so the target can take the source's name.
	if p.TargetName != nil {
		if _, err := tx.ExecContext(ctx,
			`UPDATE projects SET name = ? WHERE id = ?`,
			*p.TargetName, target.ID); err != nil {
			return db.ProjectMergeResult{}, fmt.Errorf("update target project: %w", projectNameError(err))
		}
	}

	finalInboxUID := curInboxUID
	var inboxEvent *db.Event
	if transferInbox {
		if err := db.SetInboxProjectUIDTx(ctx, tx, target.UID); err != nil {
			return db.ProjectMergeResult{}, err
		}
		finalInboxUID = target.UID
		if metadataEvent == nil {
			if _, err := tx.ExecContext(ctx, `UPDATE projects SET revision = revision + 1 WHERE id = ?`, target.ID); err != nil {
				return db.ProjectMergeResult{}, fmt.Errorf("advance target project revision: %w", err)
			}
		}
	} else if sourceHadLegacyInbox {
		if err := db.EnsureInboxProjectUIDInitializedTx(ctx, tx, curInboxUID); err != nil {
			return db.ProjectMergeResult{}, err
		}
	}

	mergedTarget, err := scanProject(tx.QueryRowContext(ctx, projectSelect+` WHERE id = ?`, target.ID))
	if err != nil {
		return db.ProjectMergeResult{}, fmt.Errorf("reload target project: %w", err)
	}
	if transferInbox {
		inboxPayload, err := db.MarshalProjectInboxDiffPayload(jsontext.Value("null"), jsontext.Value(`"inbox"`), mergedTarget.Revision)
		if err != nil {
			return db.ProjectMergeResult{}, err
		}
		ev, err := d.insertEventTx(ctx, tx, eventInsert{
			ProjectID: mergedTarget.ID, ProjectUID: mergedTarget.UID, ProjectName: mergedTarget.Name,
			Type: db.ProjectInboxUpdatedEventType, Actor: p.Actor, Payload: inboxPayload, SkipRelay: true,
		})
		if err != nil {
			return db.ProjectMergeResult{}, fmt.Errorf("insert project merge inbox event: %w", err)
		}
		inboxEvent = &ev
	}
	payload, err := json.Marshal(struct {
		SourceUID string `json:"source_uid"`
	}{SourceUID: source.UID})
	if err != nil {
		return db.ProjectMergeResult{}, fmt.Errorf("marshal project merge event: %w", err)
	}
	event, err := d.insertEventTx(ctx, tx, eventInsert{
		ProjectID: mergedTarget.ID, ProjectUID: mergedTarget.UID, ProjectName: mergedTarget.Name,
		Type: "project.merged", Actor: p.Actor, Payload: string(payload),
	})
	if err != nil {
		return db.ProjectMergeResult{}, fmt.Errorf("insert project merge event: %w", err)
	}
	if err := bumpProjectAccess(ctx, tx); err != nil {
		return db.ProjectMergeResult{}, fmt.Errorf("advance project access revision: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return db.ProjectMergeResult{}, fmt.Errorf("commit merge projects: %w", err)
	}
	db.OverlayLocalInboxMetadata(&source, curInboxUID)
	db.OverlayLocalInboxMetadata(&mergedTarget, finalInboxUID)

	return db.ProjectMergeResult{
		Source:            source,
		Target:            mergedTarget,
		IssuesMoved:       issuesMoved,
		AliasesMoved:      aliasesMoved,
		EventsMoved:       eventsMoved,
		PurgeLogsMoved:    purgeLogsMoved,
		ShortIDExtensions: extensions,
		Event:             event,
		MetadataEvent:     metadataEvent,
		InboxEvent:        inboxEvent,
	}, nil
}

func rebindProjectEmbeddingArtifactsTx(ctx context.Context, tx *sql.Tx, sourceUID, targetUID string, issueUIDs ...string) error {
	if len(issueUIDs) > 1 {
		return fmt.Errorf("rebind artifacts accepts at most one issue UID")
	}
	type retainedArtifact struct {
		digest, issueUID, raw string
		expiresAt             sql.NullString
	}
	after := ""
	for {
		var item retainedArtifact
		query := `SELECT digest,issue_uid,artifact,staging_expires_at FROM federation_embedding_artifacts WHERE project_uid=? AND digest>?`
		args := []any{sourceUID, after}
		if len(issueUIDs) == 1 {
			query += ` AND issue_uid=?`
			args = append(args, issueUIDs[0])
		}
		query += ` ORDER BY digest LIMIT 1`
		err := tx.QueryRowContext(ctx, query, args...).Scan(&item.digest, &item.issueUID, &item.raw, &item.expiresAt)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		after = item.digest
		var artifact embedding.EmbeddingArtifact
		if err := json.Unmarshal([]byte(item.raw), &artifact, json.RejectUnknownMembers(true)); err != nil {
			return err
		}
		if artifact.ProjectUID != sourceUID || artifact.IssueUID != item.issueUID || artifact.Digest != item.digest {
			return db.ErrFederationIngestValidation
		}
		rebound, err := embedding.RebindArtifactProject(artifact, targetUID)
		if err != nil {
			return err
		}
		reboundRaw, err := json.Marshal(rebound)
		if err != nil {
			return err
		}
		manifestRaw, err := json.Marshal(rebound.Manifest())
		if err != nil {
			return err
		}
		var existingRaw string
		var existingExpiry sql.NullString
		err = tx.QueryRowContext(ctx, `SELECT artifact,staging_expires_at FROM federation_embedding_artifacts WHERE project_uid=? AND digest=?`, targetUID, rebound.Digest).Scan(&existingRaw, &existingExpiry)
		if err == nil {
			var existing embedding.EmbeddingArtifact
			if json.Unmarshal([]byte(existingRaw), &existing, json.RejectUnknownMembers(true)) != nil || !reflect.DeepEqual(existing, rebound) {
				return db.ErrRemoteEventConflict
			}
			kept, err := db.StrongerArtifactRetention(existingExpiry, item.expiresAt)
			if err != nil {
				return err
			}
			if kept != existingExpiry {
				if _, err := tx.ExecContext(ctx, `UPDATE federation_embedding_artifacts SET staging_expires_at=? WHERE project_uid=? AND digest=?`, kept, targetUID, rebound.Digest); err != nil {
					return err
				}
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM federation_embedding_artifacts WHERE project_uid=? AND digest=?`, sourceUID, item.digest); err != nil {
				return err
			}
			continue
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE federation_embedding_artifacts SET project_uid=?,digest=?,input_hash=?,recipe_fingerprint=?,manifest=?,artifact=? WHERE project_uid=? AND digest=?`, targetUID, rebound.Digest, rebound.InputHash, rebound.RecipeFingerprint, string(manifestRaw), string(reboundRaw), sourceUID, item.digest); err != nil {
			return err
		}
	}
}

func rebindIssueEmbeddingArtifactsTx(ctx context.Context, tx *sql.Tx, issueUID, targetUID string) error {
	rows, err := tx.QueryContext(ctx, `SELECT DISTINCT project_uid FROM federation_embedding_artifacts
WHERE issue_uid=? AND project_uid<>? ORDER BY project_uid`, issueUID, targetUID)
	if err != nil {
		return err
	}
	var sourceUIDs []string
	for rows.Next() {
		var sourceUID string
		if err := rows.Scan(&sourceUID); err != nil {
			_ = rows.Close()
			return err
		}
		sourceUIDs = append(sourceUIDs, sourceUID)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, sourceUID := range sourceUIDs {
		if err := rebindProjectEmbeddingArtifactsTx(ctx, tx, sourceUID, targetUID, issueUID); err != nil {
			return err
		}
	}
	return nil
}

func rejectFederatedProjectMerge(ctx context.Context, tx *sql.Tx, sourceID, targetID int64) error {
	var n int64
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM federation_bindings WHERE project_id IN (?, ?)`,
		sourceID, targetID).Scan(&n); err != nil {
		return fmt.Errorf("check federation merge binding: %w", err)
	}
	if n > 0 {
		return db.ErrProjectMergeFederationBinding
	}
	return nil
}

func rejectIssueSyncProjectMerge(ctx context.Context, tx *sql.Tx, sourceID, targetID int64) error {
	var n int64
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM issue_sync_bindings WHERE project_id IN (?, ?)`,
		sourceID, targetID).Scan(&n); err != nil {
		return fmt.Errorf("check issue sync merge binding: %w", err)
	}
	if n > 0 {
		return db.ErrProjectMergeIssueSyncBinding
	}
	return nil
}

// extendCollidingSourceShortIDs rewrites the short_id of every source-side
// issue whose value would collide with an existing target-side short_id on
// move. Iteration is ULID-ascending so replays produce the same result
// (spec §5.2). Each replacement is the shortest length L >= shortid.MinLength
// at which the candidate is free in BOTH source and target — checking both
// projects together avoids transient duplicates on the source side before
// the bulk UPDATE runs.
//
// Target-side purge_log tombstones are honored as collisions too: a source
// issue moving into a target whose purge_log already claims that short_id
// would otherwise silently take a slot a previously-purged issue owned.
func extendCollidingSourceShortIDs(
	ctx context.Context,
	tx *sql.Tx,
	sourceID, targetID int64,
	targetUID string,
) ([]db.ShortIDExtension, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT s.id, s.uid, s.short_id
		FROM issues s
		WHERE s.project_id = ?
		  AND (
		    EXISTS (SELECT 1 FROM issues t
		             WHERE t.project_id = ? AND t.short_id = s.short_id)
		    OR
		    EXISTS (SELECT 1 FROM purge_log p
		             WHERE p.project_id = ? AND p.short_id = s.short_id)
		    OR
		    EXISTS (SELECT 1 FROM events e
		             WHERE e.type = 'issue.moved'
		               AND json_extract(e.payload, '$.from_project_uid') = ?
		               AND json_extract(e.payload, '$.from_short_id') = +s.short_id
		               AND e.issue_uid <> s.uid)
		    OR
		    EXISTS (SELECT 1 FROM events e
		             WHERE e.type = 'sync.reset_required'
		               AND json_extract(e.payload, '$.from_project_uid') = ?
		               AND json_extract(e.payload, '$.from_short_id') = +s.short_id
		               AND e.issue_uid <> s.uid
		               AND EXISTS (SELECT 1 FROM issues referenced WHERE referenced.uid = e.issue_uid)
		               AND EXISTS (SELECT 1 FROM events retained_move
		                            WHERE retained_move.uid = json_extract(e.payload, '$.move_event_uid')
		                              AND retained_move.type IN ('issue.moved','issue.snapshot')
		                              AND retained_move.issue_uid = e.issue_uid))
		  )
		ORDER BY s.uid ASC`, sourceID, targetID, targetID, targetUID, targetUID)
	if err != nil {
		return nil, fmt.Errorf("scan source/target short_id collisions: %w", err)
	}
	type collider struct {
		id       int64
		uid      string
		oldShort string
	}
	var colliders []collider
	for rows.Next() {
		var c collider
		if err := rows.Scan(&c.id, &c.uid, &c.oldShort); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("scan collider row: %w", err)
		}
		colliders = append(colliders, c)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("close collider rows: %w", err)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate collider rows: %w", err)
	}

	var extensions []db.ShortIDExtension
	for _, c := range colliders {
		// Search strictly longer than the colliding length: spec §5.2 forbids
		// shortening on merge, and the current length is known to collide
		// against a target row (otherwise this issue wouldn't be a collider).
		// Without the +1 floor, a source issue that was extended past
		// shortid.MinLength to dodge source-side neighbors which were later
		// purged would be re-keyed down to MinLength here, violating the rule.
		newShortID, err := assignShortIDIn(ctx, tx, []int64{sourceID, targetID}, c.uid, len(c.oldShort)+1)
		if err != nil {
			return nil, fmt.Errorf("auto-extend short_id for %s: %w", c.uid, err)
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE issues SET short_id = ? WHERE id = ?`,
			newShortID, c.id); err != nil {
			return nil, fmt.Errorf("update extended short_id for %s: %w", c.uid, err)
		}
		extensions = append(extensions, db.ShortIDExtension{
			UID:              c.uid,
			PreMergeShortID:  c.oldShort,
			PostMergeShortID: newShortID,
		})
	}
	return extensions, nil
}

func projectMergeImportMappingCollisions(
	ctx context.Context,
	tx *sql.Tx,
	sourceID, targetID int64,
) ([]db.ProjectMergeImportMappingCollision, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT s.source, s.external_id, s.object_type
		FROM import_mappings s
		INNER JOIN import_mappings t
		  ON t.project_id = ?
		 AND t.source = s.source
		 AND t.external_id = s.external_id
		 AND t.object_type = s.object_type
		WHERE s.project_id = ?
		ORDER BY s.source, s.object_type, s.external_id
		LIMIT 20`, targetID, sourceID)
	if err != nil {
		return nil, fmt.Errorf("check project merge import mapping collisions: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []db.ProjectMergeImportMappingCollision
	for rows.Next() {
		var c db.ProjectMergeImportMappingCollision
		if err := rows.Scan(&c.Source, &c.ExternalID, &c.ObjectType); err != nil {
			return nil, fmt.Errorf("scan project merge import mapping collision: %w", err)
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func countProjectRows(ctx context.Context, tx *sql.Tx, table string, projectID int64) (int64, error) {
	var n int64
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+table+` WHERE project_id = ?`, projectID).Scan(&n); err != nil {
		return 0, fmt.Errorf("count %s rows: %w", table, err)
	}
	return n, nil
}
