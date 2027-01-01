package jsonl

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"iter"
	"strconv"
	"strings"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/crondb"
	"go.kenn.io/kata/internal/db/mcpevent"
	"go.kenn.io/kata/internal/metadata"
)

// ExportOptions controls which rows are exported.
type ExportOptions struct {
	ProjectID      int64
	IncludeDeleted bool
	// AttachmentCount, when set, accumulates valid references on exported issues.
	AttachmentCount *int
}

func (opts ExportOptions) countAttachments(raw jsontext.Value) {
	if opts.AttachmentCount == nil || string(raw) == "{}" {
		return
	}
	var values map[string]jsontext.Value
	if json.Unmarshal(raw, &values) != nil {
		return
	}
	for key, value := range values {
		if !strings.HasPrefix(key, metadata.AttachmentPrefix) {
			continue
		}
		if _, valid := metadata.Valid(value); valid {
			*opts.AttachmentCount++
		}
	}
}

type exportQuerier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// exportForCutover writes a deterministic JSONL export of a legacy SQLite
// source DB. It is intentionally SQLite-bound because it reads pre-v10
// databases through PRAGMA introspection and version-gated SELECT projections.
func exportForCutover(ctx context.Context, d exportQuerier, w io.Writer, opts ExportOptions) error {
	return exportSnapshot(ctx, d, w, opts)
}

func exportSnapshot(ctx context.Context, d exportQuerier, w io.Writer, opts ExportOptions) error {
	enc := NewEncoder(w)

	version, err := schemaVersion(ctx, d)
	if err != nil {
		return err
	}
	sourceSchemaVersion, err := strconv.Atoi(version)
	if err != nil {
		return fmt.Errorf("parse schema_version %q: %w", version, err)
	}
	if err := writeRecord(enc, KindMeta, metaRecord{Key: "export_version", Value: version}); err != nil {
		return err
	}
	if err := exportMeta(ctx, d, enc, opts); err != nil {
		return err
	}
	if err := exportProjects(ctx, d, enc, opts, sourceSchemaVersion); err != nil {
		return err
	}
	if err := exportProjectAliases(ctx, d, enc, opts); err != nil {
		return err
	}
	if sourceSchemaVersion >= 19 {
		if err := exportIssueSyncBindings(ctx, d, enc, opts); err != nil {
			return err
		}
		if err := exportIssueSyncStatus(ctx, d, enc, opts); err != nil {
			return err
		}
	} else if sourceSchemaVersion >= 17 {
		hasLegacyGitHubSync, err := tableHasColumn(ctx, d, "github_sync_bindings", "repo_node_id")
		if err != nil {
			return err
		}
		if hasLegacyGitHubSync {
			if err := exportLegacyGitHubSyncBindings(ctx, d, enc, opts); err != nil {
				return err
			}
			if err := exportLegacyGitHubSyncStatus(ctx, d, enc, opts); err != nil {
				return err
			}
		} else {
			if err := exportIssueSyncBindings(ctx, d, enc, opts); err != nil {
				return err
			}
			if err := exportIssueSyncStatus(ctx, d, enc, opts); err != nil {
				return err
			}
		}
	}
	if sourceSchemaVersion >= 10 {
		if err := exportRecurrences(ctx, d, enc, opts); err != nil {
			return err
		}
	}
	if err := exportIssues(ctx, d, enc, opts, sourceSchemaVersion); err != nil {
		return err
	}
	if err := exportComments(ctx, d, enc, opts, sourceSchemaVersion); err != nil {
		return err
	}
	if err := exportIssueLabels(ctx, d, enc, opts); err != nil {
		return err
	}
	if err := exportLinks(ctx, d, enc, opts, sourceSchemaVersion); err != nil {
		return err
	}
	if sourceSchemaVersion >= 5 {
		if err := exportImportMappings(ctx, d, enc, opts, sourceSchemaVersion); err != nil {
			return err
		}
	}
	if sourceSchemaVersion >= 26 {
		if err := exportExternalFieldMappings(ctx, d, enc, opts); err != nil {
			return err
		}
		if err := exportExternalRootBindings(ctx, d, enc, opts); err != nil {
			return err
		}
		if err := exportExternalFieldStates(ctx, d, enc, opts); err != nil {
			return err
		}
	}
	if sourceSchemaVersion >= 12 {
		if err := exportFederationBindings(ctx, d, enc, opts, sourceSchemaVersion); err != nil {
			return err
		}
	}
	if sourceSchemaVersion >= 12 {
		if err := exportFederationSyncStatus(ctx, d, enc, opts); err != nil {
			return err
		}
	}
	if sourceSchemaVersion >= 12 {
		if err := exportFederationQuarantine(ctx, d, enc, opts); err != nil {
			return err
		}
	}
	if sourceSchemaVersion >= 12 {
		if err := exportFederationEnrollments(ctx, d, enc, opts, sourceSchemaVersion); err != nil {
			return err
		}
	}
	if sourceSchemaVersion >= 12 {
		if err := exportIssueClaims(ctx, d, enc, opts); err != nil {
			return err
		}
		if err := exportPendingClaimRequests(ctx, d, enc, opts, sourceSchemaVersion); err != nil {
			return err
		}
	}
	if sourceSchemaVersion >= 31 {
		f := db.ExportFilter{IncludeDeleted: opts.IncludeDeleted}
		if opts.ProjectID > 0 {
			f.ProjectID = &opts.ProjectID
		}
		if err := streamExport(enc, KindCronJob, crondb.ExportCronJobsSQL(ctx, d.QueryContext, f)); err != nil {
			return err
		}
		if err := streamExport(enc, KindCronWorkflow, crondb.ExportCronWorkflowsSQL(ctx, d.QueryContext, f)); err != nil {
			return err
		}
		if err := streamExport(enc, KindCronRun, crondb.ExportCronRunsSQL(ctx, d.QueryContext, f)); err != nil {
			return err
		}
	}
	if err := exportEvents(ctx, d, enc, opts, sourceSchemaVersion); err != nil {
		return err
	}
	if err := exportPurgeLog(ctx, d, enc, opts, sourceSchemaVersion); err != nil {
		return err
	}
	// project_purge_log was introduced at schema v20. A legacy cutover from an
	// older source must not SELECT from a table that does not exist there, so
	// gate the export on the source version; the table only ever holds rows at
	// v20+ anyway.
	if sourceSchemaVersion >= 20 {
		if err := exportProjectPurgeLog(ctx, d, enc, opts); err != nil {
			return err
		}
	}
	if err := exportSQLiteSequence(ctx, d, enc); err != nil {
		return err
	}
	if sourceSchemaVersion >= 33 && opts.ProjectID == 0 {
		// Schema 33 introduced hub-local policy. Cutover opens a native SQLite
		// store even for older sources, so use its existing owner-backup exporter.
		// Older versions have no policy tables and never enter this branch.
		exporter, ok := d.(interface {
			ExportProjectAccess(context.Context) iter.Seq2[db.ImportRecord, error]
		})
		if !ok {
			return fmt.Errorf("cutover source cannot export project access policy")
		}
		for record, err := range exporter.ExportProjectAccess(ctx) {
			if err != nil {
				return err
			}
			if err := writeRecord(enc, Kind(record.ImportKind()), record); err != nil {
				return err
			}
		}
	}
	if sourceSchemaVersion >= 33 {
		exporter, ok := d.(interface {
			ExportAttribution(context.Context, db.ExportFilter) iter.Seq2[db.ImportRecord, error]
		})
		if !ok {
			return fmt.Errorf("cutover source cannot export root provenance")
		}
		filter := db.ExportFilter{IncludeDeleted: opts.IncludeDeleted}
		if opts.ProjectID > 0 {
			filter.ProjectID = &opts.ProjectID
		}
		if err := exportAttribution(ctx, enc, exporter, filter); err != nil {
			return err
		}
	}
	if sourceSchemaVersion >= 33 && opts.ProjectID == 0 {
		exporter, ok := d.(interface {
			ExportRelayState(context.Context) iter.Seq2[db.ImportRecord, error]
		})
		if !ok {
			return fmt.Errorf("cutover source cannot export relay delivery state")
		}
		if err := exportRelayState(ctx, enc, exporter); err != nil {
			return err
		}
	}

	if sourceSchemaVersion >= 33 {
		filter := db.ExportFilter{IncludeDeleted: opts.IncludeDeleted}
		if opts.ProjectID > 0 {
			filter.ProjectID = &opts.ProjectID
		}
		if err := exportEmbeddingArtifacts(ctx, enc, d, filter); err != nil {
			return err
		}
	}
	// Schema 50 introduced the table; earlier sources have nothing to export.
	// Subscriptions travel only in full exports and cutover.
	if sourceSchemaVersion >= 50 && opts.ProjectID == 0 {
		return streamExport(enc, KindMCPEventSubscription, mcpevent.ExportMCPEventSubscriptionsSQL(ctx, d.QueryContext, db.ExportFilter{IncludeDeleted: opts.IncludeDeleted}))
	}
	return nil
}

type metaRecord struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

func schemaVersion(ctx context.Context, d exportQuerier) (string, error) {
	var version string
	if err := d.QueryRowContext(ctx, `SELECT value FROM meta WHERE key='schema_version'`).Scan(&version); err != nil {
		return "", fmt.Errorf("read schema_version: %w", err)
	}
	return version, nil
}

func exportMeta(ctx context.Context, d exportQuerier, enc *Encoder, opts ExportOptions) error {
	var selectedProjectUID string
	var selectedIssues map[string]struct{}
	if opts.ProjectID != 0 {
		version, err := schemaVersion(ctx, d)
		if err != nil {
			return err
		}
		number, err := strconv.Atoi(version)
		if err != nil {
			return err
		}
		// Older schemas still need an existence check, even without UID-scoped metadata.
		query := `SELECT '' FROM projects WHERE id=?`
		if number >= 33 {
			query = `SELECT uid FROM projects WHERE id=?`
		}
		if err := d.QueryRowContext(ctx, query, opts.ProjectID).Scan(&selectedProjectUID); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrExportProjectNotFound
			}
			return err
		}
		if number >= 33 {
			issueQuery := `SELECT uid FROM issues WHERE project_id=?`
			if !opts.IncludeDeleted {
				issueQuery += ` AND deleted_at IS NULL`
			}
			issueRows, err := d.QueryContext(ctx, issueQuery, opts.ProjectID)
			if err != nil {
				return fmt.Errorf("export selected issue uids: %w", err)
			}
			selectedIssues = map[string]struct{}{}
			for issueRows.Next() {
				var uid string
				if err := issueRows.Scan(&uid); err != nil {
					_ = issueRows.Close()
					return fmt.Errorf("scan selected issue uid: %w", err)
				}
				if uid != "" {
					selectedIssues[uid] = struct{}{}
				}
			}
			if err := errors.Join(issueRows.Err(), issueRows.Close()); err != nil {
				return err
			}
		}
	}
	rows, err := d.QueryContext(ctx, `SELECT key, value FROM meta ORDER BY key ASC`)
	if err != nil {
		return fmt.Errorf("export meta: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var rec metaRecord
		if err := rows.Scan(&rec.Key, &rec.Value); err != nil {
			return fmt.Errorf("scan meta: %w", err)
		}
		if opts.ProjectID != 0 && (omitFederationLocalMeta(rec.Key, selectedProjectUID, selectedIssues) || strings.HasPrefix(rec.Key, db.AttributionUIResetMetadataPrefix) || strings.HasPrefix(rec.Key, db.ProjectStreamResetMetadataPrefix) || strings.HasPrefix(rec.Key, db.RelayResetMetadataPrefix) || strings.HasPrefix(rec.Key, db.RelayResetSupersededMetadataPrefix) || strings.HasPrefix(rec.Key, db.RelayResetBootstrapMetadataPrefix) || strings.HasPrefix(rec.Key, db.PendingCreationMetadataPrefix)) {
			continue
		}
		if opts.ProjectID != 0 && rec.Key == "project_access_revision" {
			continue
		}
		// The key check travels with the subscription rows: full backups only.
		if opts.ProjectID != 0 && rec.Key == db.MetaKeyMCPEventsKeyCheck {
			continue
		}
		// The Events scan position never travels: a restored database marks
		// every active subscription dirty once instead.
		if rec.Key == db.MetaKeyMCPEventsScanPosition || rec.Key == mcpevent.MetaKeyMCPEventsRematch {
			continue
		}
		if opts.ProjectID != 0 && strings.HasPrefix(rec.Key, db.RootKeyTransitionMetadataPrefix) && (selectedProjectUID == "" || !strings.HasPrefix(rec.Key, db.RootKeyTransitionMetadataPrefix+selectedProjectUID+".")) {
			continue
		}

		if err := writeRecord(enc, KindMeta, rec); err != nil {
			return err
		}
	}
	return rows.Err()
}

func exportProjects(ctx context.Context, d exportQuerier, enc *Encoder, opts ExportOptions, sourceSchemaVersion int) error {
	hasIdentity, err := tableHasColumn(ctx, d, "projects", "identity")
	if err != nil {
		return err
	}
	if hasIdentity {
		if sourceSchemaVersion < 2 {
			return exportProjectsV1(ctx, d, enc, opts)
		}
		if sourceSchemaVersion < 4 {
			return exportProjectsV2(ctx, d, enc, opts)
		}
		if sourceSchemaVersion < 7 {
			return exportProjectsV4(ctx, d, enc, opts)
		}
	}
	if sourceSchemaVersion < 8 {
		return exportProjectsV7(ctx, d, enc, opts)
	}
	if sourceSchemaVersion < 10 {
		return exportProjectsV8(ctx, d, enc, opts)
	}
	type record struct {
		ID        int64          `json:"id"`
		UID       string         `json:"uid"`
		Name      string         `json:"name"`
		CreatedAt string         `json:"created_at"`
		DeletedAt *string        `json:"deleted_at,omitempty"`
		Metadata  jsontext.Value `json:"metadata"`
		Revision  int64          `json:"revision"`
	}
	query := `SELECT id, uid, name, CAST(created_at AS TEXT),
	                 CAST(deleted_at AS TEXT), metadata, revision FROM projects`
	args := []any{}
	if opts.ProjectID > 0 {
		query += ` WHERE id = ?`
		args = append(args, opts.ProjectID)
	}
	query += ` ORDER BY id ASC`
	rows, err := d.QueryContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("export projects: %w", err)
	}
	return scanRecords(rows, KindProject, enc, func(rows *sql.Rows) (record, error) {
		var rec record
		var metadata string
		err := rows.Scan(&rec.ID, &rec.UID, &rec.Name, &rec.CreatedAt, &rec.DeletedAt,
			&metadata, &rec.Revision)
		if err != nil {
			return rec, err
		}
		if !jsontext.Value([]byte(metadata)).IsValid() {
			return rec, fmt.Errorf("project %d metadata is invalid JSON", rec.ID)
		}
		rec.Metadata = jsontext.Value(metadata)
		return rec, nil
	})
}

