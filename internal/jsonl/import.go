package jsonl

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/teammate"
	katauid "go.kenn.io/kata/internal/uid"
)

// Event replay fields became durable wire data in schema v12. Later schema
// changes must preserve and validate them instead of silently minting a new
// content identity during cutover.
const eventReplayFieldsSchemaVersion = 12

// ImportOptions controls optional import behaviors.
type ImportOptions struct {
	// RequireFreshTarget rejects replay if domain state appeared after the CLI
	// observed an uninitialized target.
	RequireFreshTarget bool

	// NewInstance preserves the target's meta.instance_uid (the value db.Open
	// wrote on first open) instead of overwriting it with the source's. The
	// imported events.origin_instance_uid and purge_log.origin_instance_uid
	// columns are NOT rewritten — they preserve the original origins so a
	// future federation loop-detector can tell which events came from the
	// cloned-from instance versus the new local one.
	NewInstance bool

	// AsStandalone creates a fresh, independently owned copy. It preserves
	// content, including timed assignments, and history. It drops federation
	// state (including write leases) and replayable API-token events.
	// Ordinary restore retains those records.
	AsStandalone bool

	// PreserveIssueSyncBindingEnabled is for trusted local schema cutover.
	// External JSONL restores leave sync bindings disabled until re-enabled
	// locally so restored provider config cannot use daemon credentials.
	PreserveIssueSyncBindingEnabled bool

	// MergeProject adds one project-scoped snapshot to an existing database
	// without replacing unrelated state.
	MergeProject bool

	// PreserveExternalRootBindingsEnabled is for trusted local schema cutover.
	// Normal restores pause active bindings until an operator reconfirms them.
	PreserveExternalRootBindingsEnabled bool

	// RequireEnrollmentChoice refuses ordinary restores with active enrollments
	// unless RevokeActiveEnrollments or KeepActiveEnrollments is set.
	RequireEnrollmentChoice bool
	// RevokeActiveEnrollments revokes active enrollments and drops their queued
	// relay deliveries inside the restore transaction.
	RevokeActiveEnrollments bool
	// KeepActiveEnrollments preserves active enrollments when moving hardware.
	KeepActiveEnrollments bool
}

var (
	// ErrEnrollmentChoiceRequired reports missing --revoke-connections or --keep-connections.
	ErrEnrollmentChoiceRequired = errors.New("enrollment restore choice required")
	// ErrEnrollmentOptionInvalid reports an invalid combination of enrollment restore flags.
	ErrEnrollmentOptionInvalid = errors.New("invalid enrollment restore options")
)

// Import reads JSONL records from r and inserts them into store.
func Import(ctx context.Context, r io.Reader, store db.Storage) error {
	return ImportWithOptions(ctx, r, store, ImportOptions{})
}

// ImportWithOptions decodes the JSONL stream, normalizes every source version
// to the current shape in memory (cutover reshaping + version fills), maps
// each envelope to a backend-neutral db.ImportRecord, and replays them
// atomically via store.ImportReplay. ImportWithOptions itself holds no SQL or
// transaction state — the entire atomic insert lives in db.ImportReplay.
func ImportWithOptions(ctx context.Context, r io.Reader, store db.Storage, opts ImportOptions) error {
	if opts.RevokeActiveEnrollments && opts.KeepActiveEnrollments {
		return fmt.Errorf("%w: --revoke-connections cannot be combined with --keep-connections", ErrEnrollmentOptionInvalid)
	}
	if (opts.RevokeActiveEnrollments || opts.KeepActiveEnrollments) && (opts.AsStandalone || opts.MergeProject) {
		return fmt.Errorf("%w: --revoke-connections and --keep-connections apply only to ordinary restores", ErrEnrollmentOptionInvalid)
	}
	if opts.AsStandalone {
		if opts.MergeProject || opts.PreserveIssueSyncBindingEnabled || opts.PreserveExternalRootBindingsEnabled {
			return fmt.Errorf("standalone copy cannot merge projects or preserve enabled external bindings")
		}
		opts.RequireFreshTarget = true
		opts.NewInstance = true
	}
	if opts.MergeProject && (opts.RequireFreshTarget || opts.NewInstance) {
		return fmt.Errorf("project merge cannot use fresh-target or new-instance restore options")
	}
	recs, exportVersion, err := decodeImportRecords(ctx, r, store.InstanceUID(), opts.AsStandalone)
	if err != nil {
		return err
	}
	recs, err = applyEnrollmentRestorePolicy(recs, opts)
	if err != nil {
		return err
	}
	return store.ImportReplay(ctx, recs, db.ImportOptions{
		RequireFreshTarget:                  opts.RequireFreshTarget,
		NewInstance:                         opts.NewInstance,
		DedupeLegacyActivePendingClaims:     exportVersion < 12,
		RecomputeEventContentHash:           exportVersion < eventReplayFieldsSchemaVersion,
		PreserveIssueSyncBindingEnabled:     opts.PreserveIssueSyncBindingEnabled,
		PreserveExternalRootBindingsEnabled: opts.PreserveExternalRootBindingsEnabled,
		MergeProject:                        opts.MergeProject,
	})
}

func decodeImportRecords(ctx context.Context, r io.Reader, localInstanceUID string, asStandalone bool) ([]db.ImportRecord, int, error) {
	envs, err := NewDecoder(r).ReadAll(ctx)
	if err != nil {
		return nil, 0, err
	}
	exportVersion, err := validateExportVersion(envs)
	if err != nil {
		return nil, 0, err
	}
	if exportVersion < 8 {
		if err := applyCutoverV7toV8(envs); err != nil {
			return nil, 0, err
		}
	}
	projectUIDByID, err := collectProjectUIDs(envs)
	if err != nil {
		return nil, 0, err
	}
	recs, err := convertEnvelopes(envs, exportVersion, localInstanceUID, projectUIDByID, asStandalone)
	return recs, exportVersion, err
}

