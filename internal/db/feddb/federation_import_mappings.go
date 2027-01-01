package feddb

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"time"

	"go.kenn.io/kata/internal/db"
)

type savedFederationImportMapping struct {
	ProjectUID         string  `json:"project_uid,omitempty"`
	Source             string  `json:"source"`
	ExternalID         string  `json:"external_id"`
	ObjectType         string  `json:"object_type"`
	IssueUID           string  `json:"issue_uid"`
	CommentUID         string  `json:"comment_uid,omitempty"`
	LinkFromUID        string  `json:"link_from_uid,omitempty"`
	LinkFromProjectUID string  `json:"link_from_project_uid,omitempty"`
	LinkToUID          string  `json:"link_to_uid,omitempty"`
	LinkToProjectUID   string  `json:"link_to_project_uid,omitempty"`
	LinkType           string  `json:"link_type,omitempty"`
	Label              *string `json:"label,omitempty"`
	SourceUpdatedAt    *string `json:"source_updated_at,omitempty"`
	ImportedAt         string  `json:"imported_at,omitempty"`
	ObservedStatus     *string `json:"observed_status,omitempty"`
	ObservedStatusAt   *string `json:"observed_status_at,omitempty"`
	PendingEventUID    *string `json:"pending_event_uid,omitempty"`
	RemoteLocator      *string `json:"remote_locator,omitempty"`
	SourceSnapshot     *string `json:"source_snapshot,omitempty"`
}

type savedMetaEntry struct {
	key   string
	value string
}

func federationImportMappingPendingKey(projectUID string) string {
	return db.FederationImportMappingPendingPrefix + projectUID
}

func federationImportMappingMoveAnyKey(projectUID string) string {
	return db.FederationImportMappingMoveAnyPrefix + projectUID
}

func federationImportMappingMovePendingKey(siblingUID, sourceUID string) string {
	return db.FederationImportMappingMovePendingPrefix + siblingUID + "." + sourceUID
}

func hexMetaPrefixBounds(basePrefix, projectUID string) (prefix, lower, upper string) {
	prefix = basePrefix + projectUID + "."
	// Hex-encoded SHA-256 digests always start with [0-9a-f], which sort inside
	// ['0', 'g') under both BINARY/C and Unicode collations, allowing an indexed
	// B-tree range scan on meta(key) on both SQLite and PostgreSQL.
	return prefix, prefix + "0", prefix + "g"
}

func federationImportMappingDigest(mappingProjectUID, objectType, source, externalID string) string {
	h := sha256.New()
	_, _ = h.Write([]byte(mappingProjectUID))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(objectType))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(source))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(externalID))
	return hex.EncodeToString(h.Sum(nil))
}

func federationImportMappingMetaKey(resettingProjectUID, mappingProjectUID, objectType, source, externalID string) string {
	return db.FederationImportMappingMetadataPrefix + resettingProjectUID + "." +
		federationImportMappingDigest(mappingProjectUID, objectType, source, externalID)
}

func federationImportMappingMoveKey(sourceProjectUID, mappingProjectUID, objectType, source, externalID string) string {
	return db.FederationImportMappingMovePrefix + sourceProjectUID + "." +
		federationImportMappingDigest(mappingProjectUID, objectType, source, externalID)
}

const (
	moveHandoffWaiting = "waiting"
	moveHandoffArmed   = "armed"
	legacyPullToken    = "legacy"
)

func parseArmedTokens(raw string) []string {
	if raw == "" || raw == moveHandoffWaiting || raw == "1" {
		return nil
	}
	if raw == moveHandoffArmed {
		return []string{legacyPullToken}
	}
	var tokens []string
	if err := json.Unmarshal([]byte(raw), &tokens); err == nil {
		return tokens
	}
	return nil
}

func appendArmedToken(raw, token string) (string, bool, error) {
	if token == "" {
		token = legacyPullToken
	}
	tokens := parseArmedTokens(raw)
	if slices.Contains(tokens, token) {
		return raw, false, nil
	}
	tokens = append(tokens, token)
	if len(tokens) > 64 {
		tokens = tokens[len(tokens)-64:]
	}
	encoded, err := json.Marshal(tokens)
	if err != nil {
		return "", false, err
	}
	return string(encoded), true, nil
}

func hasArmedToken(raw, token string) bool {
	if token == "" {
		token = legacyPullToken
	}
	return slices.Contains(parseArmedTokens(raw), token)
}