// exportProjectsV8 emits the v8/v9 projects projection: identity and
// next_issue_number are already gone, but metadata + revision are v10
// additions that don't exist on the source table yet. Reading them via the
// current path would fail with "no such column: metadata" on a real v9
// database, even though the v9 cutover fixture (which keeps the v10
// physical schema) does not surface this. The import path defaults
// metadata to {} and revision to 1 when those fields are absent from a
// record, so omitting them here produces correct v10 rows downstream.
func exportProjectsV8(ctx context.Context, d exportQuerier, enc *Encoder, opts ExportOptions) error {
	type record struct {
		ID        int64   `json:"id"`
		UID       string  `json:"uid"`
		Name      string  `json:"name"`
		CreatedAt string  `json:"created_at"`
		DeletedAt *string `json:"deleted_at,omitempty"`
	}
	query := `SELECT id, uid, name, CAST(created_at AS TEXT), CAST(deleted_at AS TEXT) FROM projects`
	args := []any{}
	if opts.ProjectID > 0 {
		query += ` WHERE id = ?`
		args = append(args, opts.ProjectID)
	}
	query += ` ORDER BY id ASC`
	rows, err := d.QueryContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("export projects: %w", err)
	}
	return scanRecords(rows, KindProject, enc, func(rows *sql.Rows) (record, error) {
		var rec record
		err := rows.Scan(&rec.ID, &rec.UID, &rec.Name, &rec.CreatedAt, &rec.DeletedAt)
		return rec, err
	})
}

// exportProjectsV7 emits the v7 projects projection (with next_issue_number
// and without the identity column). Used when cutting over from a v7 source.
func exportProjectsV7(ctx context.Context, d exportQuerier, enc *Encoder, opts ExportOptions) error {
	type record struct {
		ID              int64   `json:"id"`
		UID             string  `json:"uid"`
		Name            string  `json:"name"`
		CreatedAt       string  `json:"created_at"`
		NextIssueNumber int64   `json:"next_issue_number"`
		DeletedAt       *string `json:"deleted_at,omitempty"`
	}
	query := `SELECT id, uid, name, CAST(created_at AS TEXT), next_issue_number,
	                 CAST(deleted_at AS TEXT) FROM projects`
	args := []any{}
	if opts.ProjectID > 0 {
		query += ` WHERE id = ?`
		args = append(args, opts.ProjectID)
	}
	query += ` ORDER BY id ASC`
	rows, err := d.QueryContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("export projects: %w", err)
	}
	return scanRecords(rows, KindProject, enc, func(rows *sql.Rows) (record, error) {
		var rec record
		err := rows.Scan(&rec.ID, &rec.UID, &rec.Name, &rec.CreatedAt,
			&rec.NextIssueNumber, &rec.DeletedAt)
		return rec, err
	})
}

func exportProjectsV4(ctx context.Context, d exportQuerier, enc *Encoder, opts ExportOptions) error {
	type record struct {
		ID              int64   `json:"id"`
		UID             string  `json:"uid"`
		Identity        string  `json:"identity"`
		Name            string  `json:"name"`
		CreatedAt       string  `json:"created_at"`
		NextIssueNumber int64   `json:"next_issue_number"`
		DeletedAt       *string `json:"deleted_at,omitempty"`
	}
	query := `SELECT id, uid, identity, name, CAST(created_at AS TEXT), next_issue_number,
	                 CAST(deleted_at AS TEXT) FROM projects`
	args := []any{}
	if opts.ProjectID > 0 {
		query += ` WHERE id = ?`
		args = append(args, opts.ProjectID)
	}
	query += ` ORDER BY id ASC`
	rows, err := d.QueryContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("export projects: %w", err)
	}
	return scanRecords(rows, KindProject, enc, func(rows *sql.Rows) (record, error) {
		var rec record
		err := rows.Scan(&rec.ID, &rec.UID, &rec.Identity, &rec.Name, &rec.CreatedAt,
			&rec.NextIssueNumber, &rec.DeletedAt)
		return rec, err
	})
}

// exportProjectsV2 covers schema versions 2 and 3 (UID present, deleted_at
// absent). Kept distinct so cutover from v3→v4 reads the source via the
// pre-v4 column list and lets the import path default deleted_at to NULL.
func exportProjectsV2(ctx context.Context, d exportQuerier, enc *Encoder, opts ExportOptions) error {
	type record struct {
		ID              int64  `json:"id"`
		UID             string `json:"uid"`
		Identity        string `json:"identity"`
		Name            string `json:"name"`
		CreatedAt       string `json:"created_at"`
		NextIssueNumber int64  `json:"next_issue_number"`
	}
	query := `SELECT id, uid, identity, name, CAST(created_at AS TEXT), next_issue_number FROM projects`
	args := []any{}
	if opts.ProjectID > 0 {
		query += ` WHERE id = ?`
		args = append(args, opts.ProjectID)
	}
	query += ` ORDER BY id ASC`
	rows, err := d.QueryContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("export projects: %w", err)
	}
	return scanRecords(rows, KindProject, enc, func(rows *sql.Rows) (record, error) {
		var rec record
		err := rows.Scan(&rec.ID, &rec.UID, &rec.Identity, &rec.Name, &rec.CreatedAt, &rec.NextIssueNumber)
		return rec, err
	})
}

func exportProjectsV1(ctx context.Context, d exportQuerier, enc *Encoder, opts ExportOptions) error {
	type record struct {
		ID              int64  `json:"id"`
		Identity        string `json:"identity"`
		Name            string `json:"name"`
		CreatedAt       string `json:"created_at"`
		NextIssueNumber int64  `json:"next_issue_number"`
	}
	query := `SELECT id, identity, name, CAST(created_at AS TEXT), next_issue_number FROM projects`
	args := []any{}
	if opts.ProjectID > 0 {
		query += ` WHERE id = ?`
		args = append(args, opts.ProjectID)
	}
	query += ` ORDER BY id ASC`
	rows, err := d.QueryContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("export projects: %w", err)
	}
	return scanRecords(rows, KindProject, enc, func(rows *sql.Rows) (record, error) {
		var rec record
		err := rows.Scan(&rec.ID, &rec.Identity, &rec.Name, &rec.CreatedAt, &rec.NextIssueNumber)
		return rec, err
	})
}

func exportProjectAliases(ctx context.Context, d exportQuerier, enc *Encoder, opts ExportOptions) error {
	type record struct {
		ID            int64  `json:"id"`
		ProjectID     int64  `json:"project_id"`
		AliasIdentity string `json:"alias_identity"`
		AliasKind     string `json:"alias_kind"`
		CreatedAt     string `json:"created_at"`
	}
	query := `SELECT id, project_id, alias_identity, alias_kind,
	                 CAST(created_at AS TEXT)
	          FROM project_aliases`
	args := []any{}
	if opts.ProjectID > 0 {
		query += ` WHERE project_id = ?`
		args = append(args, opts.ProjectID)
	}
	query += ` ORDER BY id ASC`
	rows, err := d.QueryContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("export project_aliases: %w", err)
	}
	return scanRecords(rows, KindProjectAlias, enc, func(rows *sql.Rows) (record, error) {
		var rec record
		err := rows.Scan(&rec.ID, &rec.ProjectID, &rec.AliasIdentity, &rec.AliasKind,
			&rec.CreatedAt)
		return rec, err
	})
}

func exportIssueSyncBindings(ctx context.Context, d exportQuerier, enc *Encoder, opts ExportOptions) error {
	query := `SELECT id, project_id, provider, source_key, remote_id,
	                 display_name, config_json, enabled, interval_seconds,
	                 CAST(last_cursor_at AS TEXT),
	                 CAST(created_at AS TEXT), CAST(updated_at AS TEXT)
	          FROM issue_sync_bindings`
	args := []any{}
	if opts.ProjectID > 0 {
		query += ` WHERE project_id = ?`
		args = append(args, opts.ProjectID)
	}
	query += ` ORDER BY id ASC`
	rows, err := d.QueryContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("export issue_sync_bindings: %w", err)
	}
	return scanRecords(rows, KindIssueSyncBinding, enc, func(rows *sql.Rows) (db.IssueSyncBindingExport, error) {
		var rec db.IssueSyncBindingExport
		var enabled int
		var config string
		err := rows.Scan(&rec.ID, &rec.ProjectID, &rec.Provider, &rec.SourceKey,
			&rec.RemoteID, &rec.DisplayName, &config, &enabled,
			&rec.IntervalSeconds, &rec.LastCursorAt, &rec.CreatedAt, &rec.UpdatedAt)
		rec.Config = jsontext.Value(config)
		rec.Enabled = enabled == 1
		return rec, err
	})
}

func exportLegacyGitHubSyncBindings(ctx context.Context, d exportQuerier, enc *Encoder, opts ExportOptions) error {
	query := `SELECT id, project_id, source_key, host, owner, repo,
	                 repo_node_id, repo_id, enabled, interval_seconds,
	                 CAST(last_cursor_at AS TEXT),
	                 CAST(created_at AS TEXT), CAST(updated_at AS TEXT)
	          FROM github_sync_bindings`
	args := []any{}
	if opts.ProjectID > 0 {
		query += ` WHERE project_id = ?`
		args = append(args, opts.ProjectID)
	}
	query += ` ORDER BY id ASC`
	rows, err := d.QueryContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("export github_sync_bindings: %w", err)
	}
	return scanRecords(rows, KindIssueSyncBinding, enc, func(rows *sql.Rows) (db.IssueSyncBindingExport, error) {
		var rec db.IssueSyncBindingExport
		var host, owner, repo, repoNodeID string
		var repoID int64
		var enabled int
		err := rows.Scan(&rec.ID, &rec.ProjectID, &rec.SourceKey, &host,
			&owner, &repo, &repoNodeID, &repoID, &enabled,
			&rec.IntervalSeconds, &rec.LastCursorAt, &rec.CreatedAt, &rec.UpdatedAt)
		rec.Provider = "github"
		rec.RemoteID = repoNodeID
		rec.DisplayName = owner + "/" + repo
		rec.Config = mustMarshalGitHubSyncConfig(host, owner, repo, repoID)
		rec.Enabled = enabled == 1
		return rec, err
	})
}

func mustMarshalGitHubSyncConfig(host, owner, repo string, repoID int64) jsontext.Value {
	bs, err := json.Marshal(map[string]any{
		"host":    host,
		"owner":   owner,
		"repo":    repo,
		"repo_id": repoID,
	}, json.Deterministic(true))
	if err != nil {
		panic(err)
	}
	return bs
}

func exportIssueSyncStatus(ctx context.Context, d exportQuerier, enc *Encoder, opts ExportOptions) error {
	// The v18 schema replaced the pre-cutover counter columns with a
	// created/updated/unchanged breakdown. Detect the actual column shape
	// instead of trusting schema_version: a cutover source may carry the
	// legacy columns, so reading last_created blindly would fail.
	hasBreakdown, err := tableHasColumn(ctx, d, "issue_sync_status", "last_created")
	if err != nil {
		return err
	}
	if !hasBreakdown {
		return exportIssueSyncStatusV17(ctx, d, enc, opts)
	}
	return exportIssueSyncStatusFromTable(ctx, d, enc, opts, "issue_sync_status")
}

func exportLegacyGitHubSyncStatus(ctx context.Context, d exportQuerier, enc *Encoder, opts ExportOptions) error {
	hasBreakdown, err := tableHasColumn(ctx, d, "github_sync_status", "last_created")
	if err != nil {
		return err
	}
	if !hasBreakdown {
		return exportIssueSyncStatusFromTableV17(ctx, d, enc, opts, "github_sync_status")
	}
	return exportIssueSyncStatusFromTable(ctx, d, enc, opts, "github_sync_status")
}

func exportIssueSyncStatusFromTable(ctx context.Context, d exportQuerier, enc *Encoder, opts ExportOptions, table string) error {
	query := `SELECT binding_id, project_id,
	                 CAST(sync_started_at AS TEXT), CAST(last_attempt_at AS TEXT),
	                 CAST(last_success_at AS TEXT), CAST(last_error_at AS TEXT),
	                 last_error, last_created, last_updated, last_unchanged,
	                 last_comments
	            FROM ` + table
	args := []any{}
	if opts.ProjectID > 0 {
		query += ` WHERE project_id = ?`
		args = append(args, opts.ProjectID)
	}
	query += ` ORDER BY binding_id ASC`
	rows, err := d.QueryContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("export %s: %w", table, err)
	}
	return scanRecords(rows, KindIssueSyncStatus, enc, func(rows *sql.Rows) (db.IssueSyncStatusExport, error) {
		var rec db.IssueSyncStatusExport
		err := rows.Scan(&rec.BindingID, &rec.ProjectID, &rec.SyncStartedAt,
			&rec.LastAttemptAt, &rec.LastSuccessAt, &rec.LastErrorAt,
			&rec.LastError, &rec.LastCreated, &rec.LastUpdated,
			&rec.LastUnchanged, &rec.LastComments)
		return rec, err
	})
}

// exportIssueSyncStatusV17 reads the pre-v18 issue_sync_status shape, whose
// counters were last_issue_count / last_comment_count / last_import_event_count.
// The v18 schema replaced them with a created/updated/unchanged breakdown plus
// last_comments. Comment counts map directly; the single legacy issue count
// cannot be decomposed into created/updated/unchanged, and last_import_event_count
// has no successor, so those export as zero. These counters are last-run display
// telemetry that the next sync overwrites, so resetting them loses nothing durable.
func exportIssueSyncStatusV17(ctx context.Context, d exportQuerier, enc *Encoder, opts ExportOptions) error {
	return exportIssueSyncStatusFromTableV17(ctx, d, enc, opts, "issue_sync_status")
}

func exportIssueSyncStatusFromTableV17(ctx context.Context, d exportQuerier, enc *Encoder, opts ExportOptions, table string) error {
	query := `SELECT binding_id, project_id,
	                 CAST(sync_started_at AS TEXT), CAST(last_attempt_at AS TEXT),
	                 CAST(last_success_at AS TEXT), CAST(last_error_at AS TEXT),
	                 last_error, last_comment_count
	            FROM ` + table
	args := []any{}
	if opts.ProjectID > 0 {
		query += ` WHERE project_id = ?`
		args = append(args, opts.ProjectID)
	}
	query += ` ORDER BY binding_id ASC`
	rows, err := d.QueryContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("export %s: %w", table, err)
	}
	return scanRecords(rows, KindIssueSyncStatus, enc, func(rows *sql.Rows) (db.IssueSyncStatusExport, error) {
		var rec db.IssueSyncStatusExport
		err := rows.Scan(&rec.BindingID, &rec.ProjectID, &rec.SyncStartedAt,
			&rec.LastAttemptAt, &rec.LastSuccessAt, &rec.LastErrorAt,
			&rec.LastError, &rec.LastComments)
		return rec, err
	})
}

