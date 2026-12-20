package db

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"fmt"
	"strings"
	"time"
)

func normalizeEffectiveStatus(value *string) (*string, error) {
	effective, _, err := decodeEffectiveStatus(value)
	if err != nil || value == nil {
		return nil, err
	}
	return &effective, nil
}

func readEffectiveStatus(ctx context.Context, tx *sql.Tx, mappingID int64) (*string, *string, error) {
	var previous, pending *string
	if err := tx.QueryRowContext(ctx, `SELECT observed_effective_status,pending_event_uid FROM import_mappings WHERE id=$1`, mappingID).Scan(&previous, &pending); err != nil {
		return nil, nil, err
	}
	previous, err := normalizeEffectiveStatus(previous)
	return previous, pending, err
}

// RecordImportEffectiveStatus records a claimed source classification without
// disturbing pending outbound authority. An unchanged checkpoint needs no write.
func RecordImportEffectiveStatus(ctx context.Context, tx *sql.Tx, mappingID int64, status string) (*string, bool, error) {
	if status != "open" && status != "closed" {
		return nil, false, invalidIssueStatusState()
	}
	previous, pending, err := readEffectiveStatus(ctx, tx, mappingID)
	if err != nil {
		return nil, false, err
	}
	if pending != nil {
		return previous, false, nil
	}
	if previous == nil || *previous != status {
		if _, err := tx.ExecContext(ctx, `UPDATE import_mappings SET observed_effective_status=$1 WHERE id=$2`, status, mappingID); err != nil {
			return nil, false, err
		}
	}
	return previous, true, nil
}

// ValidateImportBatch validates backend-neutral import shape and timestamp rules.
func ValidateImportBatch(params ImportBatchParams) error {
	if params.ManageStatusSeparately && params.IssueSyncGuard == nil {
		return fmt.Errorf("%w: independent status requires a claimed provider import", ErrImportValidation)
	}
	if strings.TrimSpace(params.Source) == "" || strings.TrimSpace(params.Actor) == "" {
		return fmt.Errorf("%w: source and actor are required", ErrImportValidation)
	}
	seenItems := map[string]struct{}{}
	seenComments := map[string]struct{}{}
	for _, item := range params.Items {
		if strings.TrimSpace(item.ExternalID) == "" || strings.TrimSpace(item.Title) == "" || strings.TrimSpace(item.Author) == "" {
			return fmt.Errorf("%w: external_id, title, and author are required", ErrImportValidation)
		}
		if strings.ContainsRune(item.Title, '\x00') {
			return fmt.Errorf("%w: title must not contain NUL bytes", ErrImportValidation)
		}
		if item.CreatedAt.IsZero() || item.UpdatedAt.IsZero() {
			return fmt.Errorf("%w: created_at and updated_at are required", ErrImportValidation)
		}
		if item.UpdatedAt.Before(item.CreatedAt) {
			return fmt.Errorf("%w: updated_at cannot be before created_at", ErrImportValidation)
		}
		if _, ok := seenItems[item.ExternalID]; ok {
			return fmt.Errorf("%w: duplicate item external_id %q", ErrImportValidation, item.ExternalID)
		}
		seenItems[item.ExternalID] = struct{}{}
		if item.Status != "open" && item.Status != "closed" {
			return fmt.Errorf("%w: status must be open or closed", ErrImportValidation)
		}
		if item.ClosedAt != nil && item.ClosedAt.Before(item.CreatedAt) {
			return fmt.Errorf("%w: closed_at cannot be before created_at", ErrImportValidation)
		}
		if item.Status == "open" && (item.ClosedReason != nil || item.ClosedAt != nil) {
			return fmt.Errorf("%w: open issues cannot have closed fields", ErrImportValidation)
		}
		if item.Status == "closed" && item.ClosedAt == nil {
			return fmt.Errorf("%w: closed issues require closed_at", ErrImportValidation)
		}
		if item.ClosedReason != nil && !validImportClosedReason(*item.ClosedReason) {
			return fmt.Errorf("%w: closed_reason must be one of done, wontfix, duplicate, superseded, audit-no-change", ErrImportValidation)
		}
		if item.Priority != nil && (*item.Priority < 0 || *item.Priority > 4) {
			return fmt.Errorf("%w: priority must be between 0 and 4", ErrImportValidation)
		}
		for _, label := range item.Labels {
			if !ValidLabel(label) {
				return fmt.Errorf("%w: invalid label %q", ErrImportValidation, label)
			}
		}
		for _, comment := range item.Comments {
			if strings.TrimSpace(comment.ExternalID) == "" || strings.TrimSpace(comment.Author) == "" ||
				strings.TrimSpace(comment.Body) == "" || comment.CreatedAt.IsZero() {
				return fmt.Errorf("%w: comment external_id, author, body, and created_at are required", ErrImportValidation)
			}
			if _, ok := seenComments[comment.ExternalID]; ok {
				return fmt.Errorf("%w: duplicate comment external_id %q", ErrImportValidation, comment.ExternalID)
			}
			seenComments[comment.ExternalID] = struct{}{}
		}
		for _, link := range item.Links {
			if link.Type != "blocks" && link.Type != "parent" && link.Type != "related" {
				return fmt.Errorf("%w: link type must be parent|blocks|related", ErrImportValidation)
			}
			if strings.TrimSpace(link.TargetExternalID) == "" {
				return fmt.Errorf("%w: link target_external_id is required", ErrImportValidation)
			}
		}
	}
	for externalID, observation := range params.ImportStatusObservations {
		if _, ok := seenItems[externalID]; !ok || observation.Version.IsZero() {
			return fmt.Errorf("%w: status observation acknowledgement requires a matching import item", ErrImportValidation)
		}
		if params.ManageStatusSeparately {
			return fmt.Errorf("%w: separately managed status cannot be acknowledged by an import", ErrImportValidation)
		}
	}
	return nil
}