func listProjectUIDs(ctx context.Context, tx *sql.Tx, excludeProjectID int64) ([]string, error) {
	var (
		rows *sql.Rows
		err  error
	)
	if excludeProjectID > 0 {
		rows, err = tx.QueryContext(ctx, `SELECT uid FROM projects WHERE id <> $1`, excludeProjectID)
	} else {
		rows, err = tx.QueryContext(ctx, `SELECT uid FROM projects`)
	}
	if err != nil {
		return nil, err
	}
	var out []string
	for rows.Next() {
		var uid string
		if err := rows.Scan(&uid); err != nil {
			_ = rows.Close()
			return nil, err
		}
		out = append(out, uid)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	return out, nil
}

func metaKeyValue(ctx context.Context, tx *sql.Tx, key string) (string, bool, error) {
	var val string
	err := tx.QueryRowContext(ctx, `SELECT value FROM meta WHERE key=$1`, key).Scan(&val)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return val, true, nil
}

func metaKeyExists(ctx context.Context, tx *sql.Tx, key string) (bool, error) {
	_, ok, err := metaKeyValue(ctx, tx, key)
	return ok, err
}

func readHexPrefixedMeta(ctx context.Context, tx *sql.Tx, basePrefix, projectUID string) ([]savedMetaEntry, error) {
	prefix, lower, upper := hexMetaPrefixBounds(basePrefix, projectUID)
	rows, err := tx.QueryContext(ctx,
		`SELECT key, value FROM meta WHERE key >= $1 AND key < $2 AND substr(key, 1, length($3))=$3`,
		lower, upper, prefix)
	if err != nil {
		return nil, err
	}
	var out []savedMetaEntry
	for rows.Next() {
		var item savedMetaEntry
		if err := rows.Scan(&item.key, &item.value); err != nil {
			_ = rows.Close()
			return nil, err
		}
		out = append(out, item)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	return out, nil
}

func deleteHexPrefixedMeta(ctx context.Context, tx *sql.Tx, basePrefix, projectUID string) error {
	prefix, lower, upper := hexMetaPrefixBounds(basePrefix, projectUID)
	_, err := tx.ExecContext(ctx,
		`DELETE FROM meta WHERE key >= $1 AND key < $2 AND substr(key, 1, length($3))=$3`,
		lower, upper, prefix)
	return err
}

// SaveFederationImportMappings keeps spoke-local import mappings (such as Beads
// and issue-sync links) across separately committed replay batches after a hub
// purge reset. A second reset can arrive before the first replay finishes, so
// each mapping is stored under its own key and deleted once restored or when
// replay completes.
func SaveFederationImportMappings(ctx context.Context, tx *sql.Tx, projectID int64) error {
	var resettingProjectUID string
	if err := tx.QueryRowContext(ctx, `SELECT uid FROM projects WHERE id=$1`, projectID).Scan(&resettingProjectUID); err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, `SELECT
 p.uid, m.source, m.external_id, m.object_type, i.uid,
 c.uid, lf.uid, lfp.uid, lt.uid, ltp.uid, l.type, m.label,
 CAST(m.source_updated_at AS TEXT), CAST(m.imported_at AS TEXT),
 m.observed_status, CAST(m.observed_status_at AS TEXT),
 m.pending_event_uid, m.remote_locator, m.source_snapshot
 FROM import_mappings m
 JOIN projects p ON p.id=m.project_id
 JOIN issues i ON i.id=m.issue_id
 LEFT JOIN comments c ON c.id=m.comment_id
 LEFT JOIN links l ON l.id=m.link_id
 LEFT JOIN issues lf ON lf.id=l.from_issue_id
 LEFT JOIN projects lfp ON lfp.id=lf.project_id
 LEFT JOIN issues lt ON lt.id=l.to_issue_id
 LEFT JOIN projects ltp ON ltp.id=lt.project_id
 WHERE m.project_id=$1
    OR (m.object_type='link' AND (
        l.from_issue_id IN (SELECT id FROM issues WHERE project_id=$1)
     OR l.to_issue_id   IN (SELECT id FROM issues WHERE project_id=$1)
    ))`, projectID)
	if err != nil {
		return fmt.Errorf("save federation import mappings: %w", err)
	}
	var saved []savedMetaEntry
	for rows.Next() {
		var (
			m                  savedFederationImportMapping
			commentUID         sql.NullString
			linkFromUID        sql.NullString
			linkFromProjectUID sql.NullString
			linkToUID          sql.NullString
			linkToProjectUID   sql.NullString
			linkType           sql.NullString
			label              sql.NullString
			sourceUpdatedAt    sql.NullString
			importedAt         sql.NullString
			observedStatus     sql.NullString
			observedStatusAt   sql.NullString
			pendingEventUID    sql.NullString
			remoteLocator      sql.NullString
			sourceSnapshot     sql.NullString
		)
		if err := rows.Scan(
			&m.ProjectUID, &m.Source, &m.ExternalID, &m.ObjectType, &m.IssueUID,
			&commentUID, &linkFromUID, &linkFromProjectUID, &linkToUID, &linkToProjectUID, &linkType, &label,
			&sourceUpdatedAt, &importedAt,
			&observedStatus, &observedStatusAt,
			&pendingEventUID, &remoteLocator, &sourceSnapshot,
		); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scan federation import mapping: %w", err)
		}
		if commentUID.Valid {
			m.CommentUID = commentUID.String
		}
		if linkFromUID.Valid {
			m.LinkFromUID = linkFromUID.String
		}
		if linkFromProjectUID.Valid {
			m.LinkFromProjectUID = linkFromProjectUID.String
		}
		if linkToUID.Valid {
			m.LinkToUID = linkToUID.String
		}
		if linkToProjectUID.Valid {
			m.LinkToProjectUID = linkToProjectUID.String
		}
		if linkType.Valid {
			m.LinkType = linkType.String
		}
		if label.Valid {
			v := label.String
			m.Label = &v
		}
		if sourceUpdatedAt.Valid {
			v := sourceUpdatedAt.String
			m.SourceUpdatedAt = &v
		}
		if importedAt.Valid {
			m.ImportedAt = importedAt.String
		}
		if observedStatus.Valid {
			v := observedStatus.String
			m.ObservedStatus = &v
		}
		if observedStatusAt.Valid {
			v := observedStatusAt.String
			m.ObservedStatusAt = &v
		}
		if pendingEventUID.Valid {
			v := pendingEventUID.String
			m.PendingEventUID = &v
		}
		if remoteLocator.Valid {
			v := remoteLocator.String
			m.RemoteLocator = &v
		}
		if sourceSnapshot.Valid {
			v := sourceSnapshot.String
			m.SourceSnapshot = &v
		}
		raw, err := json.Marshal(m)
		if err != nil {
			_ = rows.Close()
			return fmt.Errorf("marshal federation import mapping: %w", err)
		}
		key := federationImportMappingMetaKey(resettingProjectUID, m.ProjectUID, m.ObjectType, m.Source, m.ExternalID)
		saved = append(saved, savedMetaEntry{key: key, value: string(raw)})
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("iterate federation import mappings: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close federation import mappings: %w", err)
	}
	// If another project in a cross-project link already reset (deleting the link
	// row before this project reset), copy that link mapping under this project
	// using exact primary-key lookups on meta(key) so neither SQLite nor
	// PostgreSQL scans meta even before planner statistics exist.
	otherProjectUIDs, err := listProjectUIDs(ctx, tx, projectID)
	if err != nil {
		return fmt.Errorf("list other projects for federation import mappings: %w", err)
	}
	var otherPendingUIDs []string
	for _, otherUID := range otherProjectUIDs {
		ok, err := metaKeyExists(ctx, tx, federationImportMappingPendingKey(otherUID))
		if err != nil {
			return fmt.Errorf("check other pending federation import mapping project: %w", err)
		}
		if ok {
			otherPendingUIDs = append(otherPendingUIDs, otherUID)
		}
	}
	for _, otherUID := range otherPendingUIDs {
		entries, err := readHexPrefixedMeta(ctx, tx, db.FederationImportMappingMetadataPrefix, otherUID)
		if err != nil {
			return fmt.Errorf("read cross-project saved federation import mappings: %w", err)
		}
		for _, item := range entries {
			var m savedFederationImportMapping
			if err := json.Unmarshal([]byte(item.value), &m); err != nil {
				continue
			}
			if m.ObjectType != "link" {
				continue
			}
			if m.LinkFromProjectUID != resettingProjectUID && m.LinkToProjectUID != resettingProjectUID {
				continue
			}
			key := federationImportMappingMetaKey(resettingProjectUID, m.ProjectUID, m.ObjectType, m.Source, m.ExternalID)
			saved = append(saved, savedMetaEntry{key: key, value: item.value})
		}
	}
	if len(saved) == 0 {
		return nil
	}
	for _, item := range saved {
		if _, err := tx.ExecContext(ctx, `INSERT INTO meta(key, value) VALUES($1, $2) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, item.key, item.value); err != nil {
			return fmt.Errorf("store federation import mapping: %w", err)
		}
	}
	pendingVal := moveHandoffWaiting
	if token := db.FederationPullToken(ctx); token != "" {
		var err error
		pendingVal, _, err = appendArmedToken(moveHandoffWaiting, token)
		if err != nil {
			return fmt.Errorf("encode pending federation import mappings token: %w", err)
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO meta(key, value) VALUES($1, $2) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, federationImportMappingPendingKey(resettingProjectUID), pendingVal); err != nil {
		return fmt.Errorf("mark pending federation import mappings: %w", err)
	}
	return nil
}

// RequireNoPendingFederationImportMappings refuses an overlapping import batch
// while saved mappings from an in-progress federation reset, an in-progress
// sibling spoke reset on the same hub, or a pending move handoff from a sibling
// reset are still awaiting sync completion, preventing duplicate issues or
// external-ID hijacking.
func RequireNoPendingFederationImportMappings(ctx context.Context, tx *sql.Tx, projectID int64) error {
	var projectUID string
	if err := tx.QueryRowContext(ctx, `SELECT uid FROM projects WHERE id=$1`, projectID).Scan(&projectUID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	}
	pending, err := metaKeyExists(ctx, tx, federationImportMappingPendingKey(projectUID))
	if err != nil {
		return fmt.Errorf("check pending federation import mappings: %w", err)
	}
	if !pending {
		pending, err = metaKeyExists(ctx, tx, federationImportMappingMoveAnyKey(projectUID))
		if err != nil {
			return fmt.Errorf("check move-pending federation import mappings: %w", err)
		}
	}
	if !pending {
		siblings, err := enabledSiblingSpokeUIDs(ctx, tx, projectID)
		if err != nil {
			return err
		}
		for _, siblingUID := range siblings {
			ok, err := metaKeyExists(ctx, tx, federationImportMappingPendingKey(siblingUID))
			if err != nil {
				return fmt.Errorf("check sibling pending federation import mappings: %w", err)
			}
			if ok {
				pending = true
				break
			}
		}
	}
	if !pending {
		return nil
	}
	return fmt.Errorf("%w: project is reloading after a federation reset; wait for sync to finish before importing", db.ErrImportValidation)
}

// PruneResetFederationImportMappings cleans up claim-retained import_mappings
// rows immediately during a reset after events and issue_labels have been
// cleared: label mappings are dropped so only labels surviving replay are
// restored, and stale pending_event_uid references are cleared so a backup
// taken before replay finishes remains restorable.
func PruneResetFederationImportMappings(ctx context.Context, tx *sql.Tx, projectID int64) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM import_mappings WHERE project_id=$1 AND object_type='label'`, projectID); err != nil {
		return fmt.Errorf("clear reset label import mappings: %w", err)
	}
	return clearStalePendingImportMappings(ctx, tx, projectID)
}

func pruneOrphanedLabelImportMappings(ctx context.Context, tx *sql.Tx, projectID int64) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM import_mappings
 WHERE project_id = $1
   AND object_type = 'label'
   AND NOT EXISTS (
       SELECT 1 FROM issue_labels il
        WHERE il.issue_id = import_mappings.issue_id
          AND il.label = import_mappings.label
   )`, projectID); err != nil {
		return fmt.Errorf("prune orphaned label import mappings: %w", err)
	}
	return nil
}

func clearStalePendingImportMappings(ctx context.Context, tx *sql.Tx, projectID int64) error {
	_, err := tx.ExecContext(ctx, `UPDATE import_mappings
 SET pending_event_uid = NULL
 WHERE project_id = $1
   AND pending_event_uid IS NOT NULL
   AND NOT EXISTS (
       SELECT 1 FROM events e
        WHERE e.project_id = import_mappings.project_id
          AND e.uid = import_mappings.pending_event_uid
          AND e.issue_uid = (SELECT uid FROM issues WHERE id = import_mappings.issue_id)
          AND (e.issue_id IS NULL OR e.issue_id = import_mappings.issue_id)
          AND e.type IN ('issue.closed', 'issue.reopened')
   )`, projectID)
	if err != nil {
		return fmt.Errorf("clear stale pending import mappings: %w", err)
	}
	return nil
}

func enabledSiblingSpokeUIDs(ctx context.Context, tx *sql.Tx, projectID int64) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT p.uid, b.enabled
 FROM federation_bindings b
 JOIN projects p ON p.id = b.project_id
 WHERE b.role = 'spoke'
   AND b.relay_config IS NULL
   AND b.project_id <> $1
   AND b.hub_url = (
       SELECT hub_url FROM federation_bindings
        WHERE project_id = $1 AND role = 'spoke' AND relay_config IS NULL
   )`, projectID)
	if err != nil {
		return nil, fmt.Errorf("list sibling spoke projects: %w", err)
	}
	var out []string
	for rows.Next() {
		var siblingUID string
		var enabled bool
		if err := rows.Scan(&siblingUID, &enabled); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("scan sibling spoke project: %w", err)
		}
		if enabled {
			out = append(out, siblingUID)
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, fmt.Errorf("iterate sibling spoke projects: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("close sibling spoke projects: %w", err)
	}
	return out, nil
}