func exportRecurrences(ctx context.Context, d exportQuerier, enc *Encoder, opts ExportOptions) error {
	type record struct {
		ID                  int64          `json:"id"`
		UID                 string         `json:"uid"`
		ProjectID           int64          `json:"project_id"`
		RRule               string         `json:"rrule"`
		DTStart             string         `json:"dtstart"`
		Timezone            string         `json:"timezone"`
		TemplateTitle       string         `json:"template_title"`
		TemplateBody        string         `json:"template_body"`
		TemplateOwner       *string        `json:"template_owner,omitempty"`
		TemplatePriority    *int64         `json:"template_priority,omitzero"`
		TemplateLabels      jsontext.Value `json:"template_labels"`
		TemplateMetadata    jsontext.Value `json:"template_metadata"`
		NextOccurrenceKey   *string        `json:"next_occurrence_key,omitempty"`
		LastMaterializedUID *string        `json:"last_materialized_uid,omitempty"`
		Author              string         `json:"author"`
		Revision            int64          `json:"revision"`
		CreatedAt           string         `json:"created_at"`
		UpdatedAt           string         `json:"updated_at"`
		DeletedAt           *string        `json:"deleted_at,omitempty"`
	}
	query := `SELECT id, uid, project_id, rrule, dtstart, timezone,
	                 template_title, template_body, template_owner, template_priority,
	                 template_labels, template_metadata,
	                 next_occurrence_key, last_materialized_uid,
	                 author, revision,
	                 CAST(created_at AS TEXT), CAST(updated_at AS TEXT),
	                 CAST(deleted_at AS TEXT)
	          FROM recurrences`
	var where []string
	var args []any
	if opts.ProjectID > 0 {
		where = append(where, "project_id = ?")
		args = append(args, opts.ProjectID)
	}
	if !opts.IncludeDeleted {
		where = append(where, `(deleted_at IS NULL
		                        OR id IN (SELECT DISTINCT recurrence_id FROM issues
		                                   WHERE recurrence_id IS NOT NULL
		                                     AND deleted_at IS NULL))`)
	}
	if len(where) > 0 {
		query += " WHERE " + strings.Join(where, " AND ")
	}
	query += " ORDER BY id ASC"

	rows, err := d.QueryContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("export recurrences: %w", err)
	}
	return scanRecords(rows, KindRecurrence, enc, func(rows *sql.Rows) (record, error) {
		var rec record
		var labels, metadata string
		err := rows.Scan(&rec.ID, &rec.UID, &rec.ProjectID, &rec.RRule, &rec.DTStart,
			&rec.Timezone, &rec.TemplateTitle, &rec.TemplateBody,
			&rec.TemplateOwner, &rec.TemplatePriority,
			&labels, &metadata,
			&rec.NextOccurrenceKey, &rec.LastMaterializedUID,
			&rec.Author, &rec.Revision,
			&rec.CreatedAt, &rec.UpdatedAt, &rec.DeletedAt)
		if err != nil {
			return rec, err
		}
		if !jsontext.Value([]byte(labels)).IsValid() {
			return rec, fmt.Errorf("recurrence %d template_labels is invalid JSON", rec.ID)
		}
		if !jsontext.Value([]byte(metadata)).IsValid() {
			return rec, fmt.Errorf("recurrence %d template_metadata is invalid JSON", rec.ID)
		}
		rec.TemplateLabels = jsontext.Value(labels)
		rec.TemplateMetadata = jsontext.Value(metadata)
		return rec, nil
	})
}

func exportIssues(ctx context.Context, d exportQuerier, enc *Encoder, opts ExportOptions, sourceSchemaVersion int) error {
	if sourceSchemaVersion < 2 {
		return exportIssuesV1(ctx, d, enc, opts)
	}
	if sourceSchemaVersion < 6 {
		return exportIssuesV2(ctx, d, enc, opts)
	}
	if sourceSchemaVersion < 8 {
		return exportIssuesV6(ctx, d, enc, opts)
	}
	if sourceSchemaVersion < 10 {
		return exportIssuesV8(ctx, d, enc, opts)
	}
	type record struct {
		ID                  int64          `json:"id"`
		UID                 string         `json:"uid"`
		ProjectID           int64          `json:"project_id"`
		ShortID             string         `json:"short_id"`
		Title               string         `json:"title"`
		Body                string         `json:"body"`
		Status              string         `json:"status"`
		ClosedReason        *string        `json:"closed_reason"`
		Owner               *string        `json:"owner"`
		AssignmentExpiresOn *string        `json:"assignment_expires_on,omitempty"`
		Priority            *int64         `json:"priority,omitzero"`
		Author              string         `json:"author"`
		CreatedAt           string         `json:"created_at"`
		UpdatedAt           string         `json:"updated_at"`
		ClosedAt            *string        `json:"closed_at"`
		DeletedAt           *string        `json:"deleted_at"`
		Metadata            jsontext.Value `json:"metadata"`
		Revision            int64          `json:"revision"`
		ContentRevision     int64          `json:"content_revision"`
		RecurrenceID        *int64         `json:"recurrence_id,omitzero"`
		RecurrenceUID       *string        `json:"recurrence_uid,omitempty"`
		OccurrenceKey       *string        `json:"occurrence_key,omitempty"`
	}
	assignmentExpiryExpr := `NULL`
	if sourceSchemaVersion >= 29 {
		assignmentExpiryExpr = `CAST(i.assignment_expires_on AS TEXT)`
	}
	contentRevisionExpr := `0`
	hasContentRevision, err := tableHasColumn(ctx, d, "issues", "content_revision")
	if err != nil {
		return err
	}
	if hasContentRevision {
		contentRevisionExpr = `i.content_revision`
	}
	query := `SELECT i.id, i.uid, i.project_id, i.short_id, i.title, i.body,
	                 i.status, i.closed_reason, i.owner, ` + assignmentExpiryExpr + `, i.priority, i.author,
	                 CAST(i.created_at AS TEXT), CAST(i.updated_at AS TEXT),
	                 CAST(i.closed_at AS TEXT), CAST(i.deleted_at AS TEXT),
	                 i.metadata, i.revision, ` + contentRevisionExpr + `,
	                 i.recurrence_id, r.uid, i.occurrence_key
	          FROM issues i
	          LEFT JOIN recurrences r ON r.id = i.recurrence_id`
	where, args := issueExportWhere("i", opts)
	query += where + ` ORDER BY i.id ASC`
	rows, err := d.QueryContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("export issues: %w", err)
	}
	return scanRecords(rows, KindIssue, enc, func(rows *sql.Rows) (record, error) {
		var rec record
		var metadata string
		err := rows.Scan(&rec.ID, &rec.UID, &rec.ProjectID, &rec.ShortID, &rec.Title, &rec.Body,
			&rec.Status, &rec.ClosedReason, &rec.Owner, &rec.AssignmentExpiresOn, &rec.Priority, &rec.Author, &rec.CreatedAt,
			&rec.UpdatedAt, &rec.ClosedAt, &rec.DeletedAt, &metadata, &rec.Revision,
			&rec.ContentRevision,
			&rec.RecurrenceID, &rec.RecurrenceUID, &rec.OccurrenceKey)
		if err != nil {
			return rec, err
		}
		if !jsontext.Value([]byte(metadata)).IsValid() {
			return rec, fmt.Errorf("issue %d metadata is invalid JSON", rec.ID)
		}
		rec.Metadata = jsontext.Value(metadata)
		opts.countAttachments(rec.Metadata)
		return rec, nil
	})
}

// exportIssuesV8 emits the schema_version 8..9 issue projection. Both
// versions predate the v10 additions: issues.metadata, issues.revision,
// issues.recurrence_id, and issues.occurrence_key — none of these columns
// exist on a real v8/v9 source DB. The import path defaults Metadata to
// {} and Revision to 1 when those fields are absent from a record, so
// omitting them here lets v9 rows replay cleanly into the v10 schema.
func exportIssuesV8(ctx context.Context, d exportQuerier, enc *Encoder, opts ExportOptions) error {
	type record struct {
		ID           int64   `json:"id"`
		UID          string  `json:"uid"`
		ProjectID    int64   `json:"project_id"`
		ShortID      string  `json:"short_id"`
		Title        string  `json:"title"`
		Body         string  `json:"body"`
		Status       string  `json:"status"`
		ClosedReason *string `json:"closed_reason"`
		Owner        *string `json:"owner"`
		Priority     *int64  `json:"priority,omitempty"`
		Author       string  `json:"author"`
		CreatedAt    string  `json:"created_at"`
		UpdatedAt    string  `json:"updated_at"`
		ClosedAt     *string `json:"closed_at"`
		DeletedAt    *string `json:"deleted_at"`
	}
	query := `SELECT id, uid, project_id, short_id, title, body, status, closed_reason, owner, priority, author,
	                 CAST(created_at AS TEXT), CAST(updated_at AS TEXT),
	                 CAST(closed_at AS TEXT), CAST(deleted_at AS TEXT)
	          FROM issues`
	where, args := issueExportWhere("issues", opts)
	query += where + ` ORDER BY id ASC`
	rows, err := d.QueryContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("export issues: %w", err)
	}
	return scanRecords(rows, KindIssue, enc, func(rows *sql.Rows) (record, error) {
		var rec record
		err := rows.Scan(&rec.ID, &rec.UID, &rec.ProjectID, &rec.ShortID, &rec.Title, &rec.Body,
			&rec.Status, &rec.ClosedReason, &rec.Owner, &rec.Priority, &rec.Author, &rec.CreatedAt,
			&rec.UpdatedAt, &rec.ClosedAt, &rec.DeletedAt)
		return rec, err
	})
}

// exportIssuesV6 emits the schema_version 6..7 issue projection (with priority
// and the now-dropped number column). Cutover from a pre-short_id source DB
// lands here; targets at v8+ derive short_ids during replay (Task 9).
func exportIssuesV6(ctx context.Context, d exportQuerier, enc *Encoder, opts ExportOptions) error {
	type record struct {
		ID           int64   `json:"id"`
		UID          string  `json:"uid"`
		ProjectID    int64   `json:"project_id"`
		Number       int64   `json:"number"`
		Title        string  `json:"title"`
		Body         string  `json:"body"`
		Status       string  `json:"status"`
		ClosedReason *string `json:"closed_reason"`
		Owner        *string `json:"owner"`
		Priority     *int64  `json:"priority,omitempty"`
		Author       string  `json:"author"`
		CreatedAt    string  `json:"created_at"`
		UpdatedAt    string  `json:"updated_at"`
		ClosedAt     *string `json:"closed_at"`
		DeletedAt    *string `json:"deleted_at"`
	}
	query := `SELECT id, uid, project_id, number, title, body, status, closed_reason, owner, priority, author,
	                 CAST(created_at AS TEXT), CAST(updated_at AS TEXT),
	                 CAST(closed_at AS TEXT), CAST(deleted_at AS TEXT)
	          FROM issues`
	where, args := issueExportWhere("issues", opts)
	query += where + ` ORDER BY id ASC`
	rows, err := d.QueryContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("export issues: %w", err)
	}
	return scanRecords(rows, KindIssue, enc, func(rows *sql.Rows) (record, error) {
		var rec record
		err := rows.Scan(&rec.ID, &rec.UID, &rec.ProjectID, &rec.Number, &rec.Title, &rec.Body,
			&rec.Status, &rec.ClosedReason, &rec.Owner, &rec.Priority, &rec.Author, &rec.CreatedAt,
			&rec.UpdatedAt, &rec.ClosedAt, &rec.DeletedAt)
		return rec, err
	})
}

// exportIssuesV2 emits the schema_version 2..5 issue projection (no priority
// column). Cutover from a pre-priority source DB lands here; targets at v6+
// silently default priority to NULL on import.
func exportIssuesV2(ctx context.Context, d exportQuerier, enc *Encoder, opts ExportOptions) error {
	type record struct {
		ID           int64   `json:"id"`
		UID          string  `json:"uid"`
		ProjectID    int64   `json:"project_id"`
		Number       int64   `json:"number"`
		Title        string  `json:"title"`
		Body         string  `json:"body"`
		Status       string  `json:"status"`
		ClosedReason *string `json:"closed_reason"`
		Owner        *string `json:"owner"`
		Author       string  `json:"author"`
		CreatedAt    string  `json:"created_at"`
		UpdatedAt    string  `json:"updated_at"`
		ClosedAt     *string `json:"closed_at"`
		DeletedAt    *string `json:"deleted_at"`
	}
	query := `SELECT id, uid, project_id, number, title, body, status, closed_reason, owner, author,
	                 CAST(created_at AS TEXT), CAST(updated_at AS TEXT),
	                 CAST(closed_at AS TEXT), CAST(deleted_at AS TEXT)
	          FROM issues`
	where, args := issueExportWhere("issues", opts)
	query += where + ` ORDER BY id ASC`
	rows, err := d.QueryContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("export issues: %w", err)
	}
	return scanRecords(rows, KindIssue, enc, func(rows *sql.Rows) (record, error) {
		var rec record
		err := rows.Scan(&rec.ID, &rec.UID, &rec.ProjectID, &rec.Number, &rec.Title, &rec.Body,
			&rec.Status, &rec.ClosedReason, &rec.Owner, &rec.Author, &rec.CreatedAt,
			&rec.UpdatedAt, &rec.ClosedAt, &rec.DeletedAt)
		return rec, err
	})
}

func exportIssuesV1(ctx context.Context, d exportQuerier, enc *Encoder, opts ExportOptions) error {
	type record struct {
		ID           int64   `json:"id"`
		ProjectID    int64   `json:"project_id"`
		Number       int64   `json:"number"`
		Title        string  `json:"title"`
		Body         string  `json:"body"`
		Status       string  `json:"status"`
		ClosedReason *string `json:"closed_reason"`
		Owner        *string `json:"owner"`
		Author       string  `json:"author"`
		CreatedAt    string  `json:"created_at"`
		UpdatedAt    string  `json:"updated_at"`
		ClosedAt     *string `json:"closed_at"`
		DeletedAt    *string `json:"deleted_at"`
	}
	query := `SELECT id, project_id, number, title, body, status, closed_reason, owner, author,
	                 CAST(created_at AS TEXT), CAST(updated_at AS TEXT),
	                 CAST(closed_at AS TEXT), CAST(deleted_at AS TEXT)
	          FROM issues`
	where, args := issueExportWhere("issues", opts)
	query += where + ` ORDER BY id ASC`
	rows, err := d.QueryContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("export issues: %w", err)
	}
	return scanRecords(rows, KindIssue, enc, func(rows *sql.Rows) (record, error) {
		var rec record
		err := rows.Scan(&rec.ID, &rec.ProjectID, &rec.Number, &rec.Title, &rec.Body,
			&rec.Status, &rec.ClosedReason, &rec.Owner, &rec.Author, &rec.CreatedAt,
			&rec.UpdatedAt, &rec.ClosedAt, &rec.DeletedAt)
		return rec, err
	})
}

