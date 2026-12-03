package db

import (
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/embedding"
	"go.kenn.io/kata/internal/teammate"
	"go.kenn.io/kata/internal/uid"
)

// ReplayEventProjectName selects the durable name covered by an event's
// content hash. Current-version exports preserve the name recorded when the
// event was emitted; compatibility cutovers deliberately substitute the
// imported projection's current name before recomputing the hash.
func ReplayEventProjectName(event *EventExport, currentName string, recomputeHash bool) (string, error) {
	name := event.ProjectName
	if name == "" || recomputeHash {
		name = currentName
	}
	if err := config.ValidateProjectName(name); err != nil {
		return "", fmt.Errorf("event %d project_name: %w", event.ID, err)
	}
	return name, nil
}

// ValidateImportReplay checks normalized records and the private binding scan
// state retained by trusted cutover before a backend starts its transaction.
// Ordinary restores discard that scan state instead of retaining it.
func ValidateImportReplay(records []ImportRecord, opts ImportOptions) error {
	if err := ValidateImportRecords(records); err != nil {
		return err
	}
	if opts.NewInstance {
		for i, record := range records {
			if meta, ok := record.(*MetaKV); ok && meta.Key == "instance_uid" && !uid.Valid(meta.Value) {
				return fmt.Errorf("import record %d: invalid source instance UID", i)
			}
			binding, ok := record.(*FederationBindingExport)
			if ok && binding.RelayConfig != nil {
				return errors.New("--new-instance cannot restore negotiated relay configuration; use --as-standalone to detach the copy")
			}
		}
	}
	if !opts.PreserveIssueSyncBindingEnabled {
		return nil
	}
	for i, record := range records {
		binding, ok := record.(*IssueSyncBindingExport)
		if !ok || len(binding.Config) == 0 {
			continue
		}
		if _, err := DecodeIssueStatusScan(binding.Config); err != nil {
			return fmt.Errorf("import record %d: %w", i, err)
		}
	}
	return nil
}

// ValidateImportRecords checks the normalized replay union before a backend
// opens a transaction. A malformed envelope therefore cannot partially mutate
// either storage implementation. It rejects missing or unsupported record
// payloads, malformed comment and event entries, and inconsistent mappings.
func ValidateImportRecords(records []ImportRecord) error {
	for i, record := range records {
		if err := validateImportRecord(record); err != nil {
			return fmt.Errorf("import record %d: %w", i, err)
		}
	}
	if err := validateSpokeNameReplay(records); err != nil {
		return err
	}
	if err := validateImportCommentUIDIdentities(records); err != nil {
		return err
	}
	if err := validateCronImportEvents(records); err != nil {
		return err
	}
	if err := validateCronImportReferences(records); err != nil {
		return err
	}
	if err := validateReplayExternalFieldMappingIdentities(records); err != nil {
		return err
	}
	if err := validateReplayStatusIntent(records); err != nil {
		return err
	}
	if err := validateReplayBindingScopedMappings(records); err != nil {
		return err
	}
	if err := validateRelayConfigurationReplay(records); err != nil {
		return err
	}
	return validateProvenanceReplay(records)
}

func validateImportCommentUIDIdentities(records []ImportRecord) error {
	seen := make(map[string]struct{})
	for index, record := range records {
		comment, ok := record.(*CommentExport)
		if !ok || comment == nil {
			continue
		}
		canonical := CanonicalCommentUID(comment.UID)
		if _, exists := seen[canonical]; exists {
			return fmt.Errorf("import record %d: duplicate canonical comment UID %q", index, canonical)
		}
		seen[canonical] = struct{}{}
	}
	return nil
}

// Validate complete portable cron documents before either backend clears
// a replacement target. Cron event payloads must decode strictly against the
// current event shape and reference an imported project.
func validateCronImportEvents(records []ImportRecord) error {
	projects := make(map[int64]string)
	for _, record := range records {
		if project, ok := record.(*ProjectExport); ok {
			projects[project.ID] = project.UID
		}
	}
	for _, record := range records {
		event, ok := record.(*EventExport)
		if !ok || !strings.HasPrefix(event.Type, "cron.") {
			continue
		}
		created, err := time.Parse(time.RFC3339Nano, event.CreatedAt)
		if err != nil {
			return fmt.Errorf("cron import event timestamp: %w", err)
		}
		if err := validateCronEvent(RemoteEvent{
			EventUID: event.UID, OriginInstanceUID: event.OriginInstanceUID, ProjectUID: projects[event.ProjectID],
			Actor: event.Actor, Type: event.Type, HLCPhysicalMS: event.HLCPhysicalMS, HLCCounter: event.HLCCounter,
			Payload: event.Payload, CreatedAt: created,
		}, false, true); err != nil {
			return err
		}
	}
	return nil
}