type movePendingEntry struct {
	sourceUID string
	state     string
}

func movePendingEntries(ctx context.Context, tx *sql.Tx, siblingUID string) ([]movePendingEntry, error) {
	projectUIDs, err := listProjectUIDs(ctx, tx, 0)
	if err != nil {
		return nil, fmt.Errorf("list projects for move-pending import mappings: %w", err)
	}
	var out []movePendingEntry
	for _, sourceUID := range projectUIDs {
		val, ok, err := metaKeyValue(ctx, tx, federationImportMappingMovePendingKey(siblingUID, sourceUID))
		if err != nil {
			return nil, fmt.Errorf("read move-pending import mapping source: %w", err)
		}
		if ok {
			out = append(out, movePendingEntry{sourceUID: sourceUID, state: val})
		}
	}
	return out, nil
}

// ArmFederationImportMappingPendingPull records token on an already-pending
// reset marker for projectID so a held poll that began after the reset may
// finalize an exact-page replay, while a held poll started before the reset
// cannot.
func ArmFederationImportMappingPendingPull(ctx context.Context, tx *sql.Tx, projectID int64, token string) error {
	if token == "" {
		return nil
	}
	var projectUID string
	if err := tx.QueryRowContext(ctx, `SELECT uid FROM projects WHERE id=$1`, projectID).Scan(&projectUID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	}
	pendingKey := federationImportMappingPendingKey(projectUID)
	val, ok, err := metaKeyValue(ctx, tx, pendingKey)
	if err != nil {
		return fmt.Errorf("read pending federation import mappings marker: %w", err)
	}
	if !ok {
		return nil
	}
	next, changed, err := appendArmedToken(val, token)
	if err != nil || !changed {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE meta SET value=$1 WHERE key=$2`, next, pendingKey); err != nil {
		return fmt.Errorf("arm pending federation import mappings marker: %w", err)
	}
	return nil
}

// ArmFederationImportMappingMoves records the starting pull's token on any
// active reset recovery marker and waiting move handoffs for projectID. Only a
// pull whose token was armed after the reset or handoff may finalize or expire
// it, preventing an older overlapping empty response from discarding newer
// saved mappings.
func ArmFederationImportMappingMoves(ctx context.Context, tx *sql.Tx, projectID int64) error {
	var projectUID string
	if err := tx.QueryRowContext(ctx, `SELECT uid FROM projects WHERE id=$1`, projectID).Scan(&projectUID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	}
	token := db.FederationPullToken(ctx)
	pendingKey := federationImportMappingPendingKey(projectUID)
	if val, ok, err := metaKeyValue(ctx, tx, pendingKey); err != nil {
		return fmt.Errorf("read pending federation import mappings marker: %w", err)
	} else if ok {
		next, changed, err := appendArmedToken(val, token)
		if err != nil {
			return err
		}
		if changed {
			if _, err := tx.ExecContext(ctx, `UPDATE meta SET value=$1 WHERE key=$2`, next, pendingKey); err != nil {
				return fmt.Errorf("arm pending federation import mappings marker: %w", err)
			}
		}
	}
	hasMovePending, err := metaKeyExists(ctx, tx, federationImportMappingMoveAnyKey(projectUID))
	if err != nil {
		return fmt.Errorf("check move-pending federation import mappings: %w", err)
	}
	if !hasMovePending {
		return nil
	}
	entries, err := movePendingEntries(ctx, tx, projectUID)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		next, changed, err := appendArmedToken(entry.state, token)
		if err != nil {
			return err
		}
		if !changed {
			continue
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE meta SET value=$1 WHERE key=$2`,
			next, federationImportMappingMovePendingKey(projectUID, entry.sourceUID),
		); err != nil {
			return fmt.Errorf("arm move-pending import mapping handoff: %w", err)
		}
	}
	return nil
}