func exportComments(ctx context.Context, d exportQuerier, enc *Encoder, opts ExportOptions, sourceSchemaVersion int) error {
	if sourceSchemaVersion < 12 {
		return exportCommentsV10(ctx, d, enc, opts)
	}
	type record struct {
		ID         int64   `json:"id"`
		UID        string  `json:"uid"`
		IssueID    int64   `json:"issue_id"`
		Author     string  `json:"author"`
		Body       string  `json:"body"`
		CreatedAt  string  `json:"created_at"`
		Teammate   *string `json:"teammate,omitempty"`
		ReplyToUID *string `json:"reply_to_uid,omitempty"`
		ReplyKind  *string `json:"reply_kind,omitempty"`
		EditedAt   *string `json:"edited_at,omitempty"`
	}
	teammateColumn := "NULL"
	if sourceSchemaVersion >= 27 {
		teammateColumn = "comments.teammate"
	}
	replyColumns := "NULL, NULL, NULL"
	if sourceSchemaVersion >= 32 {
		replyColumns = "comments.reply_to_uid, comments.reply_kind, CAST(comments.edited_at AS TEXT)"
	}
	query := `SELECT comments.id, comments.uid, comments.issue_id, comments.author, comments.body, CAST(comments.created_at AS TEXT), ` + teammateColumn + ", " + replyColumns + `
	          FROM comments
	          JOIN issues ON issues.id = comments.issue_id`
	where, args := issueExportWhere("issues", opts)
	query += where + ` ORDER BY comments.id ASC`
	rows, err := d.QueryContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("export comments: %w", err)
	}
	return scanRecords(rows, KindComment, enc, func(rows *sql.Rows) (record, error) {
		var rec record
		err := rows.Scan(&rec.ID, &rec.UID, &rec.IssueID, &rec.Author, &rec.Body, &rec.CreatedAt, &rec.Teammate, &rec.ReplyToUID, &rec.ReplyKind, &rec.EditedAt)
		return rec, err
	})
}

func exportCommentsV10(ctx context.Context, d exportQuerier, enc *Encoder, opts ExportOptions) error {
	type record struct {
		ID        int64   `json:"id"`
		IssueID   int64   `json:"issue_id"`
		Author    string  `json:"author"`
		Body      string  `json:"body"`
		CreatedAt string  `json:"created_at"`
		Teammate  *string `json:"teammate,omitempty"`
	}
	query := `SELECT comments.id, comments.issue_id, comments.author, comments.body, CAST(comments.created_at AS TEXT), NULL
	          FROM comments
	          JOIN issues ON issues.id = comments.issue_id`
	where, args := issueExportWhere("issues", opts)
	query += where + ` ORDER BY comments.id ASC`
	rows, err := d.QueryContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("export comments: %w", err)
	}
	return scanRecords(rows, KindComment, enc, func(rows *sql.Rows) (record, error) {
		var rec record
		err := rows.Scan(&rec.ID, &rec.IssueID, &rec.Author, &rec.Body, &rec.CreatedAt, &rec.Teammate)
		return rec, err
	})
}

func exportIssueLabels(ctx context.Context, d exportQuerier, enc *Encoder, opts ExportOptions) error {
	type record struct {
		IssueID   int64  `json:"issue_id"`
		Label     string `json:"label"`
		Author    string `json:"author"`
		CreatedAt string `json:"created_at"`
	}
	query := `SELECT issue_labels.issue_id, issue_labels.label, issue_labels.author, CAST(issue_labels.created_at AS TEXT)
	          FROM issue_labels
	          JOIN issues ON issues.id = issue_labels.issue_id`
	where, args := issueExportWhere("issues", opts)
	query += where + ` ORDER BY issue_labels.issue_id ASC, issue_labels.label ASC`
	rows, err := d.QueryContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("export issue_labels: %w", err)
	}
	return scanRecords(rows, KindIssueLabel, enc, func(rows *sql.Rows) (record, error) {
		var rec record
		err := rows.Scan(&rec.IssueID, &rec.Label, &rec.Author, &rec.CreatedAt)
		return rec, err
	})
}

func exportLinks(ctx context.Context, d exportQuerier, enc *Encoder, opts ExportOptions, sourceSchemaVersion int) error {
	if sourceSchemaVersion < 2 {
		return exportLinksV1(ctx, d, enc, opts)
	}
	type record struct {
		ID           int64  `json:"id"`
		FromIssueID  int64  `json:"from_issue_id"`
		FromIssueUID string `json:"from_issue_uid"`
		ToIssueID    int64  `json:"to_issue_id"`
		ToIssueUID   string `json:"to_issue_uid"`
		Type         string `json:"type"`
		Author       string `json:"author"`
		CreatedAt    string `json:"created_at"`
	}
	query := `SELECT links.id, links.from_issue_id, links.from_issue_uid,
	                 links.to_issue_id, links.to_issue_uid,
	                 links.type, links.author, CAST(links.created_at AS TEXT)
	          FROM links
	          JOIN issues AS from_issues ON from_issues.id = links.from_issue_id
	          JOIN issues AS to_issues ON to_issues.id = links.to_issue_id`
	where, args := linkExportWhere(opts)
	query += where + ` ORDER BY links.id ASC`
	rows, err := d.QueryContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("export links: %w", err)
	}
	return scanRecords(rows, KindLink, enc, func(rows *sql.Rows) (record, error) {
		var rec record
		err := rows.Scan(&rec.ID, &rec.FromIssueID, &rec.FromIssueUID,
			&rec.ToIssueID, &rec.ToIssueUID, &rec.Type, &rec.Author, &rec.CreatedAt)
		return rec, err
	})
}

func exportLinksV1(ctx context.Context, d exportQuerier, enc *Encoder, opts ExportOptions) error {
	type record struct {
		ID          int64  `json:"id"`
		FromIssueID int64  `json:"from_issue_id"`
		ToIssueID   int64  `json:"to_issue_id"`
		Type        string `json:"type"`
		Author      string `json:"author"`
		CreatedAt   string `json:"created_at"`
	}
	query := `SELECT links.id, links.from_issue_id, links.to_issue_id,
	                 links.type, links.author, CAST(links.created_at AS TEXT)
	          FROM links
	          JOIN issues AS from_issues ON from_issues.id = links.from_issue_id
	          JOIN issues AS to_issues ON to_issues.id = links.to_issue_id`
	where, args := linkExportWhere(opts)
	query += where + ` ORDER BY links.id ASC`
	rows, err := d.QueryContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("export links: %w", err)
	}
	return scanRecords(rows, KindLink, enc, func(rows *sql.Rows) (record, error) {
		var rec record
		err := rows.Scan(&rec.ID, &rec.FromIssueID, &rec.ToIssueID,
			&rec.Type, &rec.Author, &rec.CreatedAt)
		return rec, err
	})
}

func exportImportMappings(ctx context.Context, d exportQuerier, enc *Encoder, opts ExportOptions, sourceSchemaVersion int) error {
	statusColumns := "NULL,NULL,NULL,NULL"
	if sourceSchemaVersion >= 30 {
		statusColumns = "observed_status,CAST(observed_status_at AS TEXT),pending_event_uid,remote_locator"
	}
	if sourceSchemaVersion >= 66 {
		statusColumns += ",source_snapshot"
	} else {
		statusColumns += ",NULL"
	}

	query := `SELECT id, source, external_id, object_type, project_id, issue_id, comment_id, link_id, label,
	                 CAST(source_updated_at AS TEXT), CAST(imported_at AS TEXT), ` + statusColumns + `
	          FROM import_mappings`
	clauses := []string{}
	args := []any{}
	if opts.ProjectID > 0 {
		clauses = append(clauses, `project_id = ?`)
		args = append(args, opts.ProjectID)
	}
	if !opts.IncludeDeleted {
		clauses = append(clauses,
			`(object_type NOT IN ('issue', 'comment', 'label') OR EXISTS (SELECT 1 FROM issues WHERE issues.id = import_mappings.issue_id AND issues.deleted_at IS NULL))`,
			`(object_type != 'link' OR EXISTS (
				SELECT 1
				FROM links
				JOIN issues AS from_issues ON from_issues.id = links.from_issue_id
				JOIN issues AS to_issues ON to_issues.id = links.to_issue_id
				WHERE links.id = import_mappings.link_id
				  AND from_issues.deleted_at IS NULL
				  AND to_issues.deleted_at IS NULL
			))`,
		)
	}
	query += whereClause(clauses) + ` ORDER BY id ASC`
	rows, err := d.QueryContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("export import_mappings: %w", err)
	}
	return scanRecords(rows, KindImportMapping, enc, func(rows *sql.Rows) (db.ImportMappingExport, error) {
		var rec db.ImportMappingExport
		err := rows.Scan(&rec.ID, &rec.Source, &rec.ExternalID, &rec.ObjectType, &rec.ProjectID,
			&rec.IssueID, &rec.CommentID, &rec.LinkID, &rec.Label, &rec.SourceUpdatedAt, &rec.ImportedAt,
			&rec.ObservedStatus, &rec.ObservedStatusAt, &rec.PendingEventUID, &rec.RemoteLocator, &rec.SourceSnapshot)
		if err != nil {
			return rec, err
		}
		return db.NormalizeIssueStatusExport(rec)
	})
}

func exportExternalFieldMappings(ctx context.Context, d exportQuerier, enc *Encoder, opts ExportOptions) error {
	query := `SELECT m.connector_instance, m.kata_field, m.external_field_id,
	                 m.external_field_name, m.accepted_kinds_json, m.nullable,
	                 m.writable, m.schema_revision, m.active,
	                 m.created_at, m.updated_at
	          FROM external_field_mappings m`
	var args []any
	if opts.ProjectID > 0 {
		query += ` WHERE (m.active = 1 AND EXISTS (
			SELECT 1 FROM external_root_bindings b
			JOIN issues i ON i.id = b.issue_id
			WHERE b.connector_instance = m.connector_instance AND b.project_id = ?`
		args = append(args, opts.ProjectID)
		if !opts.IncludeDeleted {
			query += ` AND i.deleted_at IS NULL`
		}
		query += `)) OR EXISTS (
			SELECT 1 FROM external_field_states s
			JOIN external_root_bindings b ON b.id = s.binding_id
			JOIN issues i ON i.id = b.issue_id
			WHERE s.mapping_id = m.id AND b.project_id = ?`
		args = append(args, opts.ProjectID)
		if !opts.IncludeDeleted {
			query += ` AND i.deleted_at IS NULL`
		}
		query += `)`
	}
	query += ` ORDER BY m.id ASC`
	rows, err := d.QueryContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("export external_field_mappings: %w", err)
	}
	return scanRecords(rows, KindExternalFieldMapping, enc, func(rows *sql.Rows) (db.ExternalFieldMappingExport, error) {
		var rec db.ExternalFieldMappingExport
		var accepted string
		var nullable, writable, active int
		if err := rows.Scan(&rec.ConnectorInstance, &rec.KataField, &rec.ExternalFieldID,
			&rec.ExternalFieldName, &accepted, &nullable, &writable,
			&rec.SchemaRevision, &active, &rec.CreatedAt, &rec.UpdatedAt); err != nil {
			return db.ExternalFieldMappingExport{}, err
		}
		if err := json.Unmarshal([]byte(accepted), &rec.AcceptedKinds); err != nil {
			return db.ExternalFieldMappingExport{}, fmt.Errorf("decode external field accepted kinds: %w", err)
		}
		rec.Nullable, rec.Writable, rec.Active = nullable != 0, writable != 0, active != 0
		return rec, nil
	})
}

func exportExternalRootBindings(ctx context.Context, d exportQuerier, enc *Encoder, opts ExportOptions) error {
	query := `SELECT b.uid, p.uid, i.uid, rm.source, rm.external_id,
	                 b.connector_instance, b.external_root_key, b.external_account_key,
	                 b.active, b.enabled, b.receive_comments, b.publish_comments,
	                 b.complete_external, b.paused_reason, b.last_external_state,
	                 b.last_external_revision, b.receive_comments_after,
	                 b.publish_comments_after, b.pending_comment_uid,
	                 b.pending_comment_started_at, b.last_attempt_at, b.last_success_at,
	                 b.last_error_at, b.last_error, b.consecutive_failures,
	                 b.next_attempt_at, b.created_at, b.updated_at, b.unbound_at
	          FROM external_root_bindings b
	          JOIN projects p ON p.id = b.project_id
	          JOIN issues i ON i.id = b.issue_id
	          JOIN import_mappings rm ON rm.id = b.root_mapping_id`
	var clauses []string
	var args []any
	if opts.ProjectID > 0 {
		clauses = append(clauses, `b.project_id = ?`)
		args = append(args, opts.ProjectID)
	}
	if !opts.IncludeDeleted {
		clauses = append(clauses, `i.deleted_at IS NULL`)
	}
	query += whereClause(clauses) + ` ORDER BY b.id ASC`
	rows, err := d.QueryContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("export external_root_bindings: %w", err)
	}
	return scanRecords(rows, KindExternalRootBinding, enc, func(rows *sql.Rows) (db.ExternalRootBindingExport, error) {
		var rec db.ExternalRootBindingExport
		var active, enabled, receive, publish, complete int
		err := rows.Scan(&rec.UID, &rec.ProjectUID, &rec.IssueUID,
			&rec.RootMappingSource, &rec.RootMappingExternalID,
			&rec.ConnectorInstance, &rec.ExternalRootKey, &rec.ExternalAccountKey,
			&active, &enabled, &receive, &publish, &complete, &rec.PausedReason,
			&rec.LastExternalState, &rec.LastExternalRevision,
			&rec.ReceiveCommentsAfter, &rec.PublishCommentsAfter,
			&rec.PendingCommentUID, &rec.PendingCommentStartedAt,
			&rec.LastAttemptAt, &rec.LastSuccessAt, &rec.LastErrorAt, &rec.LastError,
			&rec.ConsecutiveFailures, &rec.NextAttemptAt, &rec.CreatedAt,
			&rec.UpdatedAt, &rec.UnboundAt)
		if err != nil {
			return db.ExternalRootBindingExport{}, err
		}
		rec.Active, rec.Enabled = active != 0, enabled != 0
		rec.ReceiveComments, rec.PublishComments = receive != 0, publish != 0
		rec.CompleteExternal = complete != 0
		return rec, nil
	})
}