func validateReplayStatusIntent(records []ImportRecord) error {
	issues := make(map[int64]*IssueExport)
	events := make(map[string]*EventExport)
	for _, record := range records {
		switch record := record.(type) {
		case *IssueExport:
			issues[record.ID] = record
		case *EventExport:
			events[record.UID] = record
		}
	}
	for _, record := range records {
		mapping, ok := record.(*ImportMappingExport)
		if !ok {
			continue
		}
		normalized, err := NormalizeIssueStatusExport(*mapping)
		if err != nil {
			return err
		}
		if normalized.PendingEventUID == nil {
			continue
		}
		if mapping.ObjectType != "issue" || mapping.IssueID == nil {
			return invalidIssueStatusState()
		}
		issue := issues[*mapping.IssueID]
		event := events[*normalized.PendingEventUID]
		if issue == nil || event == nil || issue.ProjectID != mapping.ProjectID || event.ProjectID != mapping.ProjectID ||
			(event.IssueID != nil && *event.IssueID != issue.ID) ||
			EventIssueUID(event.IssueUID) != issue.UID ||
			(event.Type != "issue.closed" && event.Type != "issue.reopened") {
			return invalidIssueStatusState()
		}
	}
	return nil
}

func validateReplayExternalFieldMappingIdentities(records []ImportRecord) error {
	type portableIdentity struct {
		connectorInstance string
		kataField         string
		externalFieldID   string
		schemaRevision    string
		createdAt         string
	}
	seen := make(map[portableIdentity]int)
	for index, record := range records {
		mapping, ok := record.(*ExternalFieldMappingExport)
		if !ok {
			continue
		}
		normalized, err := NormalizeExternalFieldMappingExport(*mapping)
		if err != nil {
			return fmt.Errorf("import record %d: %w", index, err)
		}
		identity := portableIdentity{
			connectorInstance: normalized.ConnectorInstance,
			kataField:         normalized.KataField,
			externalFieldID:   normalized.ExternalFieldID,
			schemaRevision:    normalized.SchemaRevision,
			createdAt:         normalized.CreatedAt.UTC().Format(time.RFC3339Nano),
		}
		if first, duplicate := seen[identity]; duplicate {
			return fmt.Errorf(
				"import record %d: %w: duplicate portable identity from record %d",
				index, ErrExternalFieldMappingValidation, first,
			)
		}
		seen[identity] = index
	}
	return nil
}

type replayBindingMappingShape struct {
	projectID       int64
	issueID         int64
	objectType      string
	requiresComment bool
}

