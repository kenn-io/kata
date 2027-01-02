package jsonl

import (
	"context"
	"fmt"
	"io"
	"iter"
	"strconv"
	"strings"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/mcpevent"
)

// exportSnapshotter is implemented by both stores so they
// can pin all iterator reads to a single read-only transaction. When present,
// Export uses it so a concurrent writer that commits mid-export does not bleed
// rows into the output.
type exportSnapshotter interface {
	BeginExportSnapshot(ctx context.Context) (db.Storage, func() error, error)
}

// ErrExportProjectNotFound means the requested project is absent from the export snapshot.
var ErrExportProjectNotFound = fmt.Errorf("export project: %w", db.ErrNotFound)

// Export writes a deterministic JSONL export of store to w. Current-schema
// exports are backend-neutral and route reads through db.Storage iterator
// methods. Pre-current SQLite stores route through the version-aware legacy
// exporter so read-only backups of old DBs do not depend on current columns.
func Export(ctx context.Context, store db.Storage, w io.Writer, opts ExportOptions) error {
	v, err := store.SchemaVersion(ctx)
	if err != nil {
		return err
	}
	if v < db.CurrentSchemaVersion() {
		q, ok := store.(exportQuerier)
		if !ok {
			return fmt.Errorf("export schema_version %d requires a version-aware SQLite exporter", v)
		}
		return exportForCutover(ctx, q, w, opts)
	}

	if snap, ok := store.(exportSnapshotter); ok {
		snapshot, release, err := snap.BeginExportSnapshot(ctx)
		if err != nil {
			return err
		}
		defer func() { _ = release() }()
		store = snapshot
	}
	enc := NewEncoder(w)
	f := db.ExportFilter{IncludeDeleted: opts.IncludeDeleted}
	if opts.ProjectID > 0 {
		f.ProjectID = &opts.ProjectID
	}

	// export_version mirrors the DB's stored schema_version, matching the
	// old behavior (which read meta.schema_version directly).
	if err := writeRecord(enc, KindMeta, metaRecord{Key: "export_version", Value: strconv.Itoa(v)}); err != nil {
		return err
	}

	var selectedProjectUID string
	var selectedIssues map[string]struct{}
	if opts.ProjectID > 0 {
		uid, err := selectedExportProjectUID(ctx, store, f)
		if err != nil {
			return err
		}
		selectedProjectUID = uid
		selectedIssues, err = selectedExportIssueUIDs(ctx, store, f)
		if err != nil {
			return err
		}
	}
	for record, err := range store.ExportMeta(ctx) {
		if err != nil {
			return err
		}
		if opts.ProjectID > 0 && (omitFederationLocalMeta(record.Key, selectedProjectUID, selectedIssues) || strings.HasPrefix(record.Key, db.AttributionUIResetMetadataPrefix) || strings.HasPrefix(record.Key, db.ProjectStreamResetMetadataPrefix) || strings.HasPrefix(record.Key, db.RelayResetMetadataPrefix) || strings.HasPrefix(record.Key, db.RelayResetSupersededMetadataPrefix) || strings.HasPrefix(record.Key, db.RelayResetBootstrapMetadataPrefix) || strings.HasPrefix(record.Key, db.PendingCreationMetadataPrefix)) {
			continue
		}
		if opts.ProjectID > 0 && record.Key == "project_access_revision" {
			continue
		}
		// The key check travels with the subscription rows: full backups only.
		if opts.ProjectID > 0 && record.Key == db.MetaKeyMCPEventsKeyCheck {
			continue
		}
		// The Events scan position never travels: a restored database marks
		// every active subscription dirty once instead.
		if record.Key == db.MetaKeyMCPEventsScanPosition || record.Key == mcpevent.MetaKeyMCPEventsRematch {
			continue
		}
		if opts.ProjectID > 0 && strings.HasPrefix(record.Key, db.RootKeyTransitionMetadataPrefix) && !strings.HasPrefix(record.Key, db.RootKeyTransitionMetadataPrefix+selectedProjectUID+".") {
			continue
		}

		if err := writeRecord(enc, KindMeta, record); err != nil {
			return err
		}
	}
	if err := streamExport(enc, KindProject, store.ExportProjects(ctx, f)); err != nil {
		return err
	}
	if err := streamExport(enc, KindProjectAlias, store.ExportProjectAliases(ctx, f)); err != nil {
		return err
	}
	if err := streamExport(enc, KindIssueSyncBinding, store.ExportIssueSyncBindings(ctx, f)); err != nil {
		return err
	}
	if err := streamExport(enc, KindIssueSyncStatus, store.ExportIssueSyncStatus(ctx, f)); err != nil {
		return err
	}
	if err := streamExport(enc, KindRecurrence, store.ExportRecurrences(ctx, f)); err != nil {
		return err
	}
	for issue, err := range store.ExportIssues(ctx, f) {
		if err != nil {
			return err
		}
		opts.countAttachments(issue.Metadata)
		if err := writeRecord(enc, KindIssue, issue); err != nil {
			return err
		}
	}
	if err := streamExport(enc, KindComment, store.ExportComments(ctx, f)); err != nil {
		return err
	}
	if err := streamExport(enc, KindIssueLabel, store.ExportIssueLabels(ctx, f)); err != nil {
		return err
	}
	if err := streamExport(enc, KindLink, store.ExportLinks(ctx, f)); err != nil {
		return err
	}
	if err := streamExport(enc, KindImportMapping, store.ExportImportMappings(ctx, f)); err != nil {
		return err
	}
	if err := streamExport(enc, KindExternalFieldMapping, store.ExportExternalFieldMappings(ctx, f)); err != nil {
		return err
	}
	if err := streamExport(enc, KindExternalRootBinding, store.ExportExternalRootBindings(ctx, f)); err != nil {
		return err
	}
	if err := streamExport(enc, KindExternalFieldState, store.ExportExternalFieldStates(ctx, f)); err != nil {
		return err
	}
	if err := streamExport(enc, KindFederationBinding, store.ExportFederationBindings(ctx, f)); err != nil {
		return err
	}
	if err := streamExport(enc, KindFederationSyncStatus, store.ExportFederationSyncStatus(ctx, f)); err != nil {
		return err
	}
	if err := streamExport(enc, KindFederationQuarantine, store.ExportFederationQuarantine(ctx, f)); err != nil {
		return err
	}
	if err := streamExport(enc, KindFederationEnrollment, store.ExportFederationEnrollments(ctx, f)); err != nil {
		return err
	}
	if err := streamExport(enc, KindIssueClaim, store.ExportIssueClaims(ctx, f)); err != nil {
		return err
	}
	if err := streamExport(enc, KindPendingClaimRequest, store.ExportPendingClaimRequests(ctx, f)); err != nil {
		return err
	}
	if err := streamExport(enc, KindCronJob, store.ExportCronJobs(ctx, f)); err != nil {
		return err
	}
	if err := streamExport(enc, KindCronWorkflow, store.ExportCronWorkflows(ctx, f)); err != nil {
		return err
	}
	if err := streamExport(enc, KindCronRun, store.ExportCronRuns(ctx, f)); err != nil {
		return err
	}
	if err := streamExport(enc, KindEvent, store.ExportEvents(ctx, f)); err != nil {
		return err
	}
	if err := streamExport(enc, KindPurgeLog, store.ExportPurgeLog(ctx, f)); err != nil {
		return err
	}
	if err := streamExport(enc, KindProjectPurgeLog, store.ExportProjectPurgeLog(ctx, f)); err != nil {
		return err
	}
	if err := streamExport(enc, KindSQLiteSequence, store.ExportSequences(ctx)); err != nil {
		return err
	}

	if f.ProjectID == nil {
		for record, err := range store.ExportProjectAccess(ctx) {
			if err != nil {
				return err
			}
			if err := writeRecord(enc, Kind(record.ImportKind()), record); err != nil {
				return err
			}
		}
	}

	if err := exportAttribution(ctx, enc, store, f); err != nil {
		return err
	}
	if f.ProjectID == nil {
		if err := exportRelayState(ctx, enc, store); err != nil {
			return err
		}
	}
	if err := exportEmbeddingArtifacts(ctx, enc, store, f); err != nil {
		return err
	}
	if f.ProjectID == nil {
		return streamExport(enc, KindMCPEventSubscription, store.ExportMCPEventSubscriptions(ctx, f))
	}
	return nil
}