// IsNewImportStatusObservation reports whether incoming advances the durable
// provider observation. Replaying the same raw value is idempotent even when
// a retry has a later local observation timestamp.
func IsNewImportStatusObservation(current *IssueStatusObservation, incoming IssueStatusObservation) (bool, error) {
	if incoming.Version.IsZero() {
		return false, fmt.Errorf("%w: status observation timestamp is required", ErrImportValidation)
	}
	if current == nil {
		return true, nil
	}
	if equalImportOptionalString(current.Raw, incoming.Raw) {
		return false, nil
	}
	if incoming.Version.Before(current.Version) {
		return false, nil
	}
	if incoming.Version.Equal(current.Version) {
		return false, fmt.Errorf("%w: status observation changed at the same timestamp", ErrImportValidation)
	}
	return true, nil
}

// PlanImportStatusRead separates acceptance of a verified read from a raw
// change. A fresh identical read may advance the watermark or seed a legacy
// effective checkpoint, but an old or unverified repeat cannot do either.
func PlanImportStatusRead(current *IssueStatusObservation, incoming IssueStatusObservation, fresh bool) (accepted, changed, write bool, err error) {
	changed, err = IsNewImportStatusObservation(current, incoming)
	if err != nil {
		return false, false, false, err
	}
	if changed {
		return true, true, true, nil
	}
	if !fresh || current == nil || incoming.Version.Before(current.Version) {
		return false, false, false, nil
	}
	return true, false, incoming.Version.After(current.Version), nil
}

// ImportKeepsNativeWorkflow reports whether an import with a status
// observation keeps the issue's own status, close reason, and close time. A
// repeated observation never changes them, and a new one changes them only
// when it flips the issue between open and closed.
func ImportKeepsNativeWorkflow(existing Issue, item ImportItem, newObservation bool) bool {
	return !newObservation || item.Status == existing.Status
}

// ImportStatusEligible distinguishes an accepted explicit read from a
// claimed derived read; an explicit rejected read cannot fall back to derived.
func ImportStatusEligible(params ImportBatchParams, mapping ImportMapping, item ImportItem, explicit, accepted bool) bool {
	_, statusItem := params.ReconcileLabelsForUnchanged[item.ExternalID]
	if params.IssueSyncGuard == nil || params.ManageStatusSeparately || (params.ReconcileLabelsForUnchanged != nil && !statusItem) {
		return false
	}
	if explicit {
		return accepted
	}
	return mapping.SourceUpdatedAt != nil && (item.UpdatedAt.After(*mapping.SourceUpdatedAt) ||
		(params.ReconcileStatusForUnchanged && SameImportTimestamp(item.UpdatedAt, *mapping.SourceUpdatedAt)))
}