func validateReplayBindingScopedMappings(records []ImportRecord) error {
	projectIDs := make(map[string]int64)
	issues := make(map[string]IssueExport)
	commentIssueIDs := make(map[int64]int64)
	for _, record := range records {
		switch record := record.(type) {
		case *ProjectExport:
			projectIDs[record.UID] = record.ID
		case *IssueExport:
			issues[record.UID] = *record
		case *CommentExport:
			commentIssueIDs[record.ID] = record.IssueID
		}
	}

	shapes := make(map[string]replayBindingMappingShape)
	for _, record := range records {
		binding, ok := record.(*ExternalRootBindingExport)
		if !ok {
			continue
		}
		projectID, projectFound := projectIDs[binding.ProjectUID]
		issue, issueFound := issues[binding.IssueUID]
		if !projectFound || !issueFound || issue.ProjectID != projectID {
			continue
		}
		bindingIdentity := ExternalRootBinding{
			UID: binding.UID, ConnectorInstance: binding.ConnectorInstance,
		}
		commentShape := replayBindingMappingShape{
			projectID: projectID, issueID: issue.ID, objectType: "comment", requiresComment: true,
		}
		issueShape := replayBindingMappingShape{
			projectID: projectID, issueID: issue.ID, objectType: ExternalRevisionAnchorObjectType,
		}
		shapes[ExternalRootCommentMappingSource(bindingIdentity)] = commentShape
		shapes[ExternalRootLifecycleMappingSource(bindingIdentity)] = commentShape
		shapes[ExternalRootPublishedCommentMappingSource(bindingIdentity)] = commentShape
		shapes[ExternalRootCommentRevisionMappingSource(bindingIdentity)] = issueShape
		shapes[ExternalRootRevisionMappingSource(bindingIdentity)] = issueShape
	}

	for index, record := range records {
		mapping, ok := record.(*ImportMappingExport)
		if !ok {
			continue
		}
		shape, bindingScoped := shapes[mapping.Source]
		if !bindingScoped {
			continue
		}
		valid := mapping.ProjectID == shape.projectID &&
			mapping.IssueID != nil && *mapping.IssueID == shape.issueID &&
			mapping.ObjectType == shape.objectType &&
			mapping.LinkID == nil && mapping.Label == nil
		if shape.requiresComment {
			valid = valid && mapping.CommentID != nil &&
				commentIssueIDs[*mapping.CommentID] == shape.issueID
		} else {
			valid = valid && mapping.CommentID == nil
		}
		if !valid {
			return fmt.Errorf(
				"import record %d: %w: binding-scoped mapping does not match its binding issue",
				index, ErrExternalRootValidation,
			)
		}
	}
	return nil
}