func exportExternalFieldStates(ctx context.Context, d exportQuerier, enc *Encoder, opts ExportOptions) error {
	query := `SELECT b.uid, m.connector_instance, m.kata_field,
	                 m.external_field_id, m.schema_revision, m.created_at,
	                 s.baseline_json, s.conflict_kata, s.conflict_external,
	                 s.conflicted, s.conflict_at, s.updated_at
	          FROM external_field_states s
	          JOIN external_root_bindings b ON b.id = s.binding_id
	          JOIN external_field_mappings m ON m.id = s.mapping_id
	          JOIN issues i ON i.id = b.issue_id`
	var clauses []string
	var args []any
	if opts.ProjectID > 0 {
		clauses = append(clauses, `b.project_id = ?`)
		args = append(args, opts.ProjectID)
	}
	if !opts.IncludeDeleted {
		clauses = append(clauses, `i.deleted_at IS NULL`)
	}
	query += whereClause(clauses) + ` ORDER BY b.id ASC, m.id ASC`
	rows, err := d.QueryContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("export external_field_states: %w", err)
	}
	return scanRecords(rows, KindExternalFieldState, enc, func(rows *sql.Rows) (db.ExternalFieldStateExport, error) {
		var rec db.ExternalFieldStateExport
		var baseline, conflictKata, conflictExternal sql.NullString
		var conflicted int
		if err := rows.Scan(&rec.BindingUID, &rec.MappingConnectorInstance,
			&rec.MappingKataField, &rec.MappingExternalFieldID,
			&rec.MappingSchemaRevision, &rec.MappingCreatedAt,
			&baseline, &conflictKata, &conflictExternal, &conflicted,
			&rec.ConflictAt, &rec.UpdatedAt); err != nil {
			return db.ExternalFieldStateExport{}, err
		}
		if baseline.Valid {
			rec.Baseline = jsontext.Value(baseline.String)
		}
		if conflictKata.Valid {
			rec.ConflictKata = jsontext.Value(conflictKata.String)
		}
		if conflictExternal.Valid {
			rec.ConflictExternal = jsontext.Value(conflictExternal.String)
		}
		rec.Conflicted = conflicted != 0
		return rec, nil
	})
}

func exportFederationBindings(
	ctx context.Context,
	d exportQuerier,
	enc *Encoder,
	opts ExportOptions,
	sourceSchemaVersion int,
) error {
	type record struct {
		RelayConfig          *db.RelayBindingConfig `json:"relay_config,omitempty"`
		ProjectID            int64                  `json:"project_id"`
		Role                 string                 `json:"role"`
		HubURL               string                 `json:"hub_url"`
		HubProjectID         int64                  `json:"hub_project_id"`
		HubProjectUID        string                 `json:"hub_project_uid"`
		ReplayHorizonEventID int64                  `json:"replay_horizon_event_id"`
		PullCursorEventID    int64                  `json:"pull_cursor_event_id"`
		PushEnabled          bool                   `json:"push_enabled"`
		PushCursorEventID    int64                  `json:"push_cursor_event_id"`
		Actor                string                 `json:"bound_actor,omitempty"`
		AllowInsecure        bool                   `json:"allow_insecure,omitzero"`
		Enabled              bool                   `json:"enabled"`
		CreatedAt            string                 `json:"created_at"`
		UpdatedAt            string                 `json:"updated_at"`
		LastSyncAt           *string                `json:"last_sync_at,omitempty"`
	}
	actorSelect := `''`
	if sourceSchemaVersion >= 13 {
		actorSelect = `bound_actor`
	}
	allowInsecureSelect := `0`
	if sourceSchemaVersion >= 15 {
		allowInsecureSelect = `allow_insecure`
	}
	relayConfigSelect := `NULL`
	if sourceSchemaVersion >= 33 && opts.ProjectID <= 0 {
		relayConfigSelect = `relay_config`
	}
	query := `SELECT project_id, role, hub_url, hub_project_id, hub_project_uid,
	                 replay_horizon_event_id, pull_cursor_event_id, push_enabled,
	                 push_cursor_event_id, ` + actorSelect + `, ` + allowInsecureSelect + `, enabled,
	                 CAST(created_at AS TEXT), CAST(updated_at AS TEXT),
	                 CAST(last_sync_at AS TEXT), ` + relayConfigSelect + `
	          FROM federation_bindings`
	args := []any{}
	if opts.ProjectID > 0 {
		query += ` WHERE project_id = ?`
		args = append(args, opts.ProjectID)
	}
	query += ` ORDER BY project_id ASC`
	rows, err := d.QueryContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("export federation_bindings: %w", err)
	}
	return scanRecords(rows, KindFederationBinding, enc, func(rows *sql.Rows) (record, error) {
		var rec record
		var relayConfig *string
		var enabled, pushEnabled, allowInsecure int
		err := rows.Scan(&rec.ProjectID, &rec.Role, &rec.HubURL, &rec.HubProjectID,
			&rec.HubProjectUID, &rec.ReplayHorizonEventID, &rec.PullCursorEventID,
			&pushEnabled, &rec.PushCursorEventID, &rec.Actor, &allowInsecure, &enabled,
			&rec.CreatedAt, &rec.UpdatedAt, &rec.LastSyncAt, &relayConfig)
		if err != nil {
			return rec, err
		}
		rec.RelayConfig, err = db.DecodeRelayBindingConfig(relayConfig)
		rec.PushEnabled = pushEnabled == 1
		rec.AllowInsecure = allowInsecure == 1
		rec.Enabled = enabled == 1
		return rec, err
	})
}

func exportFederationSyncStatus(ctx context.Context, d exportQuerier, enc *Encoder, opts ExportOptions) error {
	type record struct {
		ProjectID         int64   `json:"project_id"`
		LastPullStartedAt *string `json:"last_pull_started_at,omitempty"`
		LastPullSuccessAt *string `json:"last_pull_success_at,omitempty"`
		LastPushStartedAt *string `json:"last_push_started_at,omitempty"`
		LastPushSuccessAt *string `json:"last_push_success_at,omitempty"`
		LastErrorAt       *string `json:"last_error_at,omitempty"`
		LastError         *string `json:"last_error,omitempty"`
		LastResetAt       *string `json:"last_reset_at,omitempty"`
	}
	query := `SELECT project_id,
	                 CAST(last_pull_started_at AS TEXT), CAST(last_pull_success_at AS TEXT),
	                 CAST(last_push_started_at AS TEXT), CAST(last_push_success_at AS TEXT),
	                 CAST(last_error_at AS TEXT), last_error, CAST(last_reset_at AS TEXT)
	            FROM federation_sync_status`
	args := []any{}
	if opts.ProjectID > 0 {
		query += ` WHERE project_id = ?`
		args = append(args, opts.ProjectID)
	}
	query += ` ORDER BY project_id ASC`
	rows, err := d.QueryContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("export federation_sync_status: %w", err)
	}
	return scanRecords(rows, KindFederationSyncStatus, enc, func(rows *sql.Rows) (record, error) {
		var rec record
		err := rows.Scan(&rec.ProjectID, &rec.LastPullStartedAt, &rec.LastPullSuccessAt,
			&rec.LastPushStartedAt, &rec.LastPushSuccessAt, &rec.LastErrorAt,
			&rec.LastError, &rec.LastResetAt)
		return rec, err
	})
}

func exportFederationQuarantine(ctx context.Context, d exportQuerier, enc *Encoder, opts ExportOptions) error {
	type record struct {
		ID           int64          `json:"id"`
		ProjectID    int64          `json:"project_id"`
		Direction    string         `json:"direction"`
		FirstEventID int64          `json:"first_event_id"`
		LastEventID  int64          `json:"last_event_id"`
		EventUIDs    jsontext.Value `json:"event_uids"`
		Error        string         `json:"error"`
		CreatedAt    string         `json:"created_at"`
		SkippedAt    *string        `json:"skipped_at,omitempty"`
		SkippedBy    *string        `json:"skipped_by,omitempty"`
		SkipReason   *string        `json:"skip_reason,omitempty"`
	}
	query := `SELECT id, project_id, direction, first_event_id, last_event_id,
	                 event_uids, error, CAST(created_at AS TEXT),
	                 CAST(skipped_at AS TEXT), skipped_by, skip_reason
	            FROM federation_quarantine`
	args := []any{}
	if opts.ProjectID > 0 {
		query += ` WHERE project_id = ?`
		args = append(args, opts.ProjectID)
	}
	query += ` ORDER BY id ASC`
	rows, err := d.QueryContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("export federation_quarantine: %w", err)
	}
	return scanRecords(rows, KindFederationQuarantine, enc, func(rows *sql.Rows) (record, error) {
		var rec record
		var eventUIDs string
		err := rows.Scan(&rec.ID, &rec.ProjectID, &rec.Direction, &rec.FirstEventID,
			&rec.LastEventID, &eventUIDs, &rec.Error, &rec.CreatedAt,
			&rec.SkippedAt, &rec.SkippedBy, &rec.SkipReason)
		if err != nil {
			return rec, err
		}
		if !jsontext.Value([]byte(eventUIDs)).IsValid() {
			return rec, fmt.Errorf("federation quarantine %d event_uids is invalid JSON", rec.ID)
		}
		rec.EventUIDs = jsontext.Value(eventUIDs)
		return rec, nil
	})
}

func exportFederationEnrollments(
	ctx context.Context,
	d exportQuerier,
	enc *Encoder,
	opts ExportOptions,
	sourceSchemaVersion int,
) error {
	type record struct {
		RelayBindingUID      *string `json:"relay_binding_uid,omitempty"`
		RelayProtocolVersion int     `json:"relay_protocol_version,omitzero"`
		ParentTokenID        *int64  `json:"parent_token_id,omitempty"`
		RelayResetEpoch      int64   `json:"relay_reset_epoch,omitzero"`
		RelayServeDownstream bool    `json:"relay_serve_downstream,omitzero"`

		ID                                int64   `json:"id"`
		TokenHash                         string  `json:"token_hash"`
		SpokeInstanceUID                  string  `json:"spoke_instance_uid"`
		ProjectID                         *int64  `json:"project_id,omitempty"`
		Capabilities                      string  `json:"capabilities"`
		Actor                             string  `json:"bound_actor,omitempty"`
		AllowAdoptionSnapshotAuthors      bool    `json:"allow_adoption_snapshot_authors,omitzero"`
		AdoptionBaselineOpen              bool    `json:"adoption_baseline_open,omitzero"`
		AdoptionBaselineNextSourceEventID int64   `json:"adoption_baseline_next_source_event_id,omitzero"`
		AdoptionBaselineEndSourceEventID  int64   `json:"adoption_baseline_end_source_event_id,omitzero"`
		CreatedAt                         string  `json:"created_at"`
		UpdatedAt                         string  `json:"updated_at"`
		RevokedAt                         *string `json:"revoked_at,omitempty"`
	}
	actorSelect := `''`
	if sourceSchemaVersion >= 13 {
		actorSelect = `bound_actor`
	}
	allowAdoptionSnapshotAuthorsSelect := `0`
	if sourceSchemaVersion >= 14 {
		allowAdoptionSnapshotAuthorsSelect = `allow_adoption_snapshot_authors`
	}
	adoptionBaselineOpenSelect := `0`
	adoptionBaselineNextSourceEventIDSelect := `0`
	adoptionBaselineEndSourceEventIDSelect := `0`
	if sourceSchemaVersion >= 22 {
		adoptionBaselineOpenSelect = `adoption_baseline_open`
		adoptionBaselineNextSourceEventIDSelect = `adoption_baseline_next_source_event_id`
		adoptionBaselineEndSourceEventIDSelect = `adoption_baseline_end_source_event_id`
	}
	relaySelect := `NULL,0,NULL,1,0`
	if sourceSchemaVersion >= 33 {
		relaySelect = `relay_binding_uid,relay_protocol_version,parent_token_id,relay_reset_epoch,relay_serve_downstream`
	}
	query := `SELECT id, token_hash, spoke_instance_uid, project_id, capabilities,
	                 ` + actorSelect + `, ` + allowAdoptionSnapshotAuthorsSelect + `,
	                 ` + adoptionBaselineOpenSelect + `, ` + adoptionBaselineNextSourceEventIDSelect + `,
	                 ` + adoptionBaselineEndSourceEventIDSelect + `,
	                 CAST(created_at AS TEXT), CAST(updated_at AS TEXT), CAST(revoked_at AS TEXT),` + relaySelect + `
	          FROM federation_enrollments`
	args := []any{}
	if opts.ProjectID > 0 {
		query += ` WHERE project_id = ?`
		if sourceSchemaVersion >= 33 {
			query += ` AND relay_protocol_version = 0 AND parent_token_id IS NULL AND relay_binding_uid IS NULL`
		}
		args = append(args, opts.ProjectID)
	}
	query += ` ORDER BY id ASC`
	rows, err := d.QueryContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("export federation_enrollments: %w", err)
	}
	return scanRecords(rows, KindFederationEnrollment, enc, func(rows *sql.Rows) (record, error) {
		var rec record
		var allowAdoptionSnapshotAuthors int
		var adoptionBaselineOpen, serveDownstream int
		err := rows.Scan(&rec.ID, &rec.TokenHash, &rec.SpokeInstanceUID, &rec.ProjectID,
			&rec.Capabilities, &rec.Actor, &allowAdoptionSnapshotAuthors,
			&adoptionBaselineOpen, &rec.AdoptionBaselineNextSourceEventID,
			&rec.AdoptionBaselineEndSourceEventID, &rec.CreatedAt,
			&rec.UpdatedAt, &rec.RevokedAt, &rec.RelayBindingUID, &rec.RelayProtocolVersion, &rec.ParentTokenID, &rec.RelayResetEpoch, &serveDownstream)
		rec.AllowAdoptionSnapshotAuthors = allowAdoptionSnapshotAuthors != 0
		rec.AdoptionBaselineOpen = adoptionBaselineOpen != 0
		rec.RelayServeDownstream = serveDownstream != 0
		return rec, err
	})
}