func convertEnvelopes(envs []Envelope, exportVersion int, localInstanceUID string, projectUIDByID map[int64]string, asStandalone bool) ([]db.ImportRecord, error) {
	recs := make([]db.ImportRecord, 0, len(envs))
	var pendingResetMappings []*db.FederationResetImportMappingExport
	for i, env := range envs {
		rec, err := toImportRecord(env, exportVersion, localInstanceUID, projectUIDByID)
		if err != nil {
			return nil, err
		}
		// Clear the payload from the input envs slice after decoding to reduce peak memory.
		envs[i].Data = nil
		if asStandalone {
			switch record := rec.(type) {
			case *db.FederationBindingExport, *db.FederationSyncStatusExport,
				*db.FederationQuarantineExport, *db.FederationEnrollmentExport,
				*db.IssueClaimExport, *db.PendingClaimRequestExport,
				*db.RootKeyPin, *db.AttributionReceipt, *db.EntityProvenance,
				*db.RelayOutboxExport, *db.RelayInboxExport, *db.RelayCursorExport,
				*db.MCPEventSubscriptionExport:
				continue
			case *db.FederationResetImportMappingExport:
				pendingResetMappings = append(pendingResetMappings, record)
				continue
			case *db.MetaKV:
				if db.IsFederationLocalMetaKey(record.Key) ||
					record.Key == db.MetaKeyMCPEventsKeyCheck ||
					strings.HasPrefix(record.Key, db.RootKeyTransitionMetadataPrefix) ||
					strings.HasPrefix(record.Key, db.RelayResetMetadataPrefix) ||
					strings.HasPrefix(record.Key, db.RelayResetSupersededMetadataPrefix) ||
					strings.HasPrefix(record.Key, db.RelayResetBootstrapMetadataPrefix) ||
					strings.HasPrefix(record.Key, db.AttributionUIResetMetadataPrefix) ||
					strings.HasPrefix(record.Key, db.ProjectStreamResetMetadataPrefix) ||
					strings.HasPrefix(record.Key, db.PendingCreationMetadataPrefix) {
					continue
				}
			case *db.EventExport:
				// Restore rebuilds token authority from these events. Omitting
				// the projection alone would resurrect it on the next restore.
				if record.Type == "token.created" || record.Type == "token.revoked" {
					continue
				}
			}
		}
		recs = append(recs, rec)
	}
	if len(pendingResetMappings) > 0 {
		var err error
		recs, err = resolveStandaloneResetImportMappings(recs, pendingResetMappings)
		if err != nil {
			return nil, err
		}
	}
	return recs, nil
}

// resolveStandaloneResetImportMappings resolves saved mid-reset import
// mappings against the issues, comments, links, and labels present in a
// standalone import and discards mappings whose targets are absent.
func resolveStandaloneResetImportMappings(
	recs []db.ImportRecord,
	pending []*db.FederationResetImportMappingExport,
) ([]db.ImportRecord, error) {
	type issueKey struct {
		projectID int64
		uid       string
	}
	type commentKey struct {
		issueID int64
		uid     string
	}
	type linkKey struct {
		linkType string
		fromUID  string
		toUID    string
	}
	type labelKey struct {
		issueID int64
		label   string
	}
	type mappingKey struct {
		source     string
		externalID string
		objectType string
		projectID  int64
	}

	issues := make(map[issueKey]int64)
	issueUIDByID := make(map[int64]string)
	comments := make(map[commentKey]int64)
	labels := make(map[labelKey]struct{})
	var linkRecs []*db.LinkExport
	existingMappings := make(map[mappingKey]struct{})
	var maxMappingID int64
	insertAt := len(recs)
	foundInsertAnchor := false

	for idx, rec := range recs {
		switch r := rec.(type) {
		case *db.IssueExport:
			issues[issueKey{projectID: r.ProjectID, uid: r.UID}] = r.ID
			issueUIDByID[r.ID] = r.UID
			insertAt = idx + 1
			foundInsertAnchor = true
		case *db.CommentExport:
			comments[commentKey{issueID: r.IssueID, uid: r.UID}] = r.ID
			insertAt = idx + 1
			foundInsertAnchor = true
		case *db.IssueLabelExport:
			labels[labelKey{issueID: r.IssueID, label: r.Label}] = struct{}{}
			insertAt = idx + 1
			foundInsertAnchor = true
		case *db.LinkExport:
			linkRecs = append(linkRecs, r)
			insertAt = idx + 1
			foundInsertAnchor = true
		case *db.ImportMappingExport:
			existingMappings[mappingKey{
				source:     r.Source,
				externalID: r.ExternalID,
				objectType: r.ObjectType,
				projectID:  r.ProjectID,
			}] = struct{}{}
			if r.ID > maxMappingID {
				maxMappingID = r.ID
			}
			insertAt = idx + 1
			foundInsertAnchor = true
		case *db.SequenceExport:
			if r.Name == "import_mappings" && r.Seq > maxMappingID {
				maxMappingID = r.Seq
			}
		}
	}
	if !foundInsertAnchor {
		insertAt = len(recs)
	}

	links := make(map[linkKey]int64, len(linkRecs))
	for _, link := range linkRecs {
		fromUID := link.FromIssueUID
		if fromUID == "" {
			fromUID = issueUIDByID[link.FromIssueID]
		}
		toUID := link.ToIssueUID
		if toUID == "" {
			toUID = issueUIDByID[link.ToIssueID]
		}
		if fromUID == "" || toUID == "" {
			continue
		}
		key := linkKey{linkType: link.Type, fromUID: fromUID, toUID: toUID}
		if prev, exists := links[key]; !exists || link.ID < prev {
			links[key] = link.ID
		}
	}

	var resolved []db.ImportRecord
	for _, m := range pending {
		if m == nil {
			return nil, fmt.Errorf("nil federation reset import mapping")
		}
		if err := db.ValidateFederationResetImportMappingExport(*m); err != nil {
			return nil, err
		}
		issueID, ok := issues[issueKey{projectID: m.OwnerProjectID, uid: m.IssueUID}]
		if !ok {
			continue
		}
		var commentID, linkID *int64
		var label *string
		switch m.ObjectType {
		case "issue":
		case "comment":
			id, ok := comments[commentKey{issueID: issueID, uid: *m.CommentUID}]
			if !ok {
				continue
			}
			commentID = &id
		case "link":
			id, ok := links[linkKey{linkType: *m.LinkType, fromUID: *m.LinkFromUID, toUID: *m.LinkToUID}]
			if !ok && *m.LinkType == "related" {
				id, ok = links[linkKey{linkType: *m.LinkType, fromUID: *m.LinkToUID, toUID: *m.LinkFromUID}]
			}
			if !ok {
				continue
			}
			linkID = &id
		case "label":
			if _, ok := labels[labelKey{issueID: issueID, label: *m.Label}]; !ok {
				continue
			}
			lbl := *m.Label
			label = &lbl
		default:
			continue
		}

		mk := mappingKey{
			source:     m.Source,
			externalID: m.ExternalID,
			objectType: m.ObjectType,
			projectID:  m.OwnerProjectID,
		}
		if _, exists := existingMappings[mk]; exists {
			continue
		}
		existingMappings[mk] = struct{}{}

		var sourceSnapshot *db.SourceSnapshot
		if m.SourceSnapshot != nil && strings.TrimSpace(*m.SourceSnapshot) != "" {
			var snap db.SourceSnapshot
			if err := json.Unmarshal([]byte(*m.SourceSnapshot), &snap); err != nil {
				return nil, fmt.Errorf("decode reset import mapping source_snapshot: %w", err)
			}
			sourceSnapshot = &snap
		}

		maxMappingID++
		id := issueID
		resolved = append(resolved, &db.ImportMappingExport{
			ID:              maxMappingID,
			Source:          m.Source,
			ExternalID:      m.ExternalID,
			ObjectType:      m.ObjectType,
			ProjectID:       m.OwnerProjectID,
			IssueID:         &id,
			CommentID:       commentID,
			LinkID:          linkID,
			Label:           label,
			SourceSnapshot:  sourceSnapshot,
			SourceUpdatedAt: m.SourceUpdatedAt,
			ImportedAt:      m.ImportedAt,
		})
	}
	if len(resolved) == 0 {
		return recs, nil
	}
	return slices.Insert(recs, insertAt, resolved...), nil
}