func validateImportRecord(record ImportRecord) error {
	switch rec := record.(type) {
	case *CronJobExport, *CronWorkflowExport, *CronRunExport:
		return ValidateCronRecord(record)
	case *MCPEventSubscriptionExport:
		if rec == nil {
			return errors.New("nil mcp event subscription")
		}
		return ValidateMCPEventSubscription(rec.Subscription())
	case nil:
		return errors.New("nil record")
	case *EmbeddingArtifactExport:
		if err := requireImportPayload(rec, "federation_embedding_artifact"); err != nil {
			return err
		}
		return embedding.ValidateArtifact(rec.EmbeddingArtifact, "", "")
	case *MetaKV:
		if err := requireImportPayload(rec, ImportKindMeta); err != nil {
			return err
		}
		if value, ok := strings.CutPrefix(rec.Key, FormerInstanceUIDMetaPrefix); ok && !uid.Valid(value) {
			return errors.New("invalid former instance UID")
		}
		return nil
	case *ProjectExport:
		return requireImportPayload(rec, ImportKindProject)
	case *RelayOutboxExport, *RelayInboxExport, *RelayCursorExport:
		return ValidateRelayDeliveryRecord(record)
	case *RootKeyPin:
		if err := requireImportPayload(rec, "federation_root_key"); err != nil {
			return err
		}
		return ValidateRootKeyPin(*rec)
	case *AttributionReceipt:
		if err := requireImportPayload(rec, "federation_event_provenance"); err != nil {
			return err
		}
		_, err := receiptSigningBytes(*rec)
		return err
	case *EntityProvenance:
		if rec == nil || !uid.Valid(rec.ProjectUID) || !uid.Valid(rec.EventUID) || !uid.Valid(rec.EntityUID) || (rec.Kind != "issue" && rec.Kind != "comment") {
			return errors.New("invalid creation provenance")
		}
		return nil
	case *Team:
		if rec == nil || !uid.Valid(rec.UID) || strings.TrimSpace(rec.Name) == "" || rec.Revision < 1 {
			return errors.New("invalid team record")
		}
		return nil
	case *TeamMembership:
		if rec == nil || !uid.Valid(rec.TeamUID) {
			return errors.New("invalid membership record")
		}
		return ValidateTokenActor(rec.Actor)
	case *ProjectAccessPolicy:
		if rec == nil || !uid.Valid(rec.ProjectUID) || rec.Revision < 1 || (rec.Visibility != "all" && rec.Visibility != "teams") || (rec.Visibility == "all" && len(rec.TeamUIDs) > 0) {
			return errors.New("invalid project policy record")
		}
		seen := make(map[string]bool)
		for _, teamUID := range rec.TeamUIDs {
			if !uid.Valid(teamUID) || seen[teamUID] {
				return errors.New("invalid policy team record")
			}
			seen[teamUID] = true
		}
		return nil
	case *AliasExport:
		return requireImportPayload(rec, ImportKindProjectAlias)
	case *IssueSyncBindingExport:
		return requireImportPayload(rec, ImportKindIssueSyncBinding)
	case *IssueSyncStatusExport:
		return requireImportPayload(rec, ImportKindIssueSyncStatus)
	case *RecurrenceExport:
		return requireImportPayload(rec, ImportKindRecurrence)
	case *IssueExport:
		return requireImportPayload(rec, ImportKindIssue)
	case *IssueEmbeddingExport:
		return requireImportPayload(rec, ImportKindIssueEmbedding)
	case *CommentExport:
		if err := requireImportPayload(rec, ImportKindComment); err != nil {
			return err
		}
		if err := teammate.Validate(rec.Teammate); err != nil {
			return fmt.Errorf("kind %q: %w", ImportKindComment, err)
		}
		if rec.AttributedTeammate != nil {
			if err := teammate.Validate(*rec.AttributedTeammate); err != nil {
				return fmt.Errorf("kind %q attributed_teammate: %w", ImportKindComment, err)
			}
		}
		if err := ValidateCommentReply(rec.UID, rec.ReplyToUID, rec.ReplyKind); err != nil {
			return fmt.Errorf("kind %q: %w", ImportKindComment, err)
		}
		if rec.EditedAt != "" {
			if _, err := time.Parse(time.RFC3339Nano, rec.EditedAt); err != nil {
				return fmt.Errorf("kind %q edited_at: %w", ImportKindComment, err)
			}
		}

		return nil
	case *IssueLabelExport:
		return requireImportPayload(rec, ImportKindIssueLabel)
	case *LinkExport:
		return requireImportPayload(rec, ImportKindLink)
	case *ImportMappingExport:
		if err := requireImportPayload(rec, ImportKindImportMapping); err != nil {
			return err
		}
		_, err := NormalizeIssueStatusExport(*rec)
		return err
	case *ExternalFieldMappingExport:
		return requireImportPayload(rec, ImportKindExternalFieldMapping)
	case *ExternalRootBindingExport:
		return requireImportPayload(rec, ImportKindExternalRootBinding)
	case *ExternalFieldStateExport:
		return requireImportPayload(rec, ImportKindExternalFieldState)
	case *FederationBindingExport:
		return requireImportPayload(rec, ImportKindFederationBinding)
	case *FederationSyncStatusExport:
		return requireImportPayload(rec, ImportKindFederationSyncStatus)
	case *FederationQuarantineExport:
		return requireImportPayload(rec, ImportKindFederationQuarantine)
	case *FederationEnrollmentExport:
		if err := requireImportPayload(rec, ImportKindFederationEnrollment); err != nil {
			return err
		}
		epoch := rec.RelayResetEpoch
		if epoch == 0 {
			epoch = 1 // omitted in exports written before relay support
		}
		return ValidateFederationEnrollmentRelayShape(rec.RelayProtocolVersion, rec.RelayBindingUID, rec.ParentTokenID, rec.ProjectID, epoch, rec.RelayServeDownstream)
	case *IssueClaimExport:
		return requireImportPayload(rec, ImportKindIssueClaim)
	case *PendingClaimRequestExport:
		return requireImportPayload(rec, ImportKindPendingClaimRequest)
	case *EventExport:
		if err := requireImportPayload(rec, ImportKindEvent); err != nil {
			return err
		}
		if strings.HasPrefix(rec.Type, "cron.") {
			if _, _, err := FederationEventWireVersion(rec.Type); err != nil {
				return err
			}
		}
		legacyComment, err := validateLegacyImportCommentEvent(rec)
		if err != nil {
			return err
		}
		if legacyComment {
			return nil
		}
		return ValidateFederationEntries(rec.Type, rec.UID, rec.Payload)
	case *PurgeLogExport:
		return requireImportPayload(rec, ImportKindPurgeLog)
	case *ProjectPurgeLogExport:
		return requireImportPayload(rec, ImportKindProjectPurgeLog)
	case *SequenceExport:
		return requireImportPayload(rec, ImportKindSQLiteSequence)
	default:
		return fmt.Errorf("unknown record type %T", record)
	}
}