func cleanupMoveHandoffIfUnreferenced(ctx context.Context, tx *sql.Tx, sourceUID string) error {
	projectUIDs, err := listProjectUIDs(ctx, tx, 0)
	if err != nil {
		return fmt.Errorf("list projects for move-pending cleanup: %w", err)
	}
	for _, siblingUID := range projectUIDs {
		ok, err := metaKeyExists(ctx, tx, federationImportMappingMovePendingKey(siblingUID, sourceUID))
		if err != nil {
			return fmt.Errorf("check remaining move-pending siblings: %w", err)
		}
		if ok {
			return nil
		}
	}
	if err := deleteHexPrefixedMeta(ctx, tx, db.FederationImportMappingMovePrefix, sourceUID); err != nil {
		return fmt.Errorf("delete expired move import mappings: %w", err)
	}
	return nil
}

// CompleteFederationImportMappings finishes reset-saved import mapping recovery
// once a project's pull or relay reset reaches the end of the hub's current
// feed. Label mappings are restored only here so multi-page label removals
// cannot leave stale label ownership behind. Any remaining unmatched mappings
// are discarded immediately (or handed off for one sync pass to sibling spokes
// on the same hub so issues moved before the purge keep their mappings).
func CompleteFederationImportMappings(ctx context.Context, tx *sql.Tx, projectID int64) error {
	var projectUID string
	if err := tx.QueryRowContext(ctx, `SELECT uid FROM projects WHERE id=$1`, projectID).Scan(&projectUID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	}
	pullToken := db.FederationPullToken(ctx)
	pendingKey := federationImportMappingPendingKey(projectUID)
	pendingVal, pending, err := metaKeyValue(ctx, tx, pendingKey)
	if err != nil {
		return fmt.Errorf("check pending federation import mappings: %w", err)
	}
	if pending && (pullToken == "" || hasArmedToken(pendingVal, pullToken)) {
		if err := restoreProjectFederationImportMappings(ctx, tx, projectID, true); err != nil {
			return err
		}
		if err := pruneOrphanedLabelImportMappings(ctx, tx, projectID); err != nil {
			return err
		}
		if err := clearStalePendingImportMappings(ctx, tx, projectID); err != nil {
			return err
		}
		// If unmatched mappings remain after final restore, either hand them off
		// to sibling spokes on the same hub (in case an issue moved before this
		// project reset) or discard them immediately so purged bodies never linger.
		remaining, err := readHexPrefixedMeta(ctx, tx, db.FederationImportMappingMetadataPrefix, projectUID)
		if err != nil {
			return fmt.Errorf("read remaining saved federation import mappings: %w", err)
		}
		if err := deleteHexPrefixedMeta(ctx, tx, db.FederationImportMappingMetadataPrefix, projectUID); err != nil {
			return fmt.Errorf("clear federation import mappings: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM meta WHERE key=$1`, pendingKey); err != nil {
			return fmt.Errorf("clear pending federation import mappings marker: %w", err)
		}
		if len(remaining) > 0 {
			siblings, err := enabledSiblingSpokeUIDs(ctx, tx, projectID)
			if err != nil {
				return err
			}
			if len(siblings) > 0 {
				var handedOff bool
				for _, item := range remaining {
					var m savedFederationImportMapping
					if err := json.Unmarshal([]byte(item.value), &m); err != nil {
						continue
					}
					if m.ProjectUID != "" && m.ProjectUID != projectUID {
						continue
					}
					moveKey := federationImportMappingMoveKey(projectUID, projectUID, m.ObjectType, m.Source, m.ExternalID)
					if _, err := tx.ExecContext(ctx, `INSERT INTO meta(key, value) VALUES($1, $2) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, moveKey, item.value); err != nil {
						return fmt.Errorf("store moved federation import mapping: %w", err)
					}
					handedOff = true
				}
				if handedOff {
					for _, siblingUID := range siblings {
						if _, err := tx.ExecContext(ctx, `INSERT INTO meta(key, value) VALUES($1, $2) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, federationImportMappingMovePendingKey(siblingUID, projectUID), moveHandoffWaiting); err != nil {
							return fmt.Errorf("mark sibling move-pending import mappings: %w", err)
						}
						if _, err := tx.ExecContext(ctx, `INSERT INTO meta(key, value) VALUES($1, '1') ON CONFLICT(key) DO UPDATE SET value=excluded.value`, federationImportMappingMoveAnyKey(siblingUID)); err != nil {
							return fmt.Errorf("mark sibling move-any import mappings: %w", err)
						}
					}
				}
			}
		}
	}

	// Wait to restore or expire sibling move handoffs until this project's own
	// reset replay has completed, so destination-owned mappings are already in
	// import_mappings when moved-mapping collision detection runs.
	stillPending, err := metaKeyExists(ctx, tx, pendingKey)
	if err != nil {
		return fmt.Errorf("recheck pending federation import mappings: %w", err)
	}
	if stillPending {
		return nil
	}

	moveAnyKey := federationImportMappingMoveAnyKey(projectUID)
	hasMovePending, err := metaKeyExists(ctx, tx, moveAnyKey)
	if err != nil {
		return fmt.Errorf("check move-pending federation import mappings: %w", err)
	}
	if !hasMovePending {
		return nil
	}
	if err := restoreMovedFederationImportMappings(ctx, tx, projectID, true); err != nil {
		return err
	}
	entries, err := movePendingEntries(ctx, tx, projectUID)
	if err != nil {
		return err
	}
	stillWaiting := false
	for _, entry := range entries {
		if !hasArmedToken(entry.state, pullToken) {
			stillWaiting = true
			continue
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM meta WHERE key=$1`, federationImportMappingMovePendingKey(projectUID, entry.sourceUID)); err != nil {
			return fmt.Errorf("clear move-pending federation import mappings marker: %w", err)
		}
		if err := cleanupMoveHandoffIfUnreferenced(ctx, tx, entry.sourceUID); err != nil {
			return err
		}
	}
	if !stillWaiting {
		if _, err := tx.ExecContext(ctx, `DELETE FROM meta WHERE key=$1`, moveAnyKey); err != nil {
			return fmt.Errorf("clear move-any federation import mappings marker: %w", err)
		}
	}
	return nil
}

// ClearFederationImportMappings discards all saved import mappings and move
// handoffs owned by or waiting on projectID (for example when leaving federation).
func ClearFederationImportMappings(ctx context.Context, tx *sql.Tx, projectID int64) error {
	var projectUID string
	if err := tx.QueryRowContext(ctx, `SELECT uid FROM projects WHERE id=$1`, projectID).Scan(&projectUID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	}
	pendingKey := federationImportMappingPendingKey(projectUID)
	pending, err := metaKeyExists(ctx, tx, pendingKey)
	if err != nil {
		return fmt.Errorf("check pending federation import mappings: %w", err)
	}
	if pending {
		if err := deleteHexPrefixedMeta(ctx, tx, db.FederationImportMappingMetadataPrefix, projectUID); err != nil {
			return fmt.Errorf("clear federation import mappings: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM meta WHERE key=$1`, pendingKey); err != nil {
			return fmt.Errorf("clear pending federation import mappings marker: %w", err)
		}
	}
	// Clean up move handoffs emitted by projectUID and clear any sibling's
	// move_any sentinel when this was its last remaining handoff.
	if err := deleteHexPrefixedMeta(ctx, tx, db.FederationImportMappingMovePrefix, projectUID); err != nil {
		return fmt.Errorf("clear emitted move import mappings: %w", err)
	}
	otherProjectUIDs, err := listProjectUIDs(ctx, tx, projectID)
	if err != nil {
		return fmt.Errorf("list sibling projects for leaving move-pending cleanup: %w", err)
	}
	for _, siblingUID := range otherProjectUIDs {
		siblingPendingKey := federationImportMappingMovePendingKey(siblingUID, projectUID)
		ok, err := metaKeyExists(ctx, tx, siblingPendingKey)
		if err != nil {
			return fmt.Errorf("check sibling move-pending marker for leaving project: %w", err)
		}
		if !ok {
			continue
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM meta WHERE key=$1`, siblingPendingKey); err != nil {
			return fmt.Errorf("clear sibling move-pending marker for leaving project: %w", err)
		}
		remaining, err := movePendingEntries(ctx, tx, siblingUID)
		if err != nil {
			return err
		}
		if len(remaining) == 0 {
			if _, err := tx.ExecContext(ctx, `DELETE FROM meta WHERE key=$1`, federationImportMappingMoveAnyKey(siblingUID)); err != nil {
				return fmt.Errorf("clear sibling move-any marker for leaving project: %w", err)
			}
		}
	}
	// Clean up move handoffs waiting on projectUID.
	moveAnyKey := federationImportMappingMoveAnyKey(projectUID)
	hasMovePending, err := metaKeyExists(ctx, tx, moveAnyKey)
	if err != nil {
		return fmt.Errorf("check move-pending federation import mappings: %w", err)
	}
	if hasMovePending {
		entries, err := movePendingEntries(ctx, tx, projectUID)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM meta WHERE key=$1`, moveAnyKey); err != nil {
			return fmt.Errorf("clear move-any federation import mappings marker: %w", err)
		}
		for _, entry := range entries {
			if _, err := tx.ExecContext(ctx, `DELETE FROM meta WHERE key=$1`, federationImportMappingMovePendingKey(projectUID, entry.sourceUID)); err != nil {
				return fmt.Errorf("clear move-pending federation import mappings marker: %w", err)
			}
			if err := cleanupMoveHandoffIfUnreferenced(ctx, tx, entry.sourceUID); err != nil {
				return err
			}
		}
	}
	return nil
}