// ValidateBackup decodes and validates a JSONL backup stream without mutating
// any database.
func ValidateBackup(ctx context.Context, r io.Reader, localInstanceUID string) error {
	recs, _, err := decodeImportRecords(ctx, r, localInstanceUID, false)
	if err != nil {
		return err
	}
	return db.ValidateImportRecords(recs)
}

func applyEnrollmentRestorePolicy(recs []db.ImportRecord, opts ImportOptions) ([]db.ImportRecord, error) {
	if opts.AsStandalone || opts.MergeProject {
		return recs, nil
	}
	var active []*db.FederationEnrollmentExport
	for _, rec := range recs {
		if e, ok := rec.(*db.FederationEnrollmentExport); ok && (e.RevokedAt == nil || strings.TrimSpace(*e.RevokedAt) == "") {
			active = append(active, e)
		}
	}
	if len(active) == 0 {
		return recs, nil
	}
	if opts.RequireEnrollmentChoice && !opts.RevokeActiveEnrollments && !opts.KeepActiveEnrollments {
		return nil, fmt.Errorf(
			"%w: export contains %d active peer connection(s); choose how to restore them:\n"+
				"  --revoke-connections  this replaces a server that was lost or damaged (revokes every active peer connection before the server answers anyone)\n"+
				"  --keep-connections    moving this server to new hardware with no data loss (keeps active peer connections)",
			ErrEnrollmentChoiceRequired, len(active),
		)
	}
	if !opts.RevokeActiveEnrollments {
		return recs, nil
	}
	now := time.Now().UTC().Format(db.EventTimestampFormat)
	revokedBindings := map[string]struct{}{}
	for _, e := range active {
		ts := now
		e.RevokedAt, e.UpdatedAt = &ts, now
		if e.RelayBindingUID != nil && *e.RelayBindingUID != "" {
			revokedBindings[*e.RelayBindingUID] = struct{}{}
		}
	}
	if len(revokedBindings) == 0 {
		return recs, nil
	}
	filtered := recs[:0]
	for _, rec := range recs {
		bindingUID := ""
		switch r := rec.(type) {
		case *db.RelayOutboxExport:
			bindingUID = r.BindingUID
		case *db.RelayInboxExport:
			bindingUID = r.BindingUID
		case *db.RelayCursorExport:
			bindingUID = r.BindingUID
		}
		if _, drop := revokedBindings[bindingUID]; !drop {
			filtered = append(filtered, rec)
		}
	}
	return filtered, nil
}

// projectImport embeds the current-shape ProjectExport and adds the legacy
// `identity` field still consumed by the pre-v2 UID fill. Every other kind
// decodes straight into its export struct; unrecognized historical fields are
// silently ignored by the decoder.
type projectImport struct {
	db.ProjectExport
	Identity string `json:"identity,omitempty"`
	// NextIssueNumber was the legacy per-project counter; pre-v8 envelopes
	// carry it but the field is decoded-and-ignored at insert time.
	NextIssueNumber int64 `json:"next_issue_number,omitzero"`
}

// issueImport embeds the current-shape IssueExport and adds the legacy
// `number` field still consumed by the pre-v2 UID fill.
type issueImport struct {
	db.IssueExport
	Number int64 `json:"number,omitzero"`
}

type legacyGitHubSyncBindingImport struct {
	ID              int64   `json:"id"`
	ProjectID       int64   `json:"project_id"`
	SourceKey       string  `json:"source_key"`
	Host            string  `json:"host"`
	Owner           string  `json:"owner"`
	Repo            string  `json:"repo"`
	RepoNodeID      string  `json:"repo_node_id"`
	RepoID          int64   `json:"repo_id"`
	Enabled         bool    `json:"enabled"`
	IntervalSeconds int     `json:"interval_seconds"`
	LastCursorAt    *string `json:"last_cursor_at,omitempty"`
	CreatedAt       string  `json:"created_at"`
	UpdatedAt       string  `json:"updated_at"`
}

// eventImport embeds EventExport and adds the legacy `project_identity` field
// that v7-and-below sources carried. It is decoded so the JSON parses, but the
// importer reads only the current-shape `project_name` field.
type eventImport struct {
	db.EventExport
	LegacyProjectName string `json:"project_identity,omitempty"`
	// IssueNumber is the legacy per-project counter snapshot, dropped at v8+.
	IssueNumber *int64 `json:"issue_number,omitempty"`
}

// purgeLogImport mirrors eventImport for purge_log.
type purgeLogImport struct {
	db.PurgeLogExport
	LegacyProjectName string `json:"project_identity,omitempty"`
	IssueNumber       int64  `json:"issue_number,omitzero"`
}