// ResolveImportStatus retains the native workflow on repeats while preserving
// a known source transition for sibling delivery even when local status matches.
func ResolveImportStatus(existing Issue, item ImportItem, sourceStatus string, previous *string, eligible, explicit, changed, ownsClosure bool) (ImportItem, bool, string) {
	if explicit && eligible && previous != nil && *previous == sourceStatus {
		changed = false
	}
	if explicit && ImportKeepsNativeWorkflow(existing, item, changed) {
		item.Status, item.ClosedReason, item.ClosedAt = existing.Status, existing.ClosedReason, existing.ClosedAt
	}
	transition := eligible && previous != nil && *previous != sourceStatus
	if transition && sourceStatus == existing.Status {
		item.ClosedReason, item.ClosedAt = existing.ClosedReason, existing.ClosedAt
	}
	if eligible && previous != nil && *previous == sourceStatus && !ownsClosure {
		item.Status, item.ClosedReason, item.ClosedAt = existing.Status, existing.ClosedReason, existing.ClosedAt
	}
	if transition {
		return item, true, sourceStatus
	}
	return item, false, ""
}

// ImportOwnsDerivedClosure permits a source-owned reason change without
// treating a repeated binary status as a transition.
func ImportOwnsDerivedClosure(params ImportBatchParams, mapping ImportMapping, existing Issue, item ImportItem, eligible, explicit bool) bool {
	return eligible && !explicit && !params.ManageStatusSeparately && params.ReconcileStatusForUnchanged &&
		mapping.SourceUpdatedAt != nil && SameImportTimestamp(existing.UpdatedAt, *mapping.SourceUpdatedAt) &&
		!item.UpdatedAt.Before(*mapping.SourceUpdatedAt) && existing.Status == "closed" && item.Status == "closed" &&
		!equalImportOptionalString(existing.ClosedReason, item.ClosedReason)
}

// ImportedWorkflowStatusDiffers reports whether an imported item changes any
// native workflow field while leaving content and ownership out of scope.
func ImportedWorkflowStatusDiffers(existing Issue, item ImportItem) bool {
	return item.Status != existing.Status ||
		!equalImportOptionalString(item.ClosedReason, existing.ClosedReason) ||
		!equalImportOptionalTime(item.ClosedAt, existing.ClosedAt)
}

// ImportOwnsSameSourceVersionTitle reports whether an importer may correct a
// presentation-only title without advancing the source timestamp.
func ImportOwnsSameSourceVersionTitle(mapping ImportMapping, existing Issue, item ImportItem) bool {
	if item.Title == existing.Title || mapping.SourceUpdatedAt == nil {
		return false
	}
	return SameImportTimestamp(*mapping.SourceUpdatedAt, item.UpdatedAt) &&
		SameImportTimestamp(existing.UpdatedAt, item.UpdatedAt)
}

// ImportOwnsSameSourceVersionStatus permits derived workflow changes only
// while the provider owns the exact stored scalar version. It cannot override
// a newer local edit or give an older replay current-version authority.
func ImportOwnsSameSourceVersionStatus(params ImportBatchParams, mapping ImportMapping, existing Issue, item ImportItem) bool {
	if !params.ReconcileStatusForUnchanged || mapping.SourceUpdatedAt == nil ||
		!SameImportTimestamp(*mapping.SourceUpdatedAt, item.UpdatedAt) ||
		!SameImportTimestamp(existing.UpdatedAt, item.UpdatedAt) {
		return false
	}
	return item.Status != existing.Status || !equalImportOptionalString(item.ClosedReason, existing.ClosedReason)
}

// ImportOwnsNewerSourceVersionOwner reports whether a source-owned owner
// changed in a source version newer than the mapping's last observation while
// a later local write keeps the row newer than that version.
func ImportOwnsNewerSourceVersionOwner(params ImportBatchParams, mapping ImportMapping, existing Issue, item ImportItem) bool {
	if !params.SourceOwnsOwner || mapping.SourceUpdatedAt == nil || !item.UpdatedAt.After(*mapping.SourceUpdatedAt) {
		return false
	}
	return !equalImportOptionalString(NormalizeImportOwner(item.Owner), NormalizeImportOwner(existing.Owner))
}

// ImportedOwnerOnlyItem applies only the source owner and keeps the other
// local scalars, including status and the newer local updated_at.
func ImportedOwnerOnlyItem(existing Issue, item ImportItem) ImportItem {
	owner := item.Owner
	item = ImportedStatusOnlyItem(existing, item)
	item.Status, item.ClosedReason, item.ClosedAt = existing.Status, existing.ClosedReason, existing.ClosedAt
	item.Owner = owner
	return item
}

// ImportAppliesStatusOnly separates provider status freshness from the local
// content clock without granting same-version reclassification new authority.
func ImportAppliesStatusOnly(newObservation, eligible bool, mapping ImportMapping, existing Issue, item ImportItem) bool {
	newerTransition := eligible && item.Status != existing.Status && mapping.SourceUpdatedAt != nil && item.UpdatedAt.After(*mapping.SourceUpdatedAt)
	return (newObservation || newerTransition) && !item.UpdatedAt.After(existing.UpdatedAt) && ImportedWorkflowStatusDiffers(existing, item)
}