// RestoreFederationImportMappings restores saved import mappings (issues,
// comments, and links; labels wait for CompleteFederationImportMappings) for
// each listed project whose target entities have been materialized. Exact
// primary-key sentinel lookups make normal syncs O(log N) without scanning meta.
func RestoreFederationImportMappings(ctx context.Context, tx *sql.Tx, projectIDs ...int64) error {
	var visited []int64
	for _, projectID := range projectIDs {
		if projectID <= 0 || slices.Contains(visited, projectID) {
			continue
		}
		visited = append(visited, projectID)
		if err := restoreProjectFederationImportMappings(ctx, tx, projectID, false); err != nil {
			return err
		}
		if err := restoreMovedFederationImportMappings(ctx, tx, projectID, false); err != nil {
			return err
		}
	}
	return nil
}

func loadProjectIssueIDsByUID(ctx context.Context, tx *sql.Tx, projectID int64) (map[string]int64, error) {
	rows, err := tx.QueryContext(ctx, `SELECT uid, id FROM issues WHERE project_id=$1`, projectID)
	if err != nil {
		return nil, fmt.Errorf("load project issues for import mapping restore: %w", err)
	}
	ids := make(map[string]int64)
	for rows.Next() {
		var issueUID string
		var issueID int64
		if err := rows.Scan(&issueUID, &issueID); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("scan project issue for import mapping restore: %w", err)
		}
		ids[issueUID] = issueID
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, fmt.Errorf("iterate project issues for import mapping restore: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("close project issues for import mapping restore: %w", err)
	}
	return ids, nil
}