// collectProjectUIDs walks the envelope stream once and returns a project_id
// -> project_uid map. Only project envelopes contribute. Used by the pre-v13
// event content-hash backfill so the content-hash input matches what would
// have been computed against the source DB.
func collectProjectUIDs(envs []Envelope) (map[int64]string, error) {
	m := map[int64]string{}
	for _, env := range envs {
		if env.Kind != KindProject {
			continue
		}
		var p projectImport
		if err := decodeData(env, &p); err != nil {
			return nil, err
		}
		// pre-v2 sources have no UID; the per-record fillProjectUID below
		// derives one in toImportRecord, but for the pre-v12 content-hash
		// backfill we need the (id, uid) pair before the event records run.
		// Re-do the fill here so the map is complete.
		if p.UID == "" {
			t, err := parseExportTime(p.CreatedAt)
			if err != nil {
				return nil, fmt.Errorf("fill project uid for content-hash map: %w", err)
			}
			uid, err := katauid.FromStableSeed([]byte(fmt.Sprintf("project:%d:%s", p.ID, p.Identity)), t)
			if err != nil {
				return nil, fmt.Errorf("fill project uid for content-hash map: %w", err)
			}
			p.UID = uid
		}
		m[p.ID] = p.UID
	}
	return m, nil
}

func toImportRecord(env Envelope, exportVersion int, localInstanceUID string, projectUIDByID map[int64]string) (db.ImportRecord, error) {
	switch env.Kind {
	case KindEmbeddingArtifact:
		var record db.EmbeddingArtifactExport
		if err := decodeData(env, &record); err != nil {
			return nil, err
		}
		return &record, nil
	case KindRootKey:
		var record db.RootKeyPin
		if err := decodeData(env, &record); err != nil {
			return nil, err
		}
		return &record, nil
	case KindEventProvenance:
		var record db.AttributionReceipt
		if err := decodeData(env, &record); err != nil {
			return nil, err
		}
		return &record, nil
	case KindEntityProvenance:
		var record db.EntityProvenance
		if err := decodeData(env, &record); err != nil {
			return nil, err
		}
		return &record, nil
	case KindTeam:
		var record db.Team
		if err := decodeData(env, &record); err != nil {
			return nil, err
		}
		return &record, nil
	case KindTeamMembership:
		var record db.TeamMembership
		if err := decodeData(env, &record); err != nil {
			return nil, err
		}
		return &record, nil
	case KindProjectCronAccessPolicy:
		record, err := db.DecodeCronAccessBackupRecord(env.Data)
		if err != nil {
			return nil, fmt.Errorf("decode %s data: %w", env.Kind, err)
		}
		return &record, nil
	case KindProjectAccessPolicy:
		var record db.ProjectAccessPolicy
		if err := decodeData(env, &record); err != nil {
			return nil, err
		}
		return &record, nil
	case KindMeta:
		var rec metaRecord
		if err := decodeData(env, &rec); err != nil {
			return nil, err
		}
		m := db.MetaKV{Key: rec.Key, Value: rec.Value}
		return &m, nil
	case KindProject:
		var rec projectImport
		if err := decodeData(env, &rec); err != nil {
			return nil, err
		}
		if err := normalizeProjectTimes(&rec.ProjectExport); err != nil {
			return nil, err
		}
		if err := fillProjectUID(&rec, exportVersion); err != nil {
			return nil, err
		}
		p := rec.ProjectExport
		return &p, nil
	case KindProjectAlias:
		var rec db.AliasExport
		if err := decodeData(env, &rec); err != nil {
			return nil, err
		}
		if err := normalizeAliasTimes(&rec); err != nil {
			return nil, err
		}
		return &rec, nil
	case KindIssueSyncBinding:
		var rec db.IssueSyncBindingExport
		if err := decodeData(env, &rec); err != nil {
			return nil, err
		}
		if err := normalizeIssueSyncBindingTimes(&rec); err != nil {
			return nil, err
		}
		return &rec, nil
	case KindGitHubSyncBinding:
		rec, err := decodeLegacyGitHubSyncBinding(env)
		if err != nil {
			return nil, err
		}
		if err := normalizeIssueSyncBindingTimes(&rec); err != nil {
			return nil, err
		}
		return &rec, nil
	case KindIssueSyncStatus:
		var rec db.IssueSyncStatusExport
		if err := decodeData(env, &rec); err != nil {
			return nil, err
		}
		if err := normalizeIssueSyncStatusTimes(&rec); err != nil {
			return nil, err
		}
		return &rec, nil
	case KindGitHubSyncStatus:
		var rec db.IssueSyncStatusExport
		if err := decodeData(env, &rec); err != nil {
			return nil, err
		}
		if err := normalizeIssueSyncStatusTimes(&rec); err != nil {
			return nil, err
		}
		return &rec, nil
	case KindRecurrence:
		var rec db.RecurrenceExport
		if err := decodeData(env, &rec); err != nil {
			return nil, err
		}
		if err := normalizeRecurrenceTimes(&rec); err != nil {
			return nil, err
		}
		return &rec, nil
	case KindIssue:
		var rec issueImport
		if err := decodeData(env, &rec); err != nil {
			return nil, err
		}
		if err := normalizeIssueTimes(&rec.IssueExport); err != nil {
			return nil, err
		}
		if err := fillIssueUID(&rec, exportVersion); err != nil {
			return nil, err
		}
		i := rec.IssueExport
		return &i, nil
	case KindIssueEmbedding:
		var rec db.IssueEmbeddingExport
		if err := decodeData(env, &rec); err != nil {
			return nil, err
		}
		return &rec, nil
	case KindComment:
		var rec db.CommentExport
		if err := decodeData(env, &rec); err != nil {
			return nil, err
		}
		if err := normalizeCommentTimes(&rec); err != nil {
			return nil, err
		}
		if err := teammate.Validate(rec.Teammate); err != nil {
			return nil, err
		}
		if err := fillCommentUID(&rec); err != nil {
			return nil, err
		}
		return &rec, nil
	case KindIssueLabel:
		var rec db.IssueLabelExport
		if err := decodeData(env, &rec); err != nil {
			return nil, err
		}
		if err := normalizeIssueLabelTimes(&rec); err != nil {
			return nil, err
		}
		return &rec, nil
	case KindLink:
		var rec db.LinkExport
		if err := decodeData(env, &rec); err != nil {
			return nil, err
		}
		if err := normalizeLinkTimes(&rec); err != nil {
			return nil, err
		}
		return &rec, nil
	case KindImportMapping:
		var rec db.ImportMappingExport
		if err := decodeData(env, &rec); err != nil {
			return nil, err
		}
		if err := normalizeImportMappingTimes(&rec); err != nil {
			return nil, err
		}
		return &rec, nil
	case KindExternalFieldMapping:
		var rec db.ExternalFieldMappingExport
		if err := decodeData(env, &rec); err != nil {
			return nil, err
		}
		return &rec, nil
	case KindExternalRootBinding:
		var rec db.ExternalRootBindingExport
		if err := decodeData(env, &rec); err != nil {
			return nil, err
		}
		return &rec, nil
	case KindExternalFieldState:
		var rec db.ExternalFieldStateExport
		if err := decodeData(env, &rec); err != nil {
			return nil, err
		}
		return &rec, nil
	case KindFederationBinding:
		var rec db.FederationBindingExport
		if err := decodeData(env, &rec); err != nil {
			return nil, err
		}
		if err := normalizeFederationBindingTimes(&rec); err != nil {
			return nil, err
		}
		return &rec, nil
	case KindFederationSyncStatus:
		var rec db.FederationSyncStatusExport
		if err := decodeData(env, &rec); err != nil {
			return nil, err
		}
		if err := normalizeFederationSyncStatusTimes(&rec); err != nil {
			return nil, err
		}
		return &rec, nil
	case KindFederationQuarantine:
		var rec db.FederationQuarantineExport
		if err := decodeData(env, &rec); err != nil {
			return nil, err
		}
		if err := normalizeFederationQuarantineTimes(&rec); err != nil {
			return nil, err
		}
		return &rec, nil
	case KindRelayOutbox:
		var r db.RelayOutboxExport
		if err := decodeData(env, &r); err != nil {
			return nil, err
		}
		return &r, nil
	case KindRelayInbox:
		var r db.RelayInboxExport
		if err := decodeData(env, &r); err != nil {
			return nil, err
		}
		return &r, nil
	case KindRelayCursors:
		var r db.RelayCursorExport
		if err := decodeData(env, &r); err != nil {
			return nil, err
		}
		return &r, nil

	case KindFederationEnrollment:
		var rec db.FederationEnrollmentExport
		if err := decodeData(env, &rec); err != nil {
			return nil, err
		}
		if err := normalizeFederationEnrollmentTimes(&rec); err != nil {
			return nil, err
		}
		return &rec, nil
	case KindIssueClaim:
		var rec db.IssueClaimExport
		if err := decodeData(env, &rec); err != nil {
			return nil, err
		}
		if err := normalizeIssueClaimTimes(&rec); err != nil {
			return nil, err
		}
		return &rec, nil
	case KindPendingClaimRequest:
		var rec db.PendingClaimRequestExport
		if err := decodeData(env, &rec); err != nil {
			return nil, err
		}
		if err := normalizePendingClaimRequestTimes(&rec); err != nil {
			return nil, err
		}
		if exportVersion < 57 && rec.LastAttemptAt != nil && rec.RejectedAt == nil && rec.ResolvedAt == nil {
			rec.AcceptedUpstream = true
		}
		if exportVersion < 58 && rec.RejectedAt == nil && rec.ResolvedAt == nil {
			stamp := time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
			reason := "set aside at upgrade"
			rec.RejectedAt, rec.LastAttemptAt, rec.LastError = &stamp, &stamp, &reason
		}
		return &rec, nil
	case KindCronJob:
		var rec db.CronJobExport
		if err := json.Unmarshal(env.Data, &rec, json.RejectUnknownMembers(true)); err != nil {
			return nil, err
		}
		return &rec, nil
	case KindCronWorkflow:
		var rec db.CronWorkflowExport
		if err := json.Unmarshal(env.Data, &rec, json.RejectUnknownMembers(true)); err != nil {
			return nil, err
		}
		return &rec, nil
	case KindMCPEventSubscription:
		var rec db.MCPEventSubscriptionExport
		if err := json.Unmarshal(env.Data, &rec, json.RejectUnknownMembers(true)); err != nil {
			return nil, err
		}
		return &rec, nil
	case KindFederationResetImportMapping:
		var rec db.FederationResetImportMappingExport
		if err := json.Unmarshal(env.Data, &rec, json.RejectUnknownMembers(true)); err != nil {
			return nil, err
		}
		return &rec, nil
	case KindCronRun:
		var rec db.CronRunExport
		if err := json.Unmarshal(env.Data, &rec, json.RejectUnknownMembers(true)); err != nil {
			return nil, err
		}
		return &rec, nil
	case KindEvent:
		var rec eventImport
		if err := decodeData(env, &rec); err != nil {
			return nil, err
		}
		if rec.ProjectName == "" && rec.LegacyProjectName != "" {
			rec.ProjectName = rec.LegacyProjectName
		}
		// Normalize the wire timestamp BEFORE content-hash computation so a
		// Go-stringified timestamp at any export version flows through the
		// same RFC3339-millis form the hash was originally computed against.
		// At the current schema, this means a pre-normalized supplied hash
		// will mismatch the recomputed one and be rejected with a
		// content_hash error.
		if err := normalizeEventTimes(&rec.EventExport); err != nil {
			return nil, err
		}
		if err := fillEventV3Identity(&rec.EventExport, exportVersion, localInstanceUID); err != nil {
			return nil, err
		}
		if err := fillEventV11ReplayFields(&rec.EventExport, exportVersion, projectUIDByID); err != nil {
			return nil, err
		}
		if rec.ProjectUID == "" {
			rec.ProjectUID = projectUIDByID[rec.ProjectID]
		}
		e := rec.EventExport
		return &e, nil
	case KindPurgeLog:
		var rec purgeLogImport
		if err := decodeData(env, &rec); err != nil {
			return nil, err
		}
		if rec.ProjectName == "" && rec.LegacyProjectName != "" {
			rec.ProjectName = rec.LegacyProjectName
		}
		if err := normalizePurgeLogTimes(&rec.PurgeLogExport); err != nil {
			return nil, err
		}
		if err := fillPurgeLogV3Identity(&rec.PurgeLogExport, exportVersion, localInstanceUID); err != nil {
			return nil, err
		}
		pl := rec.PurgeLogExport
		return &pl, nil
	case KindProjectPurgeLog:
		var rec db.ProjectPurgeLogExport
		if err := decodeData(env, &rec); err != nil {
			return nil, err
		}
		if err := normalizeProjectPurgeLogTimes(&rec); err != nil {
			return nil, err
		}
		return &rec, nil
	case KindSQLiteSequence:
		var rec db.SequenceExport
		if err := decodeData(env, &rec); err != nil {
			return nil, err
		}
		return &rec, nil
	default:
		return nil, fmt.Errorf("import %s: unsupported kind", env.Kind)
	}
}