// ImportedStatusAndOwnerItem preserves a newer local edit while applying a
// source status and, when independently authoritative, its changed owner.
func ImportedStatusAndOwnerItem(params ImportBatchParams, mapping ImportMapping, existing Issue, item ImportItem) ImportItem {
	owner := item.Owner
	applyOwner := ImportOwnsNewerSourceVersionOwner(params, mapping, existing, item)
	item = ImportedStatusOnlyItem(existing, item)
	if applyOwner {
		item.Owner = owner
	}
	return item
}

// ImportedStatusOnlyItem preserves unrelated scalars when the provider's
// workflow schema changes without advancing its item version.
func ImportedStatusOnlyItem(existing Issue, item ImportItem) ImportItem {
	item.Title, item.Body, item.Owner, item.Priority = existing.Title, existing.Body, existing.Owner, existing.Priority
	item.Author, item.CreatedAt, item.UpdatedAt = existing.Author, existing.CreatedAt, existing.UpdatedAt
	return item
}

// ImportedPresentationTitlePayload builds the replayable title-only correction.
func ImportedPresentationTitlePayload(source, externalID string, existing Issue, item ImportItem, target string) (string, error) {
	payload := map[string]any{
		"source": source, "external_id": externalID,
		"updated_at": item.UpdatedAt.UTC().Format(EventTimestampFormat),
		"title":      item.Title, "old_title": existing.Title,
	}
	return MarshalImportPayload(payload, target, "import title payload")
}

// ImportedCreatedAtHealedPayload builds a replayable creation-time repair.
func ImportedCreatedAtHealedPayload(source, externalID string, existing Issue, item ImportItem, target string) (string, error) {
	payload := map[string]any{
		"source": source, "external_id": externalID,
		"created_at": item.CreatedAt.UTC().Format(EventTimestampFormat),
		"updated_at": existing.UpdatedAt.UTC().Format(EventTimestampFormat),
	}
	return MarshalImportPayload(payload, target, "created_at heal payload")
}

// ImportedIssueUpdatedPayload builds the scalar diff folded by import update events.
func ImportedIssueUpdatedPayload(source, externalID string, existing Issue, item ImportItem, target string) (string, error) {
	payload := map[string]any{
		"source": source, "external_id": externalID,
		"updated_at": item.UpdatedAt.UTC().Format(EventTimestampFormat),
	}
	if item.Title != existing.Title {
		payload["title"], payload["old_title"] = item.Title, existing.Title
	}
	if item.Body != existing.Body {
		payload["body"] = item.Body
	}
	newOwner := NormalizeImportOwner(item.Owner)
	if !equalImportOptionalString(existing.Owner, newOwner) {
		payload["owner"], payload["old_owner"] = optionalStringValue(newOwner), optionalStringValue(existing.Owner)
	}
	if !equalImportOptionalInt64(existing.Priority, item.Priority) {
		payload["priority"], payload["old_priority"] = optionalInt64Value(item.Priority), optionalInt64Value(existing.Priority)
	}
	if item.Status != existing.Status {
		SetInboundStatus(payload, item.Status, true)
	}
	if !equalImportOptionalString(existing.ClosedReason, item.ClosedReason) {
		payload["closed_reason"] = optionalStringValue(item.ClosedReason)
	}
	if !equalImportOptionalTime(existing.ClosedAt, item.ClosedAt) {
		payload["closed_at"] = optionalFormattedTime(item.ClosedAt)
	}
	if item.Status == "closed" && existing.AssignmentExpiresOn != nil {
		payload["assignment_expires_on"] = nil
	}
	if item.CreatedAt.Before(existing.CreatedAt) {
		payload["created_at"] = item.CreatedAt.UTC().Format(EventTimestampFormat)
	}
	return MarshalImportPayload(payload, target, "import event payload")
}

// MarshalImportPayload encodes an import event and its optional delivery target.
func MarshalImportPayload(payload map[string]any, target, description string) (string, error) {
	if _, hasStatus := payload["status"]; target != "" && !hasStatus {
		SetInboundStatusTarget(payload, target)
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("marshal %s: %w", description, err)
	}
	return string(encoded), nil
}

// NormalizeImportOwner treats an empty owner as unassigned.
func NormalizeImportOwner(owner *string) *string {
	if owner == nil || *owner == "" {
		return nil
	}
	return owner
}

