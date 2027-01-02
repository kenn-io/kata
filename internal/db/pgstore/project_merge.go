package pgstore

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
	"go.kenn.io/kata/internal/shortid"
)

// MergeProjects folds all supported source projections into a surviving
// target after fencing namespaces and rejecting ambiguous external bindings.
func (s *Store) MergeProjects(ctx context.Context, params db.MergeProjectsParams) (db.ProjectMergeResult, error) {
	if params.SourceProjectID == params.TargetProjectID {
		return db.ProjectMergeResult{}, db.ErrProjectMergeSameProject
	}
	if params.Actor == "" {
		params.Actor = db.SystemActor
	}
	var result db.ProjectMergeResult
	err := s.withSerializableTx(ctx, func(tx *sql.Tx) error {
		if err := lockProjectAccessExclusive(ctx, tx); err != nil {
			return err
		}
		firstID, secondID := params.SourceProjectID, params.TargetProjectID
		if firstID > secondID {
			firstID, secondID = secondID, firstID
		}
		first, err := scanProject(tx.QueryRowContext(ctx, projectSelect+` WHERE id = $1 FOR UPDATE`, firstID))
		if err != nil {
			return err
		}
		second, err := scanProject(tx.QueryRowContext(ctx, projectSelect+` WHERE id = $1 FOR UPDATE`, secondID))
		if err != nil {
			return err
		}
		source, target := first, second
		if source.ID != params.SourceProjectID {
			source, target = target, source
		}
		for _, projectID := range []int64{source.ID, target.ID} {
			if err := publications.EnsureNoPending(ctx, tx, projectID, 0); err != nil {
				return err
			}
		}
		if source.Name == db.SystemProjectName || source.UID == db.SystemProjectUID ||
			target.Name == db.SystemProjectName || target.UID == db.SystemProjectUID {
			return db.ErrNotFound
		}
		if source.DeletedAt != nil {
			return db.ErrProjectMergeArchivedSource
		}
		if target.DeletedAt != nil {
			return db.ErrProjectMergeArchivedTarget
		}
		// Both projects are authorized under the fence; a committed merge is
		// then released even though the source leaves the caller's project set.
		for _, projectUID := range []string{source.UID, target.UID} {
			if err := db.CheckProjectAccessTransaction(ctx, tx, projectUID); err != nil {
				return err
			}
		}
		for _, projectID := range []int64{firstID, secondID} {
			if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock($1)`, projectID); err != nil {
				return mapSQLError(err, nil)
			}
		}
		if err := crondb.CheckCronMergeCallerTx(ctx, tx, params.Access, source, target); err != nil {
			return err
		}
		// These refusals come before the cron ones, whose advice can start jobs
		// and would not make the merge possible.
		if err := rejectProjectMergeBindingsTx(ctx, tx, source.ID, target.ID); err != nil {
			return err
		}
		if err := db.CheckPrivateIssueMerge(ctx, tx, source.ID, target.UID); err != nil {
			return mapSQLError(err, nil)
		}
		if err := rejectProjectMergeAccessWideningTx(ctx, tx, source.UID, target.UID); err != nil {
			return err
		}
		curInboxUID, err := db.EffectiveInboxProjectUID(ctx, tx, true)
		if err != nil {
			return mapSQLError(err, nil)
		}
		sourceHadLegacyInbox := db.ProjectHasInboxRole(source.Metadata)
		transferInbox := curInboxUID == source.UID
		if db.ProjectHasInboxRole(target.Metadata) {
			if err := db.EnsureInboxProjectUIDInitializedTx(ctx, tx, curInboxUID); err != nil {
				return mapSQLError(err, nil)
			}
			cleanedTarget, _, err := db.StripLegacyInboxRole(target.Metadata)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE projects SET metadata = $1 WHERE id = $2`, string(cleanedTarget), target.ID); err != nil {
				return mapSQLError(err, nil)
			}
			target.Metadata = cleanedTarget
		}
		metadataEvent, err := s.cronSQL().MergeProjects(ctx, tx, source, target, params.Actor)
		if err != nil {
			return err
		}
		if err := feddb.CheckFederationProjectIdentityRetirement(ctx, tx, source); err != nil {
			return err
		}
		if err := lockAndRejectFreshExternalRootClaimsForProjectTx(
			ctx, tx, source.ID, time.Now().UTC().Add(-db.ExternalRootClaimStaleAfter),
		); err != nil {
			return err
		}
		collisions, err := projectMergeMappingCollisionsTx(ctx, tx, source.ID, target.ID)
		if err != nil {
			return err
		}
		if len(collisions) > 0 {
			return &db.ProjectMergeImportMappingCollisionError{Mappings: collisions}
		}
		extensions, err := extendMergeShortIDsTx(ctx, tx, source.ID, target.ID)
		if err != nil {
			return err
		}
		issuesMoved, err := countMergeRowsTx(ctx, tx, "issues", source.ID)
		if err != nil {
			return err
		}
		aliasesMoved, err := countMergeRowsTx(ctx, tx, "project_aliases", source.ID)
		if err != nil {
			return err
		}
		eventsMoved, err := countMergeRowsTx(ctx, tx, "events", source.ID)
		if err != nil {
			return err
		}
		purgeLogsMoved, err := countMergeRowsTx(ctx, tx, "purge_log", source.ID)
		if err != nil {
			return err
		}
		statements := []struct {
			query string
			args  []any
		}{
			{`UPDATE recurrences SET project_id = $1 WHERE project_id = $2`, []any{target.ID, source.ID}},
			{`UPDATE issues SET project_id = $1 WHERE project_id = $2`, []any{target.ID, source.ID}},
			{`UPDATE issue_claims SET project_id = $1 WHERE project_id = $2`, []any{target.ID, source.ID}},
			{`UPDATE pending_claim_requests SET project_id = $1 WHERE project_id = $2`, []any{target.ID, source.ID}},
			{`UPDATE purge_log SET project_id = $1, project_uid = $2, project_name = $3 WHERE project_id = $4`, []any{target.ID, target.UID, target.Name, source.ID}},
			{`UPDATE import_mappings SET project_id = $1 WHERE project_id = $2`, []any{target.ID, source.ID}},
			{`UPDATE external_root_bindings SET project_id = $1 WHERE project_id = $2`, []any{target.ID, source.ID}},
			{`UPDATE project_aliases SET project_id = $1 WHERE project_id = $2`, []any{target.ID, source.ID}},
		}
		for _, statement := range statements {
			if _, err := tx.ExecContext(ctx, statement.query, statement.args...); err != nil {
				return mapSQLError(err, nil)
			}
		}
		if err := rebindProjectEmbeddingArtifactsTx(ctx, tx, source.UID, target.UID); err != nil {
			return mapSQLError(err, nil)
		}
		rows, err := tx.QueryContext(ctx,
			`UPDATE events SET project_id = $1, project_name = $2 WHERE project_id = $3 RETURNING id`,
			target.ID, target.Name, source.ID)
		if err != nil {
			return mapSQLError(err, nil)
		}
		movedEventIDs, err := collectEventIDs(rows)
		if err != nil {
			return err
		}
		if err := recomputeEventContentHashesTx(ctx, tx, movedEventIDs); err != nil {
			return err
		}
		if err := deleteProjectRelayMetadataTx(ctx, tx, source.UID); err != nil {
			return err
		}
		if err := feddb.ClearFederationRetainedProject(ctx, tx, source.UID); err != nil {
			return err
		}
		if err := db.ReplacePrivateIssueHome(ctx, tx, source.UID, target.UID); err != nil {
			return mapSQLError(err, nil)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM projects WHERE id = $1`, source.ID); err != nil {
			return mapSQLError(err, nil)
		}
		// Rename after the delete, so the target can take the source's name.
		if params.TargetName != nil {
			if _, err := tx.ExecContext(ctx, `UPDATE projects SET name = $1 WHERE id = $2`, *params.TargetName, target.ID); err != nil {
				return mapSQLError(err, projectNameConstraint)
			}
		}
		finalInboxUID := curInboxUID
		var inboxEvent *db.Event
		if transferInbox {
			if err := db.SetInboxProjectUIDTx(ctx, tx, target.UID); err != nil {
				return mapSQLError(err, nil)
			}
			finalInboxUID = target.UID
			if metadataEvent == nil {
				if _, err := tx.ExecContext(ctx, `UPDATE projects SET revision = revision + 1 WHERE id = $1`, target.ID); err != nil {
					return mapSQLError(err, nil)
				}
			}
		} else if sourceHadLegacyInbox {
			if err := db.EnsureInboxProjectUIDInitializedTx(ctx, tx, curInboxUID); err != nil {
				return mapSQLError(err, nil)
			}
		}
		mergedTarget, err := scanProject(tx.QueryRowContext(ctx, projectSelect+` WHERE id = $1`, target.ID))
		if err != nil {
			return err
		}
		if transferInbox {
			inboxPayload, err := db.MarshalProjectInboxDiffPayload(jsontext.Value("null"), jsontext.Value(`"inbox"`), mergedTarget.Revision)
			if err != nil {
				return err
			}
			ev, err := s.insertEventTx(ctx, tx, eventInsert{
				ProjectID: mergedTarget.ID, ProjectUID: mergedTarget.UID, ProjectName: mergedTarget.Name,
				Type: db.ProjectInboxUpdatedEventType, Actor: params.Actor, Payload: inboxPayload, SkipRelay: true,
			})
			if err != nil {
				return fmt.Errorf("insert project merge inbox event: %w", err)
			}
			inboxEvent = &ev
		}
		payload, err := json.Marshal(struct {
			SourceUID string `json:"source_uid"`
		}{SourceUID: source.UID})
		if err != nil {
			return fmt.Errorf("marshal project merge event: %w", err)
		}
		event, err := s.insertEventTx(ctx, tx, eventInsert{
			ProjectID: mergedTarget.ID, ProjectUID: mergedTarget.UID, ProjectName: mergedTarget.Name,
			Type: "project.merged", Actor: params.Actor, Payload: string(payload),
		})
		if err != nil {
			return fmt.Errorf("insert project merge event: %w", err)
		}
		if err := bumpProjectAccess(ctx, tx); err != nil {
			return err
		}
		db.OverlayLocalInboxMetadata(&source, curInboxUID)
		db.OverlayLocalInboxMetadata(&mergedTarget, finalInboxUID)
		result = db.ProjectMergeResult{
			Source: source, Target: mergedTarget,
			IssuesMoved: issuesMoved, AliasesMoved: aliasesMoved,
			EventsMoved: eventsMoved, PurgeLogsMoved: purgeLogsMoved,
			ShortIDExtensions: extensions, Event: event, MetadataEvent: metadataEvent, InboxEvent: inboxEvent,
		}
		return nil
	})
	return result, err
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
		query := `SELECT digest,issue_uid,artifact,staging_expires_at FROM federation_embedding_artifacts WHERE project_uid=$1 AND digest>$2`
		args := []any{sourceUID, after}
		if len(issueUIDs) == 1 {
			query += ` AND issue_uid=$3`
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
		err = tx.QueryRowContext(ctx, `SELECT artifact,staging_expires_at FROM federation_embedding_artifacts WHERE project_uid=$1 AND digest=$2`, targetUID, rebound.Digest).Scan(&existingRaw, &existingExpiry)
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
				if _, err := tx.ExecContext(ctx, `UPDATE federation_embedding_artifacts SET staging_expires_at=$1 WHERE project_uid=$2 AND digest=$3`, kept, targetUID, rebound.Digest); err != nil {
					return err
				}
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM federation_embedding_artifacts WHERE project_uid=$1 AND digest=$2`, sourceUID, item.digest); err != nil {
				return err
			}
			continue
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE federation_embedding_artifacts SET project_uid=$1,digest=$2,input_hash=$3,recipe_fingerprint=$4,manifest=$5,artifact=$6 WHERE project_uid=$7 AND digest=$8`, targetUID, rebound.Digest, rebound.InputHash, rebound.RecipeFingerprint, string(manifestRaw), string(reboundRaw), sourceUID, item.digest); err != nil {
			return err
		}
	}
}

func rebindIssueEmbeddingArtifactsTx(ctx context.Context, tx *sql.Tx, issueUID, targetUID string) error {
	rows, err := tx.QueryContext(ctx, `SELECT DISTINCT project_uid FROM federation_embedding_artifacts
WHERE issue_uid=$1 AND project_uid<>$2 ORDER BY project_uid`, issueUID, targetUID)
	if err != nil {
		return mapSQLError(err, nil)
	}
	var sourceUIDs []string
	for rows.Next() {
		var sourceUID string
		if err := rows.Scan(&sourceUID); err != nil {
			_ = rows.Close()
			return mapSQLError(err, nil)
		}
		sourceUIDs = append(sourceUIDs, sourceUID)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return mapSQLError(err, nil)
	}
	if err := rows.Close(); err != nil {
		return mapSQLError(err, nil)
	}
	for _, sourceUID := range sourceUIDs {
		if err := rebindProjectEmbeddingArtifactsTx(ctx, tx, sourceUID, targetUID, issueUID); err != nil {
			return err
		}
	}
	return nil
}

func rejectProjectMergeBindingsTx(ctx context.Context, tx *sql.Tx, sourceID, targetID int64) error {
	var count int64
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM federation_bindings WHERE project_id IN ($1,$2)`, sourceID, targetID).Scan(&count); err != nil {
		return mapSQLError(err, nil)
	}
	if count > 0 {
		return db.ErrProjectMergeFederationBinding
	}
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM issue_sync_bindings WHERE project_id IN ($1,$2)`, sourceID, targetID).Scan(&count); err != nil {
		return mapSQLError(err, nil)
	}
	if count > 0 {
		return db.ErrProjectMergeIssueSyncBinding
	}
	return nil
}

func projectMergeMappingCollisionsTx(
	ctx context.Context,
	tx *sql.Tx,
	sourceID int64,
	targetID int64,
) ([]db.ProjectMergeImportMappingCollision, error) {
	rows, err := tx.QueryContext(ctx, `SELECT source.source, source.external_id, source.object_type
FROM import_mappings source
JOIN import_mappings target
  ON target.project_id = $1
 AND target.source = source.source
 AND target.external_id = source.external_id
 AND target.object_type = source.object_type
WHERE source.project_id = $2
ORDER BY source.source, source.object_type, source.external_id
LIMIT 20`, targetID, sourceID)
	if err != nil {
		return nil, mapSQLError(err, nil)
	}
	defer func() { _ = rows.Close() }()
	var collisions []db.ProjectMergeImportMappingCollision
	for rows.Next() {
		var collision db.ProjectMergeImportMappingCollision
		if err := rows.Scan(&collision.Source, &collision.ExternalID, &collision.ObjectType); err != nil {
			return nil, mapSQLError(err, nil)
		}
		collisions = append(collisions, collision)
	}
	return collisions, mapSQLError(rows.Err(), nil)
}

func extendMergeShortIDsTx(ctx context.Context, tx *sql.Tx, sourceID, targetID int64) ([]db.ShortIDExtension, error) {
	rows, err := tx.QueryContext(ctx, `SELECT source.id, source.uid, source.short_id
FROM issues source
WHERE source.project_id = $1
  AND (
    EXISTS(SELECT 1 FROM issues target WHERE target.project_id = $2 AND target.short_id = source.short_id)
    OR EXISTS(SELECT 1 FROM purge_log target WHERE target.project_id = $2 AND target.short_id = source.short_id)
    OR EXISTS(SELECT 1 FROM events e JOIN projects p
      ON p.uid=e.payload::jsonb->>'from_project_uid'
      WHERE p.id=$2 AND (e.type='issue.moved' OR
        (e.type='sync.reset_required'
         AND EXISTS(SELECT 1 FROM issues referenced WHERE referenced.uid=e.issue_uid)
         AND EXISTS(SELECT 1 FROM events retained_move
           WHERE retained_move.uid=e.payload::jsonb->>'move_event_uid'
             AND retained_move.type IN ('issue.moved','issue.snapshot') AND retained_move.issue_uid=e.issue_uid)))
        AND e.payload::jsonb->>'from_short_id'=source.short_id
        AND e.issue_uid<>source.uid)
  )
ORDER BY source.uid ASC`, sourceID, targetID)
	if err != nil {
		return nil, mapSQLError(err, nil)
	}
	type collider struct {
		id      int64
		uid     string
		shortID string
	}
	var colliders []collider
	for rows.Next() {
		var value collider
		if err := rows.Scan(&value.id, &value.uid, &value.shortID); err != nil {
			_ = rows.Close()
			return nil, mapSQLError(err, nil)
		}
		colliders = append(colliders, value)
	}
	if err := rows.Close(); err != nil {
		return nil, mapSQLError(err, nil)
	}
	if err := rows.Err(); err != nil {
		return nil, mapSQLError(err, nil)
	}
	extensions := make([]db.ShortIDExtension, 0, len(colliders))
	for _, value := range colliders {
		var replacement string
		for length := len(value.shortID) + 1; length <= shortid.MaxLength; length++ {
			candidate, err := shortid.Derive(value.uid, length)
			if err != nil {
				return nil, err
			}
			var exists bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(
  SELECT 1 FROM issues WHERE project_id IN ($1,$2) AND short_id = $3
  UNION ALL SELECT 1 FROM purge_log WHERE project_id IN ($1,$2) AND short_id = $3
)`, sourceID, targetID, candidate).Scan(&exists); err != nil {
				return nil, mapSQLError(err, nil)
			}
			if !exists {
				for _, projectID := range []int64{sourceID, targetID} {
					movedUID, err := db.MovedIssueUID(ctx, tx, projectID, candidate, true)
					if err != nil && !errors.Is(err, db.ErrNotFound) {
						return nil, err
					}
					if err == nil && movedUID != value.uid {
						exists = true
						break
					}
				}
			}
			if !exists {
				replacement = candidate
				break
			}
		}
		if replacement == "" {
			return nil, fmt.Errorf("short_id auto-extend exhausted for uid %s", value.uid)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE issues SET short_id = $1 WHERE id = $2`, replacement, value.id); err != nil {
			return nil, mapSQLError(err, nil)
		}
		extensions = append(extensions, db.ShortIDExtension{
			UID: value.uid, PreMergeShortID: value.shortID, PostMergeShortID: replacement,
		})
	}
	return extensions, nil
}

func countMergeRowsTx(ctx context.Context, tx *sql.Tx, table string, projectID int64) (int64, error) {
	var query string
	switch table {
	case "issues":
		query = `SELECT COUNT(*) FROM issues WHERE project_id = $1`
	case "project_aliases":
		query = `SELECT COUNT(*) FROM project_aliases WHERE project_id = $1`
	case "events":
		query = `SELECT COUNT(*) FROM events WHERE project_id = $1`
	case "purge_log":
		query = `SELECT COUNT(*) FROM purge_log WHERE project_id = $1`
	default:
		return 0, fmt.Errorf("unsupported merge count table %q", table)
	}
	var count int64
	if err := tx.QueryRowContext(ctx, query, projectID).Scan(&count); err != nil {
		return 0, mapSQLError(err, nil)
	}
	return count, nil
}