func exportIssueClaims(ctx context.Context, d exportQuerier, enc *Encoder, opts ExportOptions) error {
	type record struct {
		ID                int64   `json:"id"`
		ClaimUID          string  `json:"claim_uid"`
		ProjectID         int64   `json:"project_id"`
		IssueID           int64   `json:"issue_id"`
		IssueUID          string  `json:"issue_uid"`
		Holder            string  `json:"holder"`
		HolderInstanceUID string  `json:"holder_instance_uid"`
		ClientKind        string  `json:"client_kind"`
		Purpose           string  `json:"purpose"`
		ClaimKind         string  `json:"claim_kind"`
		AcquiredAt        string  `json:"acquired_at"`
		ExpiresAt         *string `json:"expires_at,omitempty"`
		ReleasedAt        *string `json:"released_at,omitempty"`
		ReleaseReason     *string `json:"release_reason,omitempty"`
		Revision          int64   `json:"revision"`
		UpdatedAt         string  `json:"updated_at"`
	}
	query := `SELECT issue_claims.id, issue_claims.claim_uid, issue_claims.project_id,
	                 issue_claims.issue_id, issue_claims.issue_uid, issue_claims.holder,
	                 issue_claims.holder_instance_uid, issue_claims.client_kind,
	                 issue_claims.purpose, issue_claims.claim_kind,
	                 CAST(issue_claims.acquired_at AS TEXT),
	                 CAST(issue_claims.expires_at AS TEXT),
	                 CAST(issue_claims.released_at AS TEXT),
	                 issue_claims.release_reason, issue_claims.revision,
	                 CAST(issue_claims.updated_at AS TEXT)
	          FROM issue_claims
	          JOIN issues ON issues.id = issue_claims.issue_id`
	where, args := issueExportWhere("issues", opts)
	query += where + ` ORDER BY issue_claims.id ASC`
	rows, err := d.QueryContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("export issue_claims: %w", err)
	}
	return scanRecords(rows, KindIssueClaim, enc, func(rows *sql.Rows) (record, error) {
		var rec record
		err := rows.Scan(&rec.ID, &rec.ClaimUID, &rec.ProjectID, &rec.IssueID,
			&rec.IssueUID, &rec.Holder, &rec.HolderInstanceUID, &rec.ClientKind,
			&rec.Purpose, &rec.ClaimKind, &rec.AcquiredAt, &rec.ExpiresAt,
			&rec.ReleasedAt, &rec.ReleaseReason, &rec.Revision, &rec.UpdatedAt)
		return rec, err
	})
}

func exportPendingClaimRequests(
	ctx context.Context,
	d exportQuerier,
	enc *Encoder,
	opts ExportOptions,
	sourceSchemaVersion int,
) error {
	type record struct {
		ID                int64   `json:"id"`
		RequestUID        string  `json:"request_uid"`
		ProjectID         int64   `json:"project_id"`
		IssueID           int64   `json:"issue_id"`
		IssueUID          string  `json:"issue_uid"`
		Holder            string  `json:"holder"`
		HolderInstanceUID string  `json:"holder_instance_uid"`
		ClientKind        string  `json:"client_kind"`
		ClaimKind         string  `json:"claim_kind"`
		TTLSeconds        *int64  `json:"ttl_seconds,omitempty"`
		Purpose           string  `json:"purpose"`
		RequestedAt       string  `json:"requested_at"`
		LastAttemptAt     *string `json:"last_attempt_at,omitempty"`
		LastError         *string `json:"last_error,omitempty"`
		RejectedAt        *string `json:"rejected_at,omitempty"`
		ResolvedAt        *string `json:"resolved_at,omitempty"`
		AcceptedUpstream  bool    `json:"accepted_upstream,omitempty"`
	}
	accepted := "0"
	if sourceSchemaVersion >= 57 {
		accepted = "pending_claim_requests.accepted_upstream"
	}
	query := `SELECT pending_claim_requests.id, pending_claim_requests.request_uid,
	                 pending_claim_requests.project_id, pending_claim_requests.issue_id,
	                 pending_claim_requests.issue_uid, pending_claim_requests.holder,
	                 pending_claim_requests.holder_instance_uid, pending_claim_requests.client_kind,
	                 pending_claim_requests.claim_kind, pending_claim_requests.ttl_seconds,
	                 pending_claim_requests.purpose,
	                 CAST(pending_claim_requests.requested_at AS TEXT),
	                 CAST(pending_claim_requests.last_attempt_at AS TEXT),
	                 pending_claim_requests.last_error,
	                 CAST(pending_claim_requests.rejected_at AS TEXT),
	                 CAST(pending_claim_requests.resolved_at AS TEXT), ` + accepted + `
	          FROM pending_claim_requests
	          JOIN issues ON issues.id = pending_claim_requests.issue_id`
	where, args := issueExportWhere("issues", opts)
	query += where + ` ORDER BY pending_claim_requests.id ASC`
	rows, err := d.QueryContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("export pending_claim_requests: %w", err)
	}
	return scanRecords(rows, KindPendingClaimRequest, enc, func(rows *sql.Rows) (record, error) {
		var rec record
		err := rows.Scan(&rec.ID, &rec.RequestUID, &rec.ProjectID, &rec.IssueID,
			&rec.IssueUID, &rec.Holder, &rec.HolderInstanceUID, &rec.ClientKind,
			&rec.ClaimKind, &rec.TTLSeconds, &rec.Purpose, &rec.RequestedAt, &rec.LastAttemptAt, &rec.LastError,
			&rec.RejectedAt, &rec.ResolvedAt, &rec.AcceptedUpstream)
		return rec, err
	})
}

func exportEvents(ctx context.Context, d exportQuerier, enc *Encoder, opts ExportOptions, sourceSchemaVersion int) error {
	projectNameExpr, joinProjects := eventProjectNameExpr(sourceSchemaVersion)
	if sourceSchemaVersion < 2 {
		return exportEventsV1(ctx, d, enc, opts, projectNameExpr, joinProjects)
	}
	if sourceSchemaVersion < 3 {
		return exportEventsV2(ctx, d, enc, opts, projectNameExpr, joinProjects)
	}
	if sourceSchemaVersion < 8 {
		return exportEventsV3(ctx, d, enc, opts, projectNameExpr, joinProjects)
	}
	if sourceSchemaVersion < 12 {
		return exportEventsV8(ctx, d, enc, opts, projectNameExpr, joinProjects)
	}
	type record struct {
		ID                int64          `json:"id"`
		UID               string         `json:"uid"`
		OriginInstanceUID string         `json:"origin_instance_uid"`
		ProjectID         int64          `json:"project_id"`
		ProjectUID        string         `json:"-"`
		ProjectName       string         `json:"project_name"`
		IssueID           *int64         `json:"issue_id"`
		IssueUID          *string        `json:"issue_uid"`
		RelatedIssueID    *int64         `json:"related_issue_id"`
		RelatedIssueUID   *string        `json:"related_issue_uid"`
		Type              string         `json:"type"`
		Actor             string         `json:"actor"`
		Payload           jsontext.Value `json:"payload"`
		HLCPhysicalMS     int64          `json:"hlc_physical_ms"`
		HLCCounter        int64          `json:"hlc_counter"`
		ContentHash       string         `json:"content_hash"`
		CreatedAt         string         `json:"created_at"`
	}
	policy := newEventOrphanPolicy(opts)
	issueIDExpr := `events.issue_id`
	relatedIDScrub := policy.relatedIDScrubCondition(true)
	relatedUIDScrub := policy.relatedUIDScrubCondition(true)
	var selectArgs []any
	if opts.ProjectID > 0 {
		// A scoped export omits moved subjects in other projects. Keep
		// their UID for history without carrying a dangling local row ID.
		issueIDExpr = `CASE WHEN subject_issue.id IS NOT NULL AND subject_issue.project_id <> ? THEN NULL ELSE events.issue_id END`
		// Related references to omitted peers follow the storage exporter:
		// scrub both fields while retaining the payload's historical UIDs.
		relatedIDScrub += ` OR (peer.id IS NOT NULL AND peer.project_id <> ?)`
		relatedUIDScrub += ` OR (peer.id IS NOT NULL AND peer.project_id <> ?)`
		selectArgs = append(selectArgs, opts.ProjectID, opts.ProjectID, opts.ProjectID)
	}
	if sourceSchemaVersion >= 33 {
		// Root receipts sign related_issue_uid. Preserve it when the omitted
		// peer belongs to an event whose exact content hash is still attested.
		relatedUIDScrub = `(` + relatedUIDScrub + `) AND NOT EXISTS (
			SELECT 1 FROM federation_event_provenance signed_receipt
			 WHERE signed_receipt.project_uid=export_project.uid
			   AND signed_receipt.event_uid=events.uid
			   AND signed_receipt.content_hash=events.content_hash)`
	}
	// Moving an issue changes its project, but its earlier events retain
	// their original project. Resolve the subject by identity alone.
	query := fmt.Sprintf(`SELECT events.id, events.uid, events.origin_instance_uid, events.project_id, export_project.uid, %s, %s, events.issue_uid,
	                 CASE WHEN `+relatedIDScrub+` THEN NULL ELSE events.related_issue_id END,
	                 CASE WHEN `+relatedUIDScrub+` THEN NULL ELSE events.related_issue_uid END,
	                 events.type, events.actor, events.payload, events.hlc_physical_ms, events.hlc_counter, events.content_hash,
	                 CAST(events.created_at AS TEXT)
	          FROM events%s
	          JOIN projects export_project ON export_project.id = events.project_id
	          LEFT JOIN issues subject_issue ON subject_issue.id = events.issue_id
	               OR (events.issue_id IS NULL AND events.issue_uid IS NOT NULL AND subject_issue.uid = events.issue_uid)
	          LEFT JOIN issues peer ON peer.id = events.related_issue_id
	               OR (events.related_issue_id IS NULL AND events.related_issue_uid IS NOT NULL AND peer.uid = events.related_issue_uid)`, projectNameExpr, issueIDExpr, joinProjects)
	clauses, args := policy.whereClauses(opts)
	if !opts.IncludeDeleted {
		// The UID-aware join also resolves soft-deleted federation peers.
		clauses = append(clauses, `(events.type IN ('issue.links_changed', 'issue.commented') OR peer.deleted_at IS NULL)`)
	}
	args = append(selectArgs, args...)
	clauses = append([]string{policy.subjectLiveClause(true)}, clauses...)
	query += whereClause(clauses) + ` ORDER BY events.id ASC`
	rows, err := d.QueryContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("export events: %w", err)
	}
	return scanRecords(rows, KindEvent, enc, func(rows *sql.Rows) (record, error) {
		var rec record
		var payload string
		err := rows.Scan(&rec.ID, &rec.UID, &rec.OriginInstanceUID, &rec.ProjectID, &rec.ProjectUID, &rec.ProjectName, &rec.IssueID,
			&rec.IssueUID, &rec.RelatedIssueID, &rec.RelatedIssueUID,
			&rec.Type, &rec.Actor, &payload, &rec.HLCPhysicalMS, &rec.HLCCounter, &rec.ContentHash, &rec.CreatedAt)
		if err != nil {
			return rec, err
		}
		if !jsontext.Value([]byte(payload)).IsValid() {
			return rec, fmt.Errorf("event %d payload is invalid JSON", rec.ID)
		}
		rec.Payload = jsontext.Value(payload)
		contentHash, err := db.EventContentHash(db.EventHashInput{
			UID:               rec.UID,
			OriginInstanceUID: rec.OriginInstanceUID,
			ProjectUID:        rec.ProjectUID,
			ProjectName:       rec.ProjectName,
			IssueUID:          rec.IssueUID,
			RelatedIssueUID:   rec.RelatedIssueUID,
			Type:              rec.Type,
			Actor:             rec.Actor,
			HLCPhysicalMS:     rec.HLCPhysicalMS,
			HLCCounter:        rec.HLCCounter,
			CreatedAt:         rec.CreatedAt,
			Payload:           rec.Payload,
		})
		if err != nil {
			return rec, fmt.Errorf("event %d content hash: %w", rec.ID, err)
		}
		rec.ContentHash = contentHash
		return rec, nil
	})
}

func exportEventsV8(ctx context.Context, d exportQuerier, enc *Encoder, opts ExportOptions, projectNameExpr, joinProjects string) error {
	type record struct {
		ID                int64          `json:"id"`
		UID               string         `json:"uid"`
		OriginInstanceUID string         `json:"origin_instance_uid"`
		ProjectID         int64          `json:"project_id"`
		ProjectName       string         `json:"project_name"`
		IssueID           *int64         `json:"issue_id"`
		IssueUID          *string        `json:"issue_uid"`
		RelatedIssueID    *int64         `json:"related_issue_id"`
		RelatedIssueUID   *string        `json:"related_issue_uid"`
		Type              string         `json:"type"`
		Actor             string         `json:"actor"`
		Payload           jsontext.Value `json:"payload"`
		CreatedAt         string         `json:"created_at"`
	}
	policy := newEventOrphanPolicy(opts)
	query := fmt.Sprintf(`SELECT events.id, events.uid, events.origin_instance_uid, events.project_id, %s, events.issue_id, events.issue_uid,
	                 `+policy.relatedIDExpr()+`, `+policy.relatedUIDExpr()+`,
	                 events.type, events.actor, events.payload, CAST(events.created_at AS TEXT)
	          FROM events%s
	          LEFT JOIN issues subject_issue ON subject_issue.id = events.issue_id
	          LEFT JOIN issues peer ON peer.id = events.related_issue_id`, projectNameExpr, joinProjects)
	clauses, args := policy.whereClauses(opts)
	clauses = append([]string{policy.subjectLiveClause(false)}, clauses...)
	query += whereClause(clauses) + ` ORDER BY events.id ASC`
	rows, err := d.QueryContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("export events: %w", err)
	}
	return scanRecords(rows, KindEvent, enc, func(rows *sql.Rows) (record, error) {
		var rec record
		var payload string
		err := rows.Scan(&rec.ID, &rec.UID, &rec.OriginInstanceUID, &rec.ProjectID, &rec.ProjectName, &rec.IssueID,
			&rec.IssueUID, &rec.RelatedIssueID, &rec.RelatedIssueUID,
			&rec.Type, &rec.Actor, &payload, &rec.CreatedAt)
		if err != nil {
			return rec, err
		}
		if !jsontext.Value([]byte(payload)).IsValid() {
			return rec, fmt.Errorf("event %d payload is invalid JSON", rec.ID)
		}
		rec.Payload = jsontext.Value(payload)
		return rec, nil
	})
}

// exportEventsV3 emits the v3..v7 events projection (with the now-dropped
// issue_number column). Cutover from a pre-short_id source DB lands here.
func exportEventsV3(ctx context.Context, d exportQuerier, enc *Encoder, opts ExportOptions, projectNameExpr, joinProjects string) error {
	type record struct {
		ID                int64          `json:"id"`
		UID               string         `json:"uid"`
		OriginInstanceUID string         `json:"origin_instance_uid"`
		ProjectID         int64          `json:"project_id"`
		ProjectName       string         `json:"project_name"`
		IssueID           *int64         `json:"issue_id"`
		IssueUID          *string        `json:"issue_uid"`
		IssueNumber       *int64         `json:"issue_number"`
		RelatedIssueID    *int64         `json:"related_issue_id"`
		RelatedIssueUID   *string        `json:"related_issue_uid"`
		Type              string         `json:"type"`
		Actor             string         `json:"actor"`
		Payload           jsontext.Value `json:"payload"`
		CreatedAt         string         `json:"created_at"`
	}
	policy := newEventOrphanPolicy(opts)
	query := fmt.Sprintf(`SELECT events.id, events.uid, events.origin_instance_uid, events.project_id, %s, events.issue_id, events.issue_uid,
	                 events.issue_number, `+policy.relatedIDExpr()+`, `+policy.relatedUIDExpr()+`,
	                 events.type, events.actor, events.payload, CAST(events.created_at AS TEXT)
	          FROM events%s
	          LEFT JOIN issues subject_issue ON subject_issue.id = events.issue_id
	          LEFT JOIN issues peer ON peer.id = events.related_issue_id`, projectNameExpr, joinProjects)
	clauses, args := policy.whereClauses(opts)
	clauses = append([]string{policy.subjectLiveClause(false)}, clauses...)
	query += whereClause(clauses) + ` ORDER BY events.id ASC`
	rows, err := d.QueryContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("export events: %w", err)
	}
	return scanRecords(rows, KindEvent, enc, func(rows *sql.Rows) (record, error) {
		var rec record
		var payload string
		err := rows.Scan(&rec.ID, &rec.UID, &rec.OriginInstanceUID, &rec.ProjectID, &rec.ProjectName, &rec.IssueID,
			&rec.IssueUID, &rec.IssueNumber, &rec.RelatedIssueID, &rec.RelatedIssueUID,
			&rec.Type, &rec.Actor, &payload, &rec.CreatedAt)
		if err != nil {
			return rec, err
		}
		if !jsontext.Value([]byte(payload)).IsValid() {
			return rec, fmt.Errorf("event %d payload is invalid JSON", rec.ID)
		}
		rec.Payload = jsontext.Value(payload)
		return rec, nil
	})
}