// omitFederationLocalMeta reports whether a single-project export leaves out a
// federation row. The selected project's own resolved-event marks, its held
// push cursor, and skipped-comment guards for its exported issues travel with
// the project so a restored copy keeps the same push, reset, and move guards.
func omitFederationLocalMeta(key, selectedProjectUID string, selectedIssues map[string]struct{}) bool {
	if selectedProjectUID != "" {
		if strings.HasPrefix(key, db.FederationAcknowledgedEventPrefix+selectedProjectUID+".") {
			return false
		}
		if key == db.FederationHeldCursorPrefix+selectedProjectUID {
			return false
		}
	}
	if issueUID, ok := strings.CutPrefix(key, db.FederationSkippedCommentPrefix); ok {
		if _, selected := selectedIssues[issueUID]; selected {
			return false
		}
	}
	return db.IsFederationLocalMetaKey(key)
}

func selectedExportIssueUIDs(ctx context.Context, store db.Storage, filter db.ExportFilter) (map[string]struct{}, error) {
	selected := map[string]struct{}{}
	for issue, err := range store.ExportIssues(ctx, filter) {
		if err != nil {
			return nil, err
		}
		if issue.UID != "" {
			selected[issue.UID] = struct{}{}
		}
	}
	return selected, nil
}

// selectedExportProjectUID resolves the scoped project through ExportProjects so
// the lookup stays inside the active export snapshot transaction.
func selectedExportProjectUID(ctx context.Context, store db.Storage, filter db.ExportFilter) (string, error) {
	for project, err := range store.ExportProjects(ctx, filter) {
		if err != nil {
			return "", err
		}
		if project.Name == db.SystemProjectName || project.UID == db.SystemProjectUID {
			return "", ErrExportProjectNotFound
		}
		return project.UID, nil
	}
	return "", ErrExportProjectNotFound
}