// validateLegacyImportCommentEvent preserves the version-2 event shape used
// by SQLite cutovers. Federation ingest still requires modern comment UIDs.
func validateLegacyImportCommentEvent(event *EventExport) (bool, error) {
	if event.Type != "issue.commented" {
		return false, nil
	}
	var payload map[string]jsontext.Value
	if err := json.Unmarshal(event.Payload, &payload); err != nil || payload == nil {
		return false, nil
	}
	if _, modernIdentity := payload["comment_uid"]; modernIdentity {
		return false, nil
	}
	rawID, hasLegacyID := payload["comment_id"]
	if !hasLegacyID {
		return false, nil
	}
	var commentID int64
	if err := json.Unmarshal(rawID, &commentID); err != nil || commentID <= 0 {
		return false, nil
	}
	for _, modernField := range []string{"reply_to_uid", "reply_kind", "edited_at"} {
		if _, present := payload[modernField]; present {
			return false, nil
		}
	}
	if err := validateFederationTeammate(payload["teammate"], event.UID, event.Type); err != nil {
		return true, err
	}
	return true, nil
}

// requireImportPayload rejects a typed-nil payload pointer, which satisfies
// the interface but would nil-deref inside a backend's replay arm.
func requireImportPayload[T any](payload *T, kind string) error {
	if payload == nil {
		return fmt.Errorf("kind %q: nil payload", kind)
	}
	return nil
}

// OrderImportRecords returns a stable dependency order for replay. JSONL
// exports already use this order, but accepting normalized records in any
// order keeps the Storage contract backend-neutral without requiring every
// Postgres foreign key to be globally deferrable.
func OrderImportRecords(records []ImportRecord) []ImportRecord {
	ordered := append([]ImportRecord(nil), records...)
	sort.SliceStable(ordered, func(i, j int) bool {
		return importReplayRank(ordered[i].ImportKind()) < importReplayRank(ordered[j].ImportKind())
	})
	return ordered
}

func importReplayRank(kind string) int {
	switch kind {
	case ImportKindCronJob, ImportKindCronWorkflow, ImportKindCronRun:
		return 2
	case ImportKindMeta:
		return 0
	case ImportKindProject:
		return 1
	case "team", ImportKindProjectAlias, ImportKindIssueSyncBinding, ImportKindRecurrence:
		return 2
	case "team_membership", ImportKindIssueSyncStatus, ImportKindIssue:
		return 3
	case "project_access_policy", ImportKindComment, ImportKindIssueLabel, ImportKindLink,
		ImportKindFederationBinding, ImportKindFederationEnrollment,
		ImportKindIssueClaim, ImportKindPendingClaimRequest:
		return 4
	case ImportKindImportMapping, ImportKindFederationSyncStatus,
		ImportKindFederationQuarantine:
		return 5
	case ImportKindExternalFieldMapping:
		return 6
	case ImportKindExternalRootBinding:
		return 7
	case ImportKindExternalFieldState:
		return 8
	case ImportKindEvent:
		return 9
	case ImportKindPurgeLog, ImportKindProjectPurgeLog:
		return 10
	case ImportKindIssueEmbedding:
		return 11
	case ImportKindSQLiteSequence:
		return 12
	case "federation_root_key":
		return 13
	case "federation_event_provenance":
		return 14
	case "federation_entity_provenance":
		return 15
	case "federation_embedding_artifact":
		return 16
	default:
		return 10
	}
}