func exportEventsV2(ctx context.Context, d exportQuerier, enc *Encoder, opts ExportOptions, projectNameExpr, joinProjects string) error {
	type record struct {
		ID              int64          `json:"id"`
		ProjectID       int64          `json:"project_id"`
		ProjectName     string         `json:"project_name"`
		IssueID         *int64         `json:"issue_id"`
		IssueUID        *string        `json:"issue_uid"`
		IssueNumber     *int64         `json:"issue_number"`
		RelatedIssueID  *int64         `json:"related_issue_id"`
		RelatedIssueUID *string        `json:"related_issue_uid"`
		Type            string         `json:"type"`
		Actor           string         `json:"actor"`
		Payload         jsontext.Value `json:"payload"`
		CreatedAt       string         `json:"created_at"`
	}
	policy := newEventOrphanPolicy(opts)
	query := fmt.Sprintf(`SELECT events.id, events.project_id, %s, events.issue_id, events.issue_uid,
	                 events.issue_number, `+policy.relatedIDExpr()+`, `+policy.relatedUIDExpr()+`,
	                 events.type, events.actor, events.payload, CAST(events.created_at AS TEXT)
	          FROM events%s
	          LEFT JOIN issues subject_issue ON subject_issue.id = events.issue_id
	          LEFT JOIN issues peer ON peer.id = events.related_issue_id`, projectNameExpr, joinProjects)
	clauses, args := policy.whereClauses(opts)
	clauses = append([]string{policy.subjectLiveClause(false)}, clauses...)
	query += whereClause(clauses) + ` ORDER BY events.id ASC`
	rows, err := d.QueryContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("export events: %w", err)
	}
	return scanRecords(rows, KindEvent, enc, func(rows *sql.Rows) (record, error) {
		var rec record
		var payload string
		err := rows.Scan(&rec.ID, &rec.ProjectID, &rec.ProjectName, &rec.IssueID,
			&rec.IssueUID, &rec.IssueNumber, &rec.RelatedIssueID, &rec.RelatedIssueUID,
			&rec.Type, &rec.Actor, &payload, &rec.CreatedAt)
		if err != nil {
			return rec, err
		}
		if !jsontext.Value([]byte(payload)).IsValid() {
			return rec, fmt.Errorf("event %d payload is invalid JSON", rec.ID)
		}
		rec.Payload = jsontext.Value(payload)
		return rec, nil
	})
}

func exportEventsV1(ctx context.Context, d exportQuerier, enc *Encoder, opts ExportOptions, projectNameExpr, joinProjects string) error {
	type record struct {
		ID             int64          `json:"id"`
		ProjectID      int64          `json:"project_id"`
		ProjectName    string         `json:"project_name"`
		IssueID        *int64         `json:"issue_id"`
		IssueNumber    *int64         `json:"issue_number"`
		RelatedIssueID *int64         `json:"related_issue_id"`
		Type           string         `json:"type"`
		Actor          string         `json:"actor"`
		Payload        jsontext.Value `json:"payload"`
		CreatedAt      string         `json:"created_at"`
	}
	// V1 has no related_issue_uid column, so only related_issue_id is
	// scrubbed; see eventOrphanPolicy for the rule itself.
	policy := newEventOrphanPolicy(opts)
	query := fmt.Sprintf(`SELECT events.id, events.project_id, %s, events.issue_id, events.issue_number,
	                 `+policy.relatedIDExpr()+`, events.type, events.actor, events.payload, CAST(events.created_at AS TEXT)
	          FROM events%s
	          LEFT JOIN issues subject_issue ON subject_issue.id = events.issue_id
	          LEFT JOIN issues peer ON peer.id = events.related_issue_id`, projectNameExpr, joinProjects)
	clauses, args := policy.whereClauses(opts)
	clauses = append([]string{policy.subjectLiveClause(false)}, clauses...)
	query += whereClause(clauses) + ` ORDER BY events.id ASC`
	rows, err := d.QueryContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("export events: %w", err)
	}
	return scanRecords(rows, KindEvent, enc, func(rows *sql.Rows) (record, error) {
		var rec record
		var payload string
		err := rows.Scan(&rec.ID, &rec.ProjectID, &rec.ProjectName, &rec.IssueID,
			&rec.IssueNumber, &rec.RelatedIssueID, &rec.Type, &rec.Actor,
			&payload, &rec.CreatedAt)
		if err != nil {
			return rec, err
		}
		if !jsontext.Value([]byte(payload)).IsValid() {
			return rec, fmt.Errorf("event %d payload is invalid JSON", rec.ID)
		}
		rec.Payload = jsontext.Value(payload)
		return rec, nil
	})
}

func exportPurgeLog(ctx context.Context, d exportQuerier, enc *Encoder, opts ExportOptions, sourceSchemaVersion int) error {
	projectNameExpr, joinProjects, err := purgeProjectNameExpr(ctx, d, sourceSchemaVersion)
	if err != nil {
		return err
	}
	if sourceSchemaVersion < 2 {
		return exportPurgeLogV1(ctx, d, enc, opts, projectNameExpr, joinProjects)
	}
	if sourceSchemaVersion < 3 {
		return exportPurgeLogV2(ctx, d, enc, opts, projectNameExpr, joinProjects)
	}
	if sourceSchemaVersion < 8 {
		return exportPurgeLogV3(ctx, d, enc, opts, projectNameExpr, joinProjects)
	}
	type record struct {
		ID                     int64   `json:"id"`
		UID                    string  `json:"uid"`
		OriginInstanceUID      string  `json:"origin_instance_uid"`
		ProjectID              int64   `json:"project_id"`
		PurgedIssueID          int64   `json:"purged_issue_id"`
		IssueUID               *string `json:"issue_uid"`
		ProjectUID             *string `json:"project_uid"`
		ProjectName            string  `json:"project_name"`
		ShortID                *string `json:"short_id,omitempty"`
		IssueTitle             string  `json:"issue_title"`
		IssueAuthor            string  `json:"issue_author"`
		CommentCount           int64   `json:"comment_count"`
		LinkCount              int64   `json:"link_count"`
		LabelCount             int64   `json:"label_count"`
		EventCount             int64   `json:"event_count"`
		EventsDeletedMinID     *int64  `json:"events_deleted_min_id"`
		EventsDeletedMaxID     *int64  `json:"events_deleted_max_id"`
		PurgeResetAfterEventID *int64  `json:"purge_reset_after_event_id"`
		Actor                  string  `json:"actor"`
		Reason                 *string `json:"reason"`
		PurgedAt               string  `json:"purged_at"`
	}
	query := fmt.Sprintf(`SELECT purge_log.id, purge_log.uid, purge_log.origin_instance_uid, purge_log.project_id, purged_issue_id, issue_uid, project_uid,
	                 %s, short_id, issue_title,
	                 issue_author, comment_count, link_count, label_count, event_count,
	                 events_deleted_min_id, events_deleted_max_id, purge_reset_after_event_id,
	                 actor, reason, CAST(purged_at AS TEXT)
	          FROM purge_log%s`, projectNameExpr, joinProjects)
	args := []any{}
	if opts.ProjectID > 0 {
		query += ` WHERE purge_log.project_id = ?`
		args = append(args, opts.ProjectID)
	}
	query += ` ORDER BY purge_log.id ASC`
	rows, err := d.QueryContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("export purge_log: %w", err)
	}
	return scanRecords(rows, KindPurgeLog, enc, func(rows *sql.Rows) (record, error) {
		var rec record
		err := rows.Scan(&rec.ID, &rec.UID, &rec.OriginInstanceUID, &rec.ProjectID, &rec.PurgedIssueID, &rec.IssueUID,
			&rec.ProjectUID, &rec.ProjectName, &rec.ShortID, &rec.IssueTitle, &rec.IssueAuthor, &rec.CommentCount,
			&rec.LinkCount, &rec.LabelCount, &rec.EventCount, &rec.EventsDeletedMinID,
			&rec.EventsDeletedMaxID, &rec.PurgeResetAfterEventID, &rec.Actor, &rec.Reason,
			&rec.PurgedAt)
		return rec, err
	})
}

// exportProjectPurgeLog emits the current project_purge_log projection. The
// table was added at schema v20, so there is no sub-version handling: callers
// gate this on sourceSchemaVersion >= 20.
func exportProjectPurgeLog(ctx context.Context, d exportQuerier, enc *Encoder, opts ExportOptions) error {
	type record struct {
		ID                       int64   `json:"id"`
		UID                      string  `json:"uid"`
		OriginInstanceUID        string  `json:"origin_instance_uid"`
		ProjectID                int64   `json:"project_id"`
		ProjectUID               *string `json:"project_uid"`
		ProjectName              string  `json:"project_name"`
		IssueCount               int64   `json:"issue_count"`
		EventCount               int64   `json:"event_count"`
		AliasCount               int64   `json:"alias_count"`
		CommentCount             int64   `json:"comment_count"`
		LinkCount                int64   `json:"link_count"`
		LabelCount               int64   `json:"label_count"`
		ClaimCount               int64   `json:"claim_count"`
		PendingClaimRequestCount int64   `json:"pending_claim_request_count"`
		EventsDeletedMinID       *int64  `json:"events_deleted_min_id"`
		EventsDeletedMaxID       *int64  `json:"events_deleted_max_id"`
		PurgeResetAfterEventID   *int64  `json:"purge_reset_after_event_id"`
		Actor                    string  `json:"actor"`
		Reason                   *string `json:"reason"`
		PurgedAt                 string  `json:"purged_at"`
	}
	query := `SELECT id, uid, origin_instance_uid, project_id, project_uid, project_name,
	                 issue_count, event_count, alias_count, comment_count, link_count, label_count,
	                 claim_count, pending_claim_request_count,
	                 events_deleted_min_id, events_deleted_max_id, purge_reset_after_event_id,
	                 actor, reason, CAST(purged_at AS TEXT)
	          FROM project_purge_log`
	args := []any{}
	if opts.ProjectID > 0 {
		query += ` WHERE project_id = ?`
		args = append(args, opts.ProjectID)
	}
	query += ` ORDER BY id ASC`
	rows, err := d.QueryContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("export project_purge_log: %w", err)
	}
	return scanRecords(rows, KindProjectPurgeLog, enc, func(rows *sql.Rows) (record, error) {
		var rec record
		err := rows.Scan(&rec.ID, &rec.UID, &rec.OriginInstanceUID, &rec.ProjectID, &rec.ProjectUID,
			&rec.ProjectName, &rec.IssueCount, &rec.EventCount, &rec.AliasCount, &rec.CommentCount,
			&rec.LinkCount, &rec.LabelCount, &rec.ClaimCount, &rec.PendingClaimRequestCount,
			&rec.EventsDeletedMinID, &rec.EventsDeletedMaxID, &rec.PurgeResetAfterEventID,
			&rec.Actor, &rec.Reason, &rec.PurgedAt)
		return rec, err
	})
}

// exportPurgeLogV3 emits the v3..v7 purge_log projection (with the now-dropped
// issue_number column). Cutover from a pre-short_id source DB lands here.
func exportPurgeLogV3(ctx context.Context, d exportQuerier, enc *Encoder, opts ExportOptions, projectNameExpr, joinProjects string) error {
	type record struct {
		ID                     int64   `json:"id"`
		UID                    string  `json:"uid"`
		OriginInstanceUID      string  `json:"origin_instance_uid"`
		ProjectID              int64   `json:"project_id"`
		PurgedIssueID          int64   `json:"purged_issue_id"`
		IssueUID               *string `json:"issue_uid"`
		ProjectUID             *string `json:"project_uid"`
		ProjectName            string  `json:"project_name"`
		IssueNumber            int64   `json:"issue_number"`
		IssueTitle             string  `json:"issue_title"`
		IssueAuthor            string  `json:"issue_author"`
		CommentCount           int64   `json:"comment_count"`
		LinkCount              int64   `json:"link_count"`
		LabelCount             int64   `json:"label_count"`
		EventCount             int64   `json:"event_count"`
		EventsDeletedMinID     *int64  `json:"events_deleted_min_id"`
		EventsDeletedMaxID     *int64  `json:"events_deleted_max_id"`
		PurgeResetAfterEventID *int64  `json:"purge_reset_after_event_id"`
		Actor                  string  `json:"actor"`
		Reason                 *string `json:"reason"`
		PurgedAt               string  `json:"purged_at"`
	}
	query := fmt.Sprintf(`SELECT purge_log.id, purge_log.uid, purge_log.origin_instance_uid, purge_log.project_id, purged_issue_id, issue_uid, project_uid,
	                 %s, issue_number, issue_title,
	                 issue_author, comment_count, link_count, label_count, event_count,
	                 events_deleted_min_id, events_deleted_max_id, purge_reset_after_event_id,
	                 actor, reason, CAST(purged_at AS TEXT)
	          FROM purge_log%s`, projectNameExpr, joinProjects)
	args := []any{}
	if opts.ProjectID > 0 {
		query += ` WHERE purge_log.project_id = ?`
		args = append(args, opts.ProjectID)
	}
	query += ` ORDER BY purge_log.id ASC`
	rows, err := d.QueryContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("export purge_log: %w", err)
	}
	return scanRecords(rows, KindPurgeLog, enc, func(rows *sql.Rows) (record, error) {
		var rec record
		err := rows.Scan(&rec.ID, &rec.UID, &rec.OriginInstanceUID, &rec.ProjectID, &rec.PurgedIssueID, &rec.IssueUID,
			&rec.ProjectUID, &rec.ProjectName, &rec.IssueNumber, &rec.IssueTitle, &rec.IssueAuthor, &rec.CommentCount,
			&rec.LinkCount, &rec.LabelCount, &rec.EventCount, &rec.EventsDeletedMinID,
			&rec.EventsDeletedMaxID, &rec.PurgeResetAfterEventID, &rec.Actor, &rec.Reason,
			&rec.PurgedAt)
		return rec, err
	})
}