func validateExportVersion(envs []Envelope) (int, error) {
	var rec metaRecord
	if err := decodeData(envs[0], &rec); err != nil {
		return 0, err
	}
	version, err := strconv.Atoi(rec.Value)
	if err != nil {
		return 0, fmt.Errorf("invalid export_version %q: %w", rec.Value, err)
	}
	if version > db.CurrentSchemaVersion() {
		return 0, fmt.Errorf("unsupported export_version %d for current schema version %d", version, db.CurrentSchemaVersion())
	}
	if version < 1 {
		return 0, fmt.Errorf("invalid export_version %d", version)
	}
	return version, nil
}

func decodeData(env Envelope, dst any) error {
	if err := json.Unmarshal(env.Data, dst); err != nil {
		return fmt.Errorf("decode %s data: %w", env.Kind, err)
	}
	return nil
}

func decodeLegacyGitHubSyncBinding(env Envelope) (db.IssueSyncBindingExport, error) {
	var old legacyGitHubSyncBindingImport
	if err := decodeData(env, &old); err != nil {
		return db.IssueSyncBindingExport{}, err
	}
	config, err := json.Marshal(map[string]any{
		"host":    old.Host,
		"owner":   old.Owner,
		"repo":    old.Repo,
		"repo_id": old.RepoID,
	}, json.Deterministic(true))
	if err != nil {
		return db.IssueSyncBindingExport{}, fmt.Errorf("encode legacy github sync config: %w", err)
	}
	return db.IssueSyncBindingExport{
		ID:              old.ID,
		ProjectID:       old.ProjectID,
		Provider:        "github",
		SourceKey:       old.SourceKey,
		RemoteID:        old.RepoNodeID,
		DisplayName:     old.Owner + "/" + old.Repo,
		Config:          config,
		Enabled:         old.Enabled,
		IntervalSeconds: old.IntervalSeconds,
		LastCursorAt:    old.LastCursorAt,
		CreatedAt:       old.CreatedAt,
		UpdatedAt:       old.UpdatedAt,
	}, nil
}