// PrepareReplayEvent validates the durable replay identity and either checks
// or regenerates the content hash after backend lookups have filled missing
// issue UIDs.
func PrepareReplayEvent(
	event *EventExport,
	projectUID string,
	projectName string,
	recomputeHash bool,
) error {
	if event.HLCPhysicalMS <= 0 {
		return fmt.Errorf("event %d missing hlc_physical_ms", event.ID)
	}
	if event.HLCCounter < 0 {
		return fmt.Errorf("event %d has negative hlc_counter", event.ID)
	}
	// Both backends fill a missing header from the event's local issue row
	// before this check, so only an issue event that names no issue fails.
	if strings.HasPrefix(event.Type, "issue.") && EventIssueUID(event.IssueUID) == "" {
		return fmt.Errorf("event %d (%s) has no issue_uid", event.ID, event.Type)
	}
	if !recomputeHash && !ValidReplayContentHash(event.ContentHash) {
		return fmt.Errorf("event %d invalid content_hash %q", event.ID, event.ContentHash)
	}
	recomputed, err := EventContentHash(EventHashInput{
		UID:               event.UID,
		OriginInstanceUID: event.OriginInstanceUID,
		ProjectUID:        projectUID,
		ProjectName:       projectName,
		IssueUID:          event.IssueUID,
		RelatedIssueUID:   event.RelatedIssueUID,
		Type:              event.Type,
		Actor:             event.Actor,
		HLCPhysicalMS:     event.HLCPhysicalMS,
		HLCCounter:        event.HLCCounter,
		CreatedAt:         event.CreatedAt,
		Payload:           event.Payload,
	})
	if err != nil {
		return fmt.Errorf("event %d content_hash: %w", event.ID, err)
	}
	if recomputeHash {
		event.ContentHash = recomputed
		return nil
	}
	if recomputed != event.ContentHash {
		return fmt.Errorf("event %d content_hash mismatch (supplied %s, recomputed %s)",
			event.ID, event.ContentHash, recomputed)
	}
	return nil
}

// ValidReplayContentHash reports whether value is a canonical lowercase
// SHA-256 digest.
func ValidReplayContentHash(value string) bool {
	if len(value) != 64 {
		return false
	}
	for _, r := range value {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}
	return true
}

// ReplayTokenCreated is the durable token.created event payload used to
// rebuild the API-token projection during replay.
type ReplayTokenCreated struct {
	TeamUIDs    []string       `json:"team_uids,omitempty"`
	TokenID     int64          `json:"token_id"`
	TokenHash   string         `json:"token_hash"`
	TargetActor string         `json:"target_actor"`
	Name        *string        `json:"name,omitempty"`
	Scope       *APITokenScope `json:"scope,omitempty"`
	ExpiresAt   *time.Time     `json:"expires_at,omitempty"`
}

// ReplayTokenRevoked is the durable token.revoked projection payload.
type ReplayTokenRevoked struct {
	TokenID int64 `json:"token_id"`
}

// DecodeReplayTokenCreated validates a token.created payload before either
// backend writes it to the derived projection.
func DecodeReplayTokenCreated(payload []byte) (ReplayTokenCreated, error) {
	var record ReplayTokenCreated
	if err := json.Unmarshal(payload, &record); err != nil {
		return ReplayTokenCreated{}, fmt.Errorf("decode token.created payload: %w", err)
	}
	if record.TokenID == 0 || record.TokenHash == "" || record.TargetActor == "" {
		return ReplayTokenCreated{}, fmt.Errorf("decode token.created payload: missing required field")
	}
	if len(record.TokenHash) != 64 {
		return ReplayTokenCreated{}, fmt.Errorf(
			"decode token.created payload: token_hash must be 64 hex characters",
		)
	}
	if _, err := hex.DecodeString(record.TokenHash); err != nil {
		return ReplayTokenCreated{}, fmt.Errorf(
			"decode token.created payload: token_hash must be 64 hex characters: %w", err,
		)
	}
	if err := ValidateTokenActor(record.TargetActor); err != nil {
		return ReplayTokenCreated{}, fmt.Errorf("decode token.created payload: %w", err)
	}
	if err := ValidateAPITokenGrant(record.Scope, record.ExpiresAt); err != nil {
		return ReplayTokenCreated{}, fmt.Errorf("decode token.created payload: %w", err)
	}
	return record, nil
}

// DecodeReplayTokenRevoked validates a token.revoked payload.
func DecodeReplayTokenRevoked(payload []byte) (ReplayTokenRevoked, error) {
	var record ReplayTokenRevoked
	if err := json.Unmarshal(payload, &record); err != nil {
		return ReplayTokenRevoked{}, fmt.Errorf("decode token.revoked payload: %w", err)
	}
	if record.TokenID == 0 {
		return ReplayTokenRevoked{}, fmt.Errorf("decode token.revoked payload: missing token_id")
	}
	return record, nil
}