func restoreMappingEntry(
	ctx context.Context,
	tx *sql.Tx,
	item savedMetaEntry,
	m savedFederationImportMapping,
	targetProjectID int64,
	issueID int64,
	includeLabels bool,
	rehomed bool,
) (restored bool, err error) {
	var commentID, linkID sql.NullInt64
	dropInvalid := false
	switch m.ObjectType {
	case "issue":
	case "label":
		if !includeLabels {
			return false, nil
		}
		if m.Label == nil {
			dropInvalid = true
		} else {
			var hasLabel bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM issue_labels WHERE issue_id=$1 AND label=$2)`, issueID, *m.Label).Scan(&hasLabel); err != nil {
				return false, fmt.Errorf("resolve import mapping label %s: %w", *m.Label, err)
			}
			if !hasLabel {
				return false, nil
			}
		}
	case "comment":
		if m.CommentUID == "" {
			dropInvalid = true
		} else {
			var id int64
			err := tx.QueryRowContext(ctx, `SELECT id FROM comments WHERE issue_id=$1 AND uid=$2`, issueID, m.CommentUID).Scan(&id)
			if errors.Is(err, sql.ErrNoRows) {
				return false, nil
			}
			if err != nil {
				return false, fmt.Errorf("resolve import mapping comment %s: %w", m.CommentUID, err)
			}
			commentID = sql.NullInt64{Int64: id, Valid: true}
		}
	case "link":
		if m.LinkFromUID == "" || m.LinkToUID == "" || m.LinkType == "" {
			dropInvalid = true
		} else {
			var id int64
			if m.LinkType == "related" {
				err = tx.QueryRowContext(ctx,
					`SELECT id FROM links WHERE type='related' AND ((from_issue_uid=$1 AND to_issue_uid=$2) OR (from_issue_uid=$2 AND to_issue_uid=$1)) LIMIT 1`,
					m.LinkFromUID, m.LinkToUID).Scan(&id)
			} else {
				err = tx.QueryRowContext(ctx,
					`SELECT id FROM links WHERE type=$1 AND from_issue_uid=$2 AND to_issue_uid=$3 LIMIT 1`,
					m.LinkType, m.LinkFromUID, m.LinkToUID).Scan(&id)
			}
			if errors.Is(err, sql.ErrNoRows) {
				return false, nil
			}
			if err != nil {
				return false, fmt.Errorf("resolve import mapping link %s->%s (%s): %w", m.LinkFromUID, m.LinkToUID, m.LinkType, err)
			}
			linkID = sql.NullInt64{Int64: id, Valid: true}
		}
	default:
		dropInvalid = true
	}
	if dropInvalid {
		if _, err := tx.ExecContext(ctx, `DELETE FROM meta WHERE key=$1`, item.key); err != nil {
			return false, fmt.Errorf("drop invalid federation import mapping %s: %w", item.key, err)
		}
		return true, nil
	}
	observedStatus := m.ObservedStatus
	observedStatusAt := m.ObservedStatusAt
	pendingEventUID := m.PendingEventUID
	remoteLocator := m.RemoteLocator
	if rehomed {
		// Moving an issue into another project drops source-binding status state,
		// matching MoveIssueProject.
		observedStatus, observedStatusAt, pendingEventUID, remoteLocator = nil, nil, nil, nil
	} else if pendingEventUID != nil && *pendingEventUID != "" {
		if m.ObjectType != "issue" {
			pendingEventUID = nil
		} else {
			var eventExists bool
			if err := tx.QueryRowContext(ctx,
				`SELECT EXISTS(
					SELECT 1 FROM events
					WHERE project_id=$1 AND uid=$2 AND issue_uid=$3
					  AND (issue_id IS NULL OR issue_id=$4)
					  AND type IN ('issue.closed', 'issue.reopened')
				)`,
				targetProjectID, *pendingEventUID, m.IssueUID, issueID,
			).Scan(&eventExists); err != nil {
				return false, fmt.Errorf("validate import mapping pending event %s: %w", *pendingEventUID, err)
			}
			if !eventExists {
				pendingEventUID = nil
			}
		}
	}
	importedAt := m.ImportedAt
	if importedAt == "" {
		importedAt = time.Now().UTC().Format(db.EventTimestampFormat)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO import_mappings(
 source, external_id, object_type, project_id, issue_id, comment_id, link_id,
 label, source_updated_at, imported_at, observed_status, observed_status_at,
 pending_event_uid, remote_locator, source_snapshot
) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15)
ON CONFLICT(source, external_id, object_type, project_id) DO UPDATE
 SET pending_event_uid = CASE
   WHEN import_mappings.pending_event_uid IS NOT NULL AND excluded.pending_event_uid IS NULL THEN NULL
   ELSE import_mappings.pending_event_uid
 END`,
		m.Source, m.ExternalID, m.ObjectType, targetProjectID, issueID, commentID, linkID,
		m.Label, m.SourceUpdatedAt, importedAt, observedStatus, observedStatusAt,
		pendingEventUID, remoteLocator, m.SourceSnapshot,
	); err != nil {
		return false, fmt.Errorf("restore federation import mapping %s: %w", item.key, err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM meta WHERE key=$1`, item.key); err != nil {
		return false, fmt.Errorf("consume federation import mapping %s: %w", item.key, err)
	}
	return true, nil
}

func restoreProjectFederationImportMappings(ctx context.Context, tx *sql.Tx, projectID int64, includeLabels bool) error {
	var projectUID string
	if err := tx.QueryRowContext(ctx, `SELECT uid FROM projects WHERE id=$1`, projectID).Scan(&projectUID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	}
	pendingKey := federationImportMappingPendingKey(projectUID)
	hasPending, err := metaKeyExists(ctx, tx, pendingKey)
	if err != nil {
		return fmt.Errorf("check pending federation import mappings: %w", err)
	}
	if !hasPending {
		return nil
	}
	pending, err := readHexPrefixedMeta(ctx, tx, db.FederationImportMappingMetadataPrefix, projectUID)
	if err != nil {
		return fmt.Errorf("read saved federation import mappings: %w", err)
	}
	if len(pending) == 0 {
		if includeLabels {
			if _, err := tx.ExecContext(ctx, `DELETE FROM meta WHERE key=$1`, pendingKey); err != nil {
				return fmt.Errorf("clear empty pending federation import mappings marker: %w", err)
			}
		}
		return nil
	}
	projectIDByUID := map[string]int64{projectUID: projectID}
	issuesByProject := map[int64]map[string]int64{}
	localIssues, err := loadProjectIssueIDsByUID(ctx, tx, projectID)
	if err != nil {
		return err
	}
	issuesByProject[projectID] = localIssues

	claimPlaceholders := map[int64]bool{}
	remaining := 0
	for _, item := range pending {
		var m savedFederationImportMapping
		if err := json.Unmarshal([]byte(item.value), &m); err != nil {
			return fmt.Errorf("decode saved federation import mapping %s: %w", item.key, err)
		}
		targetProjectUID := m.ProjectUID
		if targetProjectUID == "" {
			targetProjectUID = projectUID
		}
		targetProjectID, ok := projectIDByUID[targetProjectUID]
		if !ok {
			err := tx.QueryRowContext(ctx, `SELECT id FROM projects WHERE uid=$1`, targetProjectUID).Scan(&targetProjectID)
			if errors.Is(err, sql.ErrNoRows) {
				projectIDByUID[targetProjectUID] = 0
				remaining++
				continue
			}
			if err != nil {
				return fmt.Errorf("resolve import mapping project %s: %w", targetProjectUID, err)
			}
			projectIDByUID[targetProjectUID] = targetProjectID
		}
		if targetProjectID == 0 {
			remaining++
			continue
		}
		projectIssues, loaded := issuesByProject[targetProjectID]
		if !loaded {
			projectIssues, err = loadProjectIssueIDsByUID(ctx, tx, targetProjectID)
			if err != nil {
				return err
			}
			issuesByProject[targetProjectID] = projectIssues
		}
		issueID, ok := projectIssues[m.IssueUID]
		if !ok {
			remaining++
			continue
		}
		// During intermediate replay pages, do not consume saved mappings for
		// an issue row that has no replayed event in events yet (for example a
		// claim-retained placeholder, including right after its last pending
		// claim is rejected before materialization prunes the placeholder): the
		// saved mapping must remain in meta until the issue's own event replays.
		if !includeLabels {
			placeholder, checked := claimPlaceholders[issueID]
			if !checked {
				if err := tx.QueryRowContext(ctx,
					`SELECT NOT EXISTS(
						SELECT 1 FROM events
						 WHERE project_id=$1 AND issue_uid=$2
					)`,
					targetProjectID, m.IssueUID,
				).Scan(&placeholder); err != nil {
					return fmt.Errorf("check un-replayed placeholder issue %d: %w", issueID, err)
				}
				claimPlaceholders[issueID] = placeholder
			}
			if placeholder {
				remaining++
				continue
			}
		}
		restored, err := restoreMappingEntry(ctx, tx, item, m, targetProjectID, issueID, includeLabels, false)
		if err != nil {
			return err
		}
		if !restored {
			remaining++
		}
	}
	if remaining == 0 && includeLabels {
		if _, err := tx.ExecContext(ctx, `DELETE FROM meta WHERE key=$1`, pendingKey); err != nil {
			return fmt.Errorf("clear pending federation import mappings marker: %w", err)
		}
	}
	return nil
}

func restoreMovedFederationImportMappings(ctx context.Context, tx *sql.Tx, projectID int64, includeLabels bool) error {
	var projectUID string
	if err := tx.QueryRowContext(ctx, `SELECT uid FROM projects WHERE id=$1`, projectID).Scan(&projectUID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	}
	hasMovePending, err := metaKeyExists(ctx, tx, federationImportMappingMoveAnyKey(projectUID))
	if err != nil {
		return fmt.Errorf("check move-pending federation import mappings: %w", err)
	}
	if !hasMovePending {
		return nil
	}
	// If the destination project itself is mid-replay from its own reset, wait
	// until its own saved mappings are restored before restoring moved mappings
	// so a moved issue replayed ahead of an existing destination issue cannot
	// steal its external ID.
	dstPending, err := metaKeyExists(ctx, tx, federationImportMappingPendingKey(projectUID))
	if err != nil {
		return fmt.Errorf("check destination pending federation import mappings: %w", err)
	}
	if dstPending {
		return nil
	}
	entries, err := movePendingEntries(ctx, tx, projectUID)
	if err != nil {
		return err
	}
	if len(entries) == 0 {
		return nil
	}
	localIssues, err := loadProjectIssueIDsByUID(ctx, tx, projectID)
	if err != nil {
		return err
	}
	if len(localIssues) == 0 {
		return nil
	}
	type movedMappingItem struct {
		entry savedMetaEntry
		data  savedFederationImportMapping
	}
	for _, entry := range entries {
		savedItems, err := readHexPrefixedMeta(ctx, tx, db.FederationImportMappingMovePrefix, entry.sourceUID)
		if err != nil {
			return fmt.Errorf("read moved federation import mappings: %w", err)
		}
		byIssueUID := map[string][]movedMappingItem{}
		var issueOrder []string
		for _, item := range savedItems {
			var m savedFederationImportMapping
			if err := json.Unmarshal([]byte(item.value), &m); err != nil {
				return fmt.Errorf("decode moved federation import mapping %s: %w", item.key, err)
			}
			if _, ok := localIssues[m.IssueUID]; !ok {
				continue
			}
			if _, seen := byIssueUID[m.IssueUID]; !seen {
				issueOrder = append(issueOrder, m.IssueUID)
			}
			byIssueUID[m.IssueUID] = append(byIssueUID[m.IssueUID], movedMappingItem{entry: item, data: m})
		}
		for _, issueUID := range issueOrder {
			issueID := localIssues[issueUID]
			group := byIssueUID[issueUID]
			// Match federated move validation: reject the colliding move
			// atomically with ProjectMergeImportMappingCollisionError instead
			// of silently splitting issue/comment/label ownership across two
			// issues in the destination project.
			var collisions []db.ProjectMergeImportMappingCollision
			for _, item := range group {
				var conflict bool
				if err := tx.QueryRowContext(ctx,
					`SELECT EXISTS(
						SELECT 1 FROM import_mappings
						 WHERE project_id=$1
						   AND source=$2
						   AND external_id=$3
						   AND object_type=$4
						   AND issue_id<>$5
					)`,
					projectID, item.data.Source, item.data.ExternalID, item.data.ObjectType, issueID,
				).Scan(&conflict); err != nil {
					return fmt.Errorf("check moved import mapping collision: %w", err)
				}
				if conflict {
					collisions = append(collisions, db.ProjectMergeImportMappingCollision{
						Source:     item.data.Source,
						ExternalID: item.data.ExternalID,
						ObjectType: item.data.ObjectType,
					})
				}
			}
			if len(collisions) > 0 {
				slices.SortFunc(collisions, func(a, b db.ProjectMergeImportMappingCollision) int {
					if a.Source != b.Source {
						if a.Source < b.Source {
							return -1
						}
						return 1
					}
					if a.ObjectType != b.ObjectType {
						if a.ObjectType < b.ObjectType {
							return -1
						}
						return 1
					}
					if a.ExternalID < b.ExternalID {
						return -1
					}
					if a.ExternalID > b.ExternalID {
						return 1
					}
					return 0
				})
				if len(collisions) > 20 {
					collisions = collisions[:20]
				}
				return fmt.Errorf("%w: %w", db.ErrFederationIngestValidation, &db.ProjectMergeImportMappingCollisionError{Mappings: collisions})
			}
			for _, item := range group {
				if _, err := restoreMappingEntry(ctx, tx, item.entry, item.data, projectID, issueID, includeLabels, true); err != nil {
					return err
				}
			}
		}
	}
	return nil
}