func fillProjectUID(rec *projectImport, exportVersion int) error {
	if exportVersion >= 2 || rec.UID != "" {
		return nil
	}
	t, err := parseExportTime(rec.CreatedAt)
	if err != nil {
		return fmt.Errorf("fill project uid: %w", err)
	}
	uid, err := katauid.FromStableSeed([]byte(fmt.Sprintf("project:%d:%s", rec.ID, rec.Identity)), t)
	if err != nil {
		return fmt.Errorf("fill project uid: %w", err)
	}
	rec.UID = uid
	return nil
}

func fillIssueUID(rec *issueImport, exportVersion int) error {
	if exportVersion >= 2 || rec.UID != "" {
		return nil
	}
	t, err := parseExportTime(rec.CreatedAt)
	if err != nil {
		return fmt.Errorf("fill issue uid: %w", err)
	}
	uid, err := katauid.FromStableSeed([]byte(fmt.Sprintf("issue:%d:%d", rec.ProjectID, rec.Number)), t)
	if err != nil {
		return fmt.Errorf("fill issue uid: %w", err)
	}
	rec.UID = uid
	return nil
}

func fillCommentUID(rec *db.CommentExport) error {
	if rec.UID != "" {
		if !katauid.Valid(rec.UID) {
			return fmt.Errorf("invalid comment uid %q", rec.UID)
		}
		return nil
	}
	t, err := parseExportTime(rec.CreatedAt)
	if err != nil {
		return fmt.Errorf("fill comment uid: %w", err)
	}
	uid, err := katauid.FromStableSeed(
		[]byte(fmt.Sprintf("comment:%d:%d:%s:%s:%s", rec.IssueID, rec.ID, rec.Author, rec.Body, rec.CreatedAt)),
		t,
	)
	if err != nil {
		return fmt.Errorf("fill comment uid: %w", err)
	}
	rec.UID = uid
	return nil
}

// fillEventV3Identity backfills events.uid + events.origin_instance_uid for
// pre-v3 sources per spec §5.3. The event UID is deterministic across reruns
// (FromStableSeed of project_id+id+created_at). The origin_instance_uid is the
// destination's local instance UID — intentionally non-deterministic across
// reruns: re-cutover from the same v2 source produces a different LOCAL and
// therefore different origins on every backfilled event. v3+ sources carry
// both fields verbatim.
func fillEventV3Identity(rec *db.EventExport, exportVersion int, localInstanceUID string) error {
	if exportVersion >= 3 {
		return nil
	}
	if rec.UID == "" {
		t, err := parseExportTime(rec.CreatedAt)
		if err != nil {
			return fmt.Errorf("fill event uid: %w", err)
		}
		uid, err := katauid.FromStableSeed([]byte(fmt.Sprintf("event:%d:%d", rec.ProjectID, rec.ID)), t)
		if err != nil {
			return fmt.Errorf("fill event uid: %w", err)
		}
		rec.UID = uid
	}
	if rec.OriginInstanceUID == "" {
		rec.OriginInstanceUID = localInstanceUID
	}
	return nil
}