func exportPurgeLogV2(ctx context.Context, d exportQuerier, enc *Encoder, opts ExportOptions, projectNameExpr, joinProjects string) error {
	type record struct {
		ID                     int64   `json:"id"`
		ProjectID              int64   `json:"project_id"`
		PurgedIssueID          int64   `json:"purged_issue_id"`
		IssueUID               *string `json:"issue_uid"`
		ProjectUID             *string `json:"project_uid"`
		ProjectName            string  `json:"project_name"`
		IssueNumber            int64   `json:"issue_number"`
		IssueTitle             string  `json:"issue_title"`
		IssueAuthor            string  `json:"issue_author"`
		CommentCount           int64   `json:"comment_count"`
		LinkCount              int64   `json:"link_count"`
		LabelCount             int64   `json:"label_count"`
		EventCount             int64   `json:"event_count"`
		EventsDeletedMinID     *int64  `json:"events_deleted_min_id"`
		EventsDeletedMaxID     *int64  `json:"events_deleted_max_id"`
		PurgeResetAfterEventID *int64  `json:"purge_reset_after_event_id"`
		Actor                  string  `json:"actor"`
		Reason                 *string `json:"reason"`
		PurgedAt               string  `json:"purged_at"`
	}
	query := fmt.Sprintf(`SELECT purge_log.id, purge_log.project_id, purged_issue_id, issue_uid, project_uid,
	                 %s, issue_number, issue_title,
	                 issue_author, comment_count, link_count, label_count, event_count,
	                 events_deleted_min_id, events_deleted_max_id, purge_reset_after_event_id,
	                 actor, reason, CAST(purged_at AS TEXT)
	          FROM purge_log%s`, projectNameExpr, joinProjects)
	args := []any{}
	if opts.ProjectID > 0 {
		query += ` WHERE purge_log.project_id = ?`
		args = append(args, opts.ProjectID)
	}
	query += ` ORDER BY purge_log.id ASC`
	rows, err := d.QueryContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("export purge_log: %w", err)
	}
	return scanRecords(rows, KindPurgeLog, enc, func(rows *sql.Rows) (record, error) {
		var rec record
		err := rows.Scan(&rec.ID, &rec.ProjectID, &rec.PurgedIssueID, &rec.IssueUID,
			&rec.ProjectUID, &rec.ProjectName, &rec.IssueNumber, &rec.IssueTitle, &rec.IssueAuthor, &rec.CommentCount,
			&rec.LinkCount, &rec.LabelCount, &rec.EventCount, &rec.EventsDeletedMinID,
			&rec.EventsDeletedMaxID, &rec.PurgeResetAfterEventID, &rec.Actor, &rec.Reason,
			&rec.PurgedAt)
		return rec, err
	})
}

func exportPurgeLogV1(ctx context.Context, d exportQuerier, enc *Encoder, opts ExportOptions, projectNameExpr, joinProjects string) error {
	type record struct {
		ID                     int64   `json:"id"`
		ProjectID              int64   `json:"project_id"`
		PurgedIssueID          int64   `json:"purged_issue_id"`
		ProjectName            string  `json:"project_name"`
		IssueNumber            int64   `json:"issue_number"`
		IssueTitle             string  `json:"issue_title"`
		IssueAuthor            string  `json:"issue_author"`
		CommentCount           int64   `json:"comment_count"`
		LinkCount              int64   `json:"link_count"`
		LabelCount             int64   `json:"label_count"`
		EventCount             int64   `json:"event_count"`
		EventsDeletedMinID     *int64  `json:"events_deleted_min_id"`
		EventsDeletedMaxID     *int64  `json:"events_deleted_max_id"`
		PurgeResetAfterEventID *int64  `json:"purge_reset_after_event_id"`
		Actor                  string  `json:"actor"`
		Reason                 *string `json:"reason"`
		PurgedAt               string  `json:"purged_at"`
	}
	query := fmt.Sprintf(`SELECT purge_log.id, purge_log.project_id, purged_issue_id, %s, issue_number, issue_title,
	                 issue_author, comment_count, link_count, label_count, event_count,
	                 events_deleted_min_id, events_deleted_max_id, purge_reset_after_event_id,
	                 actor, reason, CAST(purged_at AS TEXT)
	          FROM purge_log%s`, projectNameExpr, joinProjects)
	args := []any{}
	if opts.ProjectID > 0 {
		query += ` WHERE purge_log.project_id = ?`
		args = append(args, opts.ProjectID)
	}
	query += ` ORDER BY purge_log.id ASC`
	rows, err := d.QueryContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("export purge_log: %w", err)
	}
	return scanRecords(rows, KindPurgeLog, enc, func(rows *sql.Rows) (record, error) {
		var rec record
		err := rows.Scan(&rec.ID, &rec.ProjectID, &rec.PurgedIssueID,
			&rec.ProjectName, &rec.IssueNumber, &rec.IssueTitle, &rec.IssueAuthor, &rec.CommentCount,
			&rec.LinkCount, &rec.LabelCount, &rec.EventCount, &rec.EventsDeletedMinID,
			&rec.EventsDeletedMaxID, &rec.PurgeResetAfterEventID, &rec.Actor, &rec.Reason,
			&rec.PurgedAt)
		return rec, err
	})
}

func tableHasColumn(ctx context.Context, d exportQuerier, table, column string) (bool, error) {
	rows, err := d.QueryContext(ctx, `PRAGMA table_info(`+table+`)`)
	if err != nil {
		return false, fmt.Errorf("inspect %s columns: %w", table, err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var cid int
		var name, typ string
		var notNull int
		var defaultValue any
		var pk int
		if err := rows.Scan(&cid, &name, &typ, &notNull, &defaultValue, &pk); err != nil {
			return false, fmt.Errorf("scan %s column: %w", table, err)
		}
		if name == column {
			return true, nil
		}
	}
	if err := rows.Err(); err != nil {
		return false, fmt.Errorf("inspect %s columns: %w", table, err)
	}
	return false, nil
}

func eventProjectNameExpr(sourceSchemaVersion int) (expr, joinProjects string) {
	if sourceSchemaVersion < 7 {
		return "projects.name", " JOIN projects ON projects.id = events.project_id"
	}
	return "events.project_name", ""
}

func purgeProjectNameExpr(ctx context.Context, d exportQuerier, sourceSchemaVersion int) (expr, joinProjects string, err error) {
	if sourceSchemaVersion < 7 {
		hasLegacy, err := tableHasColumn(ctx, d, "purge_log", "project_identity")
		if err != nil {
			return "", "", err
		}
		if hasLegacy {
			return "COALESCE(projects.name, purge_log.project_identity)", " LEFT JOIN projects ON projects.id = purge_log.project_id", nil
		}
	}
	return "purge_log.project_name", "", nil
}

func issueExportWhere(table string, opts ExportOptions) (string, []any) {
	clauses := []string{}
	args := []any{}
	if opts.ProjectID > 0 {
		clauses = append(clauses, table+`.project_id = ?`)
		args = append(args, opts.ProjectID)
	}
	if !opts.IncludeDeleted {
		clauses = append(clauses, table+`.deleted_at IS NULL`)
	}
	return whereClause(clauses), args
}

func linkExportWhere(opts ExportOptions) (string, []any) {
	clauses := []string{}
	args := []any{}
	if opts.ProjectID > 0 {
		// Links are project-independent edges (storage v16); a scoped export
		// includes any link touching the project on either endpoint.
		clauses = append(clauses, `(from_issues.project_id = ? OR to_issues.project_id = ?)`)
		args = append(args, opts.ProjectID, opts.ProjectID)
	}
	if !opts.IncludeDeleted {
		clauses = append(clauses, `from_issues.deleted_at IS NULL`, `to_issues.deleted_at IS NULL`)
	}
	return whereClause(clauses), args
}

// eventOrphanPolicy is the kata#1 peer-reference disposition: which events
// survive export, and which related_* columns are NULL-scrubbed on the way
// out. Both halves live here because they must agree -- a fully-missing peer
// must pass the WHERE filter so the SELECT-side CASE can scrub it, while a
// soft-deleted non-aggregated peer must be dropped by the WHERE. The five
// version-gated event projections differ only by column list and each apply
// this same rule.
//
// Design call (kata#1): live-only export keeps aggregated
// issue.links_changed events whose related_issue_id points at a
// now-soft-deleted peer, but the peer's row is omitted from the export -- so
// the FK is scrubbed at emit time and the JSONL round-trips. The payload's
// *_uids slices retain the orphan reference for historical context.
type eventOrphanPolicy struct{ includeDeleted bool }

func newEventOrphanPolicy(opts ExportOptions) eventOrphanPolicy {
	return eventOrphanPolicy{includeDeleted: opts.IncludeDeleted}
}

// relatedIDScrubCondition removes missing peer FKs and soft-deleted comment
// peers from live-only exports while keeping their source comment events.
func (p eventOrphanPolicy) relatedIDScrubCondition(uidAware bool) string {
	condition := `(peer.id IS NULL AND events.related_issue_id IS NOT NULL)`
	if uidAware {
		condition = `(peer.id IS NULL AND (events.related_issue_id IS NOT NULL OR events.related_issue_uid IS NOT NULL))`
	}
	if !p.includeDeleted {
		condition += ` OR (events.type IN ('issue.links_changed', 'issue.commented') AND peer.deleted_at IS NOT NULL)`
	}
	return condition
}

// relatedUIDScrubCondition follows the storage exporters' rule for a peer with
// no local row: comment events keep their portable target UID when the target
// has been purged, and link history keeps its peer UID because purge detaches
// only the local FK and the content hash covers the UID. Scrubbing it here
// would make the legacy exporter recompute and rewrite that hash. Per-link
// events drop an unattested dangling UID. A project-filtered export still
// removes peers in omitted projects.
func (p eventOrphanPolicy) relatedUIDScrubCondition(uidAware bool) string {
	condition := `(peer.id IS NULL AND events.related_issue_id IS NOT NULL AND events.type NOT IN ('issue.commented', 'issue.links_changed'))`
	if uidAware {
		condition = `(peer.id IS NULL AND (events.related_issue_id IS NOT NULL OR events.related_issue_uid IS NOT NULL) AND events.type NOT IN ('issue.commented', 'issue.links_changed'))`
	}
	if !p.includeDeleted {
		condition += ` OR (events.type = 'issue.links_changed' AND peer.deleted_at IS NOT NULL)`
	}
	return condition
}

func (p eventOrphanPolicy) relatedIDExpr() string {
	return `CASE WHEN ` + p.relatedIDScrubCondition(false) + ` THEN NULL ELSE events.related_issue_id END`
}

// relatedUIDExpr is not called by the v1 projection: that schema has no
// related_issue_uid column.
func (p eventOrphanPolicy) relatedUIDExpr() string {
	return `CASE WHEN ` + p.relatedUIDScrubCondition(false) + ` THEN NULL ELSE events.related_issue_uid END`
}

// subjectLiveClause drops ID-keyed orphans but retains UID-only history whose
// subject lives elsewhere. The current projection's UID-aware join also lets
// live-only exports exclude a joined soft-deleted subject. Older projections
// match only on issue_id and rely on whereClauses for soft-delete filtering.
func (p eventOrphanPolicy) subjectLiveClause(uidAware bool) string {
	if !uidAware || p.includeDeleted {
		return `(events.issue_id IS NULL OR subject_issue.id IS NOT NULL)`
	}
	return `((events.issue_id IS NULL AND subject_issue.id IS NULL) OR (subject_issue.id IS NOT NULL AND subject_issue.deleted_at IS NULL))`
}

// whereClauses returns the individual WHERE clauses (not a joined string like
// the issueExportWhere / linkExportWhere siblings) so callers can prepend the
// JOIN-dependent subject_issue filter before assembling the final WHERE.
func (p eventOrphanPolicy) whereClauses(opts ExportOptions) ([]string, []any) {
	clauses := []string{}
	args := []any{}
	if opts.ProjectID > 0 {
		clauses = append(clauses, `events.project_id = ?`)
		args = append(args, opts.ProjectID)
	}
	if !p.includeDeleted {
		// Aggregated issue.links_changed events retain related_issue_id
		// pointing at a soft-deleted peer so historical context survives.
		// Per-link issue.linked / issue.unlinked events still drop via
		// related_issue_id when the peer is *soft-deleted* -- but a
		// fully-missing peer (orphan FK) must pass through to the
		// SELECT-side CASE scrub so the event survives with NULL related
		// fields, matching the issue_id-orphan behavior.
		clauses = append(clauses,
			`(events.issue_id IS NULL OR EXISTS (SELECT 1 FROM issues WHERE issues.id = events.issue_id AND issues.deleted_at IS NULL))`,
			`(events.related_issue_id IS NULL OR events.type IN ('issue.links_changed', 'issue.commented') OR NOT EXISTS (SELECT 1 FROM issues WHERE issues.id = events.related_issue_id AND issues.deleted_at IS NOT NULL))`,
		)
	}
	return clauses, args
}

func whereClause(clauses []string) string {
	if len(clauses) == 0 {
		return ""
	}
	return " WHERE " + joinClauses(clauses)
}

func joinClauses(clauses []string) string {
	var out strings.Builder
	out.WriteString(clauses[0])
	for _, clause := range clauses[1:] {
		out.WriteString(" AND " + clause)
	}
	return out.String()
}

func exportSQLiteSequence(ctx context.Context, d exportQuerier, enc *Encoder) error {
	type record struct {
		Name string `json:"name"`
		Seq  int64  `json:"seq"`
	}
	rows, err := d.QueryContext(ctx, `SELECT name, seq FROM sqlite_sequence ORDER BY name ASC`)
	if err != nil {
		return fmt.Errorf("export sqlite_sequence: %w", err)
	}
	return scanRecords(rows, KindSQLiteSequence, enc, func(rows *sql.Rows) (record, error) {
		var rec record
		err := rows.Scan(&rec.Name, &rec.Seq)
		return rec, err
	})
}

func scanRecords[T any](rows *sql.Rows, kind Kind, enc *Encoder, scan func(*sql.Rows) (T, error)) error {
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		rec, err := scan(rows)
		if err != nil {
			return fmt.Errorf("scan %s: %w", kind, err)
		}
		if err := writeRecord(enc, kind, rec); err != nil {
			return err
		}
	}
	return rows.Err()
}

func writeRecord(enc *Encoder, kind Kind, data any) error {
	bs, err := json.Marshal(data, json.Deterministic(true))
	if err != nil {
		return fmt.Errorf("marshal %s: %w", kind, err)
	}
	if err := enc.Write(Envelope{Kind: kind, Data: bs}); err != nil {
		return fmt.Errorf("write %s: %w", kind, err)
	}
	return nil
}