// ImportLabelReconcileFilter keeps stale upstream labels out of presentation
// refreshes. A nil filter reconciles all labels for created/newer issue rows;
// otherwise only the provider's explicit presentation labels are eligible.
func ImportLabelReconcileFilter(params ImportBatchParams, item ImportItem, created, sourceNewer, sourceCurrent bool) (map[string]bool, bool) {
	if created || sourceNewer {
		return nil, true
	}
	labels := params.ReconcileLabelsForUnchanged[item.ExternalID]
	if !sourceCurrent || len(labels) == 0 {
		return nil, false
	}
	filter := make(map[string]bool, len(labels))
	for _, label := range labels {
		filter[label] = true
	}
	return filter, true
}

// ImportLabelAllowed reports whether a presentation refresh includes a label.
func ImportLabelAllowed(filter map[string]bool, label string) bool {
	return filter == nil || filter[label]
}

// ImportLabelExternalID returns the stable source identity for one managed label.
func ImportLabelExternalID(issueExternalID, label string) string {
	return issueExternalID + ":label:" + label
}

// ImportLinkExternalID returns the stable source identity for one managed link.
func ImportLinkExternalID(issueExternalID string, link ImportLink) string {
	return issueExternalID + ":" + link.Type + ":" + link.TargetExternalID
}

// ImportItemLinkTypeAuthoritative applies the per-item default-authoritative rule.
func ImportItemLinkTypeAuthoritative(item ImportItem, linkType string) bool {
	if item.LinkTypesAuthoritative == nil {
		return true
	}
	if authoritative, ok := item.LinkTypesAuthoritative[linkType]; ok {
		return authoritative
	}
	return true
}

// ImportLinkReconcileFilter selects link types eligible for this import pass.
func ImportLinkReconcileFilter(
	params ImportBatchParams,
	item ImportItem,
	created bool,
	sourceNewer bool,
) (map[string]bool, bool) {
	if created || sourceNewer {
		return nil, true
	}
	if len(params.ReconcileLinkTypesForUnchanged) == 0 {
		return nil, false
	}
	filter := make(map[string]bool, len(params.ReconcileLinkTypesForUnchanged))
	for linkType, enabled := range params.ReconcileLinkTypesForUnchanged {
		if enabled && ImportItemLinkTypeAuthoritative(item, linkType) {
			filter[linkType] = true
		}
	}
	return filter, len(filter) > 0
}

// ImportLinkTypeAllowed reports whether a filtered reconciliation includes a type.
func ImportLinkTypeAllowed(filter map[string]bool, linkType string) bool {
	return filter == nil || filter[linkType]
}

// ImportLinkMappingExternalIDAllowed safely parses a source-managed link key.
func ImportLinkMappingExternalIDAllowed(issueExternalID, linkExternalID string, filter map[string]bool) bool {
	if filter == nil {
		return true
	}
	prefix := issueExternalID + ":"
	if !strings.HasPrefix(linkExternalID, prefix) {
		return false
	}
	rest := strings.TrimPrefix(linkExternalID, prefix)
	linkType, _, ok := strings.Cut(rest, ":")
	return ok && filter[linkType]
}

// SameImportTimestamp compares timestamps at the persisted millisecond precision.
func SameImportTimestamp(left, right time.Time) bool {
	return left.UTC().Format(EventTimestampFormat) == right.UTC().Format(EventTimestampFormat)
}

func validImportClosedReason(reason string) bool {
	switch reason {
	case "done", "wontfix", "duplicate", "superseded", "audit-no-change":
		return true
	default:
		return false
	}
}

// ValidLabel reports whether label satisfies the stored label rule: charset
// [a-z0-9._:-] and length 1..64.
func ValidLabel(label string) bool {
	if len(label) < 1 || len(label) > 64 {
		return false
	}
	for _, character := range label {
		switch {
		case character >= 'a' && character <= 'z':
		case character >= '0' && character <= '9':
		case character == '.' || character == '_' || character == ':' || character == '-':
		default:
			return false
		}
	}
	return true
}

func equalImportOptionalString(left, right *string) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return *left == *right
}

func equalImportOptionalInt64(left, right *int64) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return *left == *right
}

func equalImportOptionalTime(left, right *time.Time) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return SameImportTimestamp(*left, *right)
}

func optionalStringValue(value *string) any {
	if value == nil {
		return nil
	}
	return *value
}

func optionalInt64Value(value *int64) any {
	if value == nil {
		return nil
	}
	return *value
}

func optionalFormattedTime(value *time.Time) any {
	if value == nil {
		return nil
	}
	return value.UTC().Format(EventTimestampFormat)
}