// streamExport ranges seq and writes each row as a kind-tagged envelope to enc.
func streamExport[T any](enc *Encoder, kind Kind, seq iter.Seq2[T, error]) error {
	for rec, err := range seq {
		if err != nil {
			return err
		}
		if err := writeRecord(enc, kind, rec); err != nil {
			return err
		}
	}
	return nil
}

// Provenance is portable, unlike the owning hub's team policy. The public keys
// and signatures contain no signing material. Keep this path shared with cutover.
func exportAttribution(ctx context.Context, enc *Encoder, store interface {
	ExportAttribution(context.Context, db.ExportFilter) iter.Seq2[db.ImportRecord, error]
}, filter db.ExportFilter) error {
	for record, err := range store.ExportAttribution(ctx, filter) {
		if err != nil {
			return err
		}
		if err := writeRecord(enc, Kind(record.ImportKind()), record); err != nil {
			return err
		}
	}
	return nil
}

func exportRelayState(ctx context.Context, enc *Encoder, store interface {
	ExportRelayState(context.Context) iter.Seq2[db.ImportRecord, error]
}) error {
	for r, err := range store.ExportRelayState(ctx) {
		if err != nil {
			return err
		}
		if err := writeRecord(enc, Kind(r.ImportKind()), r); err != nil {
			return err
		}
	}
	return nil
}

func exportEmbeddingArtifacts(ctx context.Context, enc *Encoder, store any, filter db.ExportFilter) error {
	exporter, ok := store.(db.EmbeddingArtifactExporter)
	if !ok {
		return fmt.Errorf("source cannot export portable embedding artifacts")
	}
	for record, err := range exporter.ExportEmbeddingArtifacts(ctx, filter) {
		if err != nil {
			return err
		}
		if err := writeRecord(enc, KindEmbeddingArtifact, record); err != nil {
			return err
		}
	}
	return nil
}