// fillEventV11ReplayFields populates HLC + content_hash on pre-v12 sources,
// and validates them on v12-and-later sources. The content-hash backfill
// uses the project_uid lookup map collected ahead of time from the project
// envelopes (the project may not yet exist in the target DB at this point).
func fillEventV11ReplayFields(rec *db.EventExport, exportVersion int, projectUIDByID map[int64]string) error {
	if exportVersion >= eventReplayFieldsSchemaVersion {
		if rec.HLCPhysicalMS <= 0 {
			return fmt.Errorf("event %d missing hlc_physical_ms", rec.ID)
		}
		if rec.HLCCounter < 0 {
			return fmt.Errorf("event %d has negative hlc_counter", rec.ID)
		}
		if !validContentHash(rec.ContentHash) {
			return fmt.Errorf("event %d invalid content_hash %q", rec.ID, rec.ContentHash)
		}
		// Re-verify content_hash against the (post-normalized) record. A
		// supplied hash that was computed against a pre-normalized
		// timestamp (Go's stringified time.Time) won't match the
		// canonical RFC3339-millis form normalizeEventTimes rewrote into
		// the record, so the mismatch surfaces here as a refusal rather
		// than letting subtly-divergent rows land in the events table.
		projectUID, ok := projectUIDByID[rec.ProjectID]
		if !ok {
			return fmt.Errorf("verify event content_hash: project %d not found in import stream", rec.ProjectID)
		}
		recomputed, err := db.EventContentHash(db.EventHashInput{
			UID:               rec.UID,
			OriginInstanceUID: rec.OriginInstanceUID,
			ProjectUID:        projectUID,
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
			return fmt.Errorf("verify event content_hash: %w", err)
		}
		if recomputed != rec.ContentHash {
			return fmt.Errorf("event %d content_hash mismatch (supplied %s, recomputed %s)", rec.ID, rec.ContentHash, recomputed)
		}
		return nil
	}
	t, err := parseExportTime(rec.CreatedAt)
	if err != nil {
		return fmt.Errorf("fill event replay fields: %w", err)
	}
	if exportVersion >= 12 {
		if rec.HLCPhysicalMS <= 0 {
			return fmt.Errorf("event %d missing hlc_physical_ms", rec.ID)
		}
		if rec.HLCCounter < 0 {
			return fmt.Errorf("event %d has negative hlc_counter", rec.ID)
		}
	} else {
		if rec.HLCPhysicalMS <= 0 {
			rec.HLCPhysicalMS = t.UTC().UnixMilli()
			rec.HLCCounter = rec.ID
		} else if rec.HLCCounter < 0 {
			return fmt.Errorf("event %d has negative hlc_counter", rec.ID)
		}
	}
	projectUID, ok := projectUIDByID[rec.ProjectID]
	if !ok {
		return fmt.Errorf("fill event replay fields: project %d not found in import stream", rec.ProjectID)
	}
	hash, err := db.EventContentHash(db.EventHashInput{
		UID:               rec.UID,
		OriginInstanceUID: rec.OriginInstanceUID,
		ProjectUID:        projectUID,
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
		return fmt.Errorf("fill event content hash: %w", err)
	}
	rec.ContentHash = hash
	return nil
}

func validContentHash(s string) bool {
	if len(s) != 64 {
		return false
	}
	for _, r := range s {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}
	return true
}

// fillPurgeLogV3Identity backfills purge_log.uid + purge_log.origin_instance_uid
// for pre-v3 sources per spec §5.3. Mirrors fillEventV3Identity.
func fillPurgeLogV3Identity(rec *db.PurgeLogExport, exportVersion int, localInstanceUID string) error {
	if exportVersion >= 3 {
		return nil
	}
	if rec.UID == "" {
		t, err := parseExportTime(rec.PurgedAt)
		if err != nil {
			return fmt.Errorf("fill purge_log uid: %w", err)
		}
		uid, err := katauid.FromStableSeed([]byte(fmt.Sprintf("purge:%d:%d", rec.ProjectID, rec.ID)), t)
		if err != nil {
			return fmt.Errorf("fill purge_log uid: %w", err)
		}
		rec.UID = uid
	}
	if rec.OriginInstanceUID == "" {
		rec.OriginInstanceUID = localInstanceUID
	}
	return nil
}

func parseExportTime(s string) (time.Time, error) {
	for _, layout := range []string{
		time.RFC3339Nano,
		"2006-01-02 15:04:05.999999999-07:00",
		"2006-01-02 15:04:05",
		// Go's default time.Time stringification (e.g. "2026-05-04 00:21:07 +0000 UTC").
		// Pre-v8 JSONL exports sometimes carry timestamps in this shape; the v7→v8
		// cutover normalizes them through this parser.
		"2006-01-02 15:04:05.999999999 -0700 MST",
		"2006-01-02 15:04:05 -0700 MST",
	} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC(), nil
		}
	}
	return time.Time{}, fmt.Errorf("parse timestamp %q", s)
}

// rfc3339MilliLayout is the canonical wire format for kata timestamps: RFC3339
// with millisecond precision and a literal "Z" zone.
const rfc3339MilliLayout = "2006-01-02T15:04:05.000Z"

// rfc3339NanoFixedLayout is the canonical precision-preserving wire format
// for timestamps observed from external systems.
const rfc3339NanoFixedLayout = "2006-01-02T15:04:05.000000000Z"

// rfc3339MicroFixedLayout is the canonical precision-preserving wire format
// for external timestamps that carry microsecond precision.
const rfc3339MicroFixedLayout = "2006-01-02T15:04:05.000000Z"

// normalizeImportTime rewrites *p to the canonical RFC3339-millis form in
// place. Pre-v8 exports may carry timestamps in Go's default time.Time
// stringification (e.g. "2026-05-04 00:21:07 +0000 UTC"); since these strings
// also flow through to event content_hash inputs, the in-place rewrite must
// happen before any record-derived hash is computed. A nil pointer or empty
// string is left untouched, so callers can pass nullable fields directly.
func normalizeImportTime(field string, p *string) error {
	if p == nil || *p == "" {
		return nil
	}
	t, err := parseExportTime(*p)
	if err != nil {
		return fmt.Errorf("normalize %s: %w", field, err)
	}
	*p = t.UTC().Format(rfc3339MilliLayout)
	return nil
}

func normalizePrecisionImportTime(field string, p *string) error {
	if p == nil || *p == "" {
		return nil
	}
	t, err := parseExportTime(*p)
	if err != nil {
		return fmt.Errorf("normalize %s: %w", field, err)
	}
	utc := t.UTC()
	if *p == utc.Format(rfc3339MilliLayout) ||
		*p == utc.Format(rfc3339MicroFixedLayout) ||
		*p == utc.Format(rfc3339NanoFixedLayout) {
		return nil
	}
	switch nanos := utc.Nanosecond(); {
	case nanos%1e3 != 0:
		*p = utc.Format(rfc3339NanoFixedLayout)
	case nanos%1e6 != 0:
		*p = utc.Format(rfc3339MicroFixedLayout)
	default:
		*p = utc.Format(rfc3339MilliLayout)
	}
	return nil
}

func normalizeProjectTimes(rec *db.ProjectExport) error {
	if err := normalizeImportTime("project.created_at", &rec.CreatedAt); err != nil {
		return err
	}
	return normalizeImportTime("project.deleted_at", rec.DeletedAt)
}

func normalizeAliasTimes(rec *db.AliasExport) error {
	return normalizeImportTime("project_alias.created_at", &rec.CreatedAt)
}

func normalizeIssueSyncBindingTimes(rec *db.IssueSyncBindingExport) error {
	if err := normalizeImportTime("issue_sync_binding.last_cursor_at", rec.LastCursorAt); err != nil {
		return err
	}
	if err := normalizeImportTime("issue_sync_binding.created_at", &rec.CreatedAt); err != nil {
		return err
	}
	return normalizeImportTime("issue_sync_binding.updated_at", &rec.UpdatedAt)
}

func normalizeIssueSyncStatusTimes(rec *db.IssueSyncStatusExport) error {
	if err := normalizeImportTime("issue_sync_status.sync_started_at", rec.SyncStartedAt); err != nil {
		return err
	}
	if err := normalizeImportTime("issue_sync_status.last_attempt_at", rec.LastAttemptAt); err != nil {
		return err
	}
	if err := normalizeImportTime("issue_sync_status.last_success_at", rec.LastSuccessAt); err != nil {
		return err
	}
	return normalizeImportTime("issue_sync_status.last_error_at", rec.LastErrorAt)
}

func normalizeRecurrenceTimes(rec *db.RecurrenceExport) error {
	if err := normalizeImportTime("recurrence.created_at", &rec.CreatedAt); err != nil {
		return err
	}
	if err := normalizeImportTime("recurrence.updated_at", &rec.UpdatedAt); err != nil {
		return err
	}
	return normalizeImportTime("recurrence.deleted_at", rec.DeletedAt)
}

func normalizeIssueTimes(rec *db.IssueExport) error {
	if err := normalizeImportTime("issue.created_at", &rec.CreatedAt); err != nil {
		return err
	}
	if err := normalizeImportTime("issue.updated_at", &rec.UpdatedAt); err != nil {
		return err
	}
	if err := normalizeImportTime("issue.closed_at", rec.ClosedAt); err != nil {
		return err
	}
	if err := normalizeImportTime("issue.assignment_expires_on", rec.AssignmentExpiresOn); err != nil {
		return err
	}
	return normalizeImportTime("issue.deleted_at", rec.DeletedAt)
}

func normalizeCommentTimes(rec *db.CommentExport) error {
	if err := normalizePrecisionImportTime("comment.created_at", &rec.CreatedAt); err != nil {
		return err
	}
	return normalizePrecisionImportTime("comment.edited_at", &rec.EditedAt)
}

func normalizeIssueLabelTimes(rec *db.IssueLabelExport) error {
	return normalizeImportTime("issue_label.created_at", &rec.CreatedAt)
}

func normalizeLinkTimes(rec *db.LinkExport) error {
	return normalizeImportTime("link.created_at", &rec.CreatedAt)
}

func normalizeImportMappingTimes(rec *db.ImportMappingExport) error {
	if err := normalizePrecisionImportTime("import_mapping.source_updated_at", rec.SourceUpdatedAt); err != nil {
		return err
	}
	return normalizeImportTime("import_mapping.imported_at", &rec.ImportedAt)
}

func normalizeFederationBindingTimes(rec *db.FederationBindingExport) error {
	if err := normalizeImportTime("federation_binding.created_at", &rec.CreatedAt); err != nil {
		return err
	}
	if err := normalizeImportTime("federation_binding.updated_at", &rec.UpdatedAt); err != nil {
		return err
	}
	return normalizeImportTime("federation_binding.last_sync_at", rec.LastSyncAt)
}

func normalizeFederationSyncStatusTimes(rec *db.FederationSyncStatusExport) error {
	if err := normalizeImportTime("federation_sync_status.last_pull_started_at", rec.LastPullStartedAt); err != nil {
		return err
	}
	if err := normalizeImportTime("federation_sync_status.last_pull_success_at", rec.LastPullSuccessAt); err != nil {
		return err
	}
	if err := normalizeImportTime("federation_sync_status.last_push_started_at", rec.LastPushStartedAt); err != nil {
		return err
	}
	if err := normalizeImportTime("federation_sync_status.last_push_success_at", rec.LastPushSuccessAt); err != nil {
		return err
	}
	if err := normalizeImportTime("federation_sync_status.last_error_at", rec.LastErrorAt); err != nil {
		return err
	}
	return normalizeImportTime("federation_sync_status.last_reset_at", rec.LastResetAt)
}

func normalizeFederationQuarantineTimes(rec *db.FederationQuarantineExport) error {
	if err := normalizeImportTime("federation_quarantine.created_at", &rec.CreatedAt); err != nil {
		return err
	}
	return normalizeImportTime("federation_quarantine.skipped_at", rec.SkippedAt)
}

func normalizeFederationEnrollmentTimes(rec *db.FederationEnrollmentExport) error {
	if err := normalizeImportTime("federation_enrollment.created_at", &rec.CreatedAt); err != nil {
		return err
	}
	if err := normalizeImportTime("federation_enrollment.updated_at", &rec.UpdatedAt); err != nil {
		return err
	}
	return normalizeImportTime("federation_enrollment.revoked_at", rec.RevokedAt)
}

func normalizeIssueClaimTimes(rec *db.IssueClaimExport) error {
	if err := normalizeImportTime("issue_claim.acquired_at", &rec.AcquiredAt); err != nil {
		return err
	}
	if err := normalizeImportTime("issue_claim.expires_at", rec.ExpiresAt); err != nil {
		return err
	}
	if err := normalizeImportTime("issue_claim.released_at", rec.ReleasedAt); err != nil {
		return err
	}
	return normalizeImportTime("issue_claim.updated_at", &rec.UpdatedAt)
}

func normalizePendingClaimRequestTimes(rec *db.PendingClaimRequestExport) error {
	if err := normalizeImportTime("pending_claim_request.requested_at", &rec.RequestedAt); err != nil {
		return err
	}
	if err := normalizeImportTime("pending_claim_request.last_attempt_at", rec.LastAttemptAt); err != nil {
		return err
	}
	if err := normalizeImportTime("pending_claim_request.rejected_at", rec.RejectedAt); err != nil {
		return err
	}
	return normalizeImportTime("pending_claim_request.resolved_at", rec.ResolvedAt)
}

func normalizeEventTimes(rec *db.EventExport) error {
	return normalizeImportTime("event.created_at", &rec.CreatedAt)
}

func normalizePurgeLogTimes(rec *db.PurgeLogExport) error {
	return normalizeImportTime("purge_log.purged_at", &rec.PurgedAt)
}

func normalizeProjectPurgeLogTimes(rec *db.ProjectPurgeLogExport) error {
	return normalizeImportTime("project_purge_log.purged_at", &rec.PurgedAt)
}
