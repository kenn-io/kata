package db

import (
	"database/sql/driver"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"go.kenn.io/kata/internal/metadata"
)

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
		if strings.ContainsRune(item.Title, '\x00') || strings.ContainsRune(item.Body, '\x00') {
			return fmt.Errorf("%w: title and body must not contain NUL bytes", ErrImportValidation)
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
		if item.ClosedReason != nil && !ValidClosedReason(*item.ClosedReason) {
			return fmt.Errorf("%w: closed_reason must be one of done, wontfix, duplicate, superseded, audit-no-change", ErrImportValidation)
		}
		if item.Priority != nil && (*item.Priority < 0 || *item.Priority > 4) {
			return fmt.Errorf("%w: priority must be between 0 and 4", ErrImportValidation)
		}
		for key, value := range item.ImportDateMetadata() {
			if err := metadata.Validate(metadata.IssueRegistry, key, value); err != nil {
				return fmt.Errorf("%w: %s: %v", ErrImportValidation, key, err)
			}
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
		if params.ManageStatusSeparately && !params.tracksOccurrences() {
			return fmt.Errorf("%w: separately managed status cannot be acknowledged by an import", ErrImportValidation)
		}
	}
	return nil
}

// tracksOccurrences reports whether the provider's raw status carries the date
// of a repeating task's current occurrence after "#".
func (p ImportBatchParams) tracksOccurrences() bool {
	provider, _, _ := strings.Cut(p.Source, ":")
	if p.IssueSyncGuard != nil {
		provider = p.IssueSyncGuard.Provider
	}
	return provider == "ticktick" || provider == "todoist"
}

// ImportStatusPlan specifies whether to save a provider observation, apply its status, or clear the issue's close details.
type ImportStatusPlan struct {
	Save       bool
	Apply      bool
	ClearClose bool
}

// PlanImportStatusObservation separates recording provider state from applying
// a workflow change. TickTick and Todoist status reads can share a millisecond with the
// following content import, which alone owns the occurrence suffix.
func (p ImportBatchParams) PlanImportStatusObservation(current, incoming *IssueStatusObservation) (plan ImportStatusPlan, err error) {
	if current == nil {
		if p.ManageStatusSeparately {
			// Only the status pass can acknowledge the initial completion.
			raw := ""
			if incoming.Raw != nil {
				if i := strings.IndexByte(*incoming.Raw, '#'); i >= 0 {
					raw = (*incoming.Raw)[i:]
				}
			}
			incoming.Raw = &raw
			return ImportStatusPlan{Save: true}, nil
		}
		return ImportStatusPlan{Save: true, Apply: true}, nil
	}
	if equalImportOptionalString(current.Raw, incoming.Raw) || incoming.Version.Before(current.Version) {
		return plan, nil
	}
	if p.tracksOccurrences() && current.Raw != nil && incoming.Raw != nil {
		before, oldDate, _ := strings.Cut(*current.Raw, "#")
		after, date, hasDate := strings.Cut(*incoming.Raw, "#")
		status, _, _ := strings.Cut(after, "@")
		rollover := oldDate != "" && date != "" && oldDate != date && (status == "0" || status == "open")
		if p.ManageStatusSeparately && !rollover {
			// A content fetch must not acknowledge a completion the status
			// pass missed: a later switch to one-way still needs to apply it.
			raw := before
			if hasDate {
				raw += "#" + date
			}
			incoming.Raw = &raw
			return ImportStatusPlan{Save: raw != *current.Raw}, nil
		}
		if before == after || rollover {
			// Learning or forgetting a date doesn't identify a new occurrence.
			return ImportStatusPlan{Save: true, Apply: rollover, ClearClose: rollover}, nil
		}
	}
	if incoming.Version.Equal(current.Version) {
		return plan, fmt.Errorf("%w: status observation changed at the same timestamp", ErrImportValidation)
	}
	return ImportStatusPlan{Save: true, Apply: true}, nil
}

// ImportAppliesStatusOnly reports whether an applied status observation leaves
// the other fields alone. When the source also changed content, the normal
// merge has to run, because the import then saves that source version.
func ImportAppliesStatusOnly(plan ImportStatusPlan, mapping ImportMapping, existing Issue, item ImportItem, incoming *SourceSnapshot) bool {
	return plan.Apply && ImportedWorkflowStatusDiffers(existing, item) && !ImportSourceNewer(mapping, existing, item, incoming)
}

// ImportKeepsNativeWorkflow reports whether an import with a status
// observation keeps the issue's own status, close reason, and close time. A
// repeated observation never changes them, and a new one changes them only
// when it flips the issue between open and closed.
func ImportKeepsNativeWorkflow(existing Issue, item ImportItem, newObservation bool) bool {
	return !newObservation || item.Status == existing.Status
}

// ImportedWorkflowStatusDiffers reports whether an imported item changes any
// native workflow field while leaving content and ownership out of scope.
func ImportedWorkflowStatusDiffers(existing Issue, item ImportItem) bool {
	return item.Status != existing.Status ||
		!equalImportOptionalString(item.ClosedReason, existing.ClosedReason) ||
		!equalImportOptionalTime(item.ClosedAt, existing.ClosedAt)
}

// ImportFinishedIssue reports whether an import closed an open issue as done,
// which advances a recurrence as closing it in Kata does. Imports also update
// deleted issues, but Kata cannot close those, so they advance nothing.
func ImportFinishedIssue(before, after Issue) bool {
	return after.DeletedAt == nil && before.Status == "open" && after.Status == "closed" && after.ClosedReason != nil && *after.ClosedReason == "done"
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

// ImportClosesPublished reports whether an import still has to apply a close
// that happened upstream before the publication was recorded.
func ImportClosesPublished(mapping ImportMapping, existing Issue, item ImportItem) bool {
	return mapping.SourceSnapshot != nil && mapping.SourceSnapshot.ClosedBeforeAttach && item.Status == "closed" && existing.Status == "open"
}

// ImportOwnsSameSourceVersionStatus permits derived workflow changes only
// while the provider owns the exact stored scalar version. It cannot override
// a newer local edit or give an older replay current-version authority.
func ImportOwnsSameSourceVersionStatus(params ImportBatchParams, mapping ImportMapping, existing Issue, item ImportItem, reopenedAt time.Time) bool {
	if ImportClosesPublished(mapping, existing, item) {
		return !reopenedAt.After(*item.ClosedAt)
	}
	if (mapping.SourceSnapshot != nil && mapping.SourceSnapshot.Title != nil) ||
		!params.ReconcileStatusForUnchanged || mapping.SourceUpdatedAt == nil ||
		!SameImportTimestamp(*mapping.SourceUpdatedAt, item.UpdatedAt) ||
		!SameImportTimestamp(existing.UpdatedAt, item.UpdatedAt) {
		return false
	}
	return item.Status != existing.Status || !equalImportOptionalString(item.ClosedReason, existing.ClosedReason)
}

// WithImportedState records an upstream status applied without other fields.
func (s *SourceSnapshot) WithImportedState(incoming *SourceSnapshot) *SourceSnapshot {
	if s == nil || incoming == nil {
		return nil
	}
	updated := *s
	updated.ClosedBeforeAttach, updated.State = false, incoming.State
	return &updated
}

// ImportedStatusOnlyItem preserves unrelated scalars when the provider's
// workflow schema changes without advancing its item version.
func ImportedStatusOnlyItem(existing Issue, item ImportItem) ImportItem {
	item.Title, item.Body, item.Owner, item.Priority = existing.Title, existing.Body, existing.Owner, existing.Priority
	item.Author, item.CreatedAt, item.UpdatedAt = existing.Author, existing.CreatedAt, existing.UpdatedAt
	return item
}

// ImportedPresentationTitlePayload builds the replayable title-only correction.
func ImportedPresentationTitlePayload(source, externalID string, existing Issue, item ImportItem) (string, error) {
	payload := map[string]any{
		"source": source, "external_id": externalID,
		"updated_at": item.UpdatedAt.UTC().Format(EventTimestampFormat),
		"title":      item.Title, "old_title": existing.Title,
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("marshal import title payload: %w", err)
	}
	return string(encoded), nil
}

// ImportedCreatedAtHealedPayload builds a replayable creation-time repair.
func ImportedCreatedAtHealedPayload(source, externalID string, existing Issue, item ImportItem) (string, error) {
	payload := map[string]any{
		"source": source, "external_id": externalID,
		"created_at": item.CreatedAt.UTC().Format(EventTimestampFormat),
		"updated_at": existing.UpdatedAt.UTC().Format(EventTimestampFormat),
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("marshal created_at heal payload: %w", err)
	}
	return string(encoded), nil
}

// SourceSnapshot records the last observed values, including an empty assignee
// for unassigned issues. Labels omit the provider's own presentation labels.
type SourceSnapshot struct {
	ScheduledOn *string `json:"scheduled_on,omitzero"`
	DeadlineOn  *string `json:"deadline_on,omitzero"`
	// KeepPublishedOwner retains the native owner until the tracker assigns someone.
	KeepPublishedOwner bool `json:"keep_published_owner,omitzero"`
	// ClosedBeforeAttach marks an object that was closed upstream before its
	// publication was recorded, so the first import still closes the issue.
	ClosedBeforeAttach bool     `json:"closed_before_attach,omitzero"`
	ImportedTitle      *string  `json:"imported_title,omitzero"`
	Title              *string  `json:"title,omitzero"`
	Body               *string  `json:"body,omitzero"`
	State              *string  `json:"state,omitzero"`
	Priority           *int64   `json:"priority,omitzero"`
	Assignee           *string  `json:"assignee,omitzero"`
	Labels             []string `json:"labels,omitzero"`
	// Blocks lists the Beads issues this one blocks. Nil means not recorded.
	Blocks []string `json:"blocks,omitzero"`
	// BodyBehind marks a source version whose body an older Beads command left out.
	BodyBehind bool `json:"body_behind,omitzero"`
}

// Value encodes the snapshot as JSON text for storage.
func (s SourceSnapshot) Value() (driver.Value, error) {
	b, err := json.Marshal(s)
	return string(b), err
}

// Scan decodes a snapshot from stored JSON text.
func (s *SourceSnapshot) Scan(value any) error {
	raw, ok := value.(string)
	if !ok {
		return fmt.Errorf("unexpected source snapshot type %T", value)
	}
	return json.Unmarshal([]byte(raw), s)
}

// SnapshotImport records source fields for comparison on the next import.
func SnapshotImport(params ImportBatchParams, item ImportItem) *SourceSnapshot {
	presentationLabels, observed := params.ReconcileLabelsForUnchanged[item.ExternalID]
	if !params.SourceOwnsContent || (params.ReconcileLabelsForUnchanged != nil && !observed) {
		return nil
	}
	owner := NormalizeImportOwner(item.Owner)
	if owner == nil {
		owner = new(string)
	}
	state := item.Status
	if item.ClosedReason != nil {
		state += ":" + *item.ClosedReason
	}
	if item.ClosedAt != nil && !item.ClosedAtFromEdit {
		state += ":" + item.ClosedAt.UTC().Format(time.RFC3339Nano)
	}
	labels := slices.DeleteFunc(append([]string{}, item.Labels...), func(label string) bool {
		return slices.Contains(presentationLabels, label)
	})
	slices.Sort(labels)
	if item.SourceTitle == nil {
		item.SourceTitle = &item.Title
	}
	if item.SourceBody == nil {
		item.SourceBody = &item.Body
	}
	return &SourceSnapshot{
		Title: item.SourceTitle, ImportedTitle: &item.Title, Body: item.SourceBody, State: &state,
		Assignee: owner, Priority: item.Priority, Labels: slices.Compact(labels),
		ScheduledOn: item.ScheduledOn, DeadlineOn: item.DeadlineOn,
		Blocks: beadsBlocks(params, item),
	}
}

// ImportDateMetadata returns only the dates present at creation.
func (item ImportItem) ImportDateMetadata() map[string]jsontext.Value {
	values := make(map[string]jsontext.Value)
	for key, date := range map[string]*string{"scheduled_on": item.ScheduledOn, "deadline_on": item.DeadlineOn} {
		if date != nil && *date != "" {
			values[key], _ = json.Marshal(*date)
		}
	}
	return values
}

// ImportedDates compares dates independently of the source content version.
// A changed observation must be saved even when a local edit prevents a patch.
func ImportedDates(mapping ImportMapping, existing Issue, item ImportItem) (map[string]jsontext.Value, *SourceSnapshot) {
	if existing.DeletedAt != nil || (mapping.SourceUpdatedAt != nil && item.UpdatedAt.Before(*mapping.SourceUpdatedAt)) {
		return nil, nil
	}
	var next SourceSnapshot
	if mapping.SourceSnapshot != nil {
		next = *mapping.SourceSnapshot
	}
	var current, patch map[string]jsontext.Value
	observe := func(key string, previous, incoming *string) *string {
		if incoming == nil || equalImportOptionalString(incoming, previous) {
			return previous
		}
		if patch == nil {
			current = parseRawObject(jsontext.Value(existing.Metadata))
			patch = make(map[string]jsontext.Value)
		}
		local := scheduledString(current[key])
		if local == *incoming {
			return incoming
		}
		if *incoming == "" {
			if previous != nil && local == *previous {
				patch[key] = jsontext.Value(`null`)
			}
		} else if previous != nil || local == "" {
			patch[key], _ = json.Marshal(*incoming)
		}
		return incoming
	}
	next.ScheduledOn = observe("scheduled_on", next.ScheduledOn, item.ScheduledOn)
	next.DeadlineOn = observe("deadline_on", next.DeadlineOn, item.DeadlineOn)
	if patch == nil {
		return nil, nil
	}
	return patch, &next
}

// Mapped dates are reconciled separately, before any content changes.
func (s *SourceSnapshot) keepImportedDates(previous *SourceSnapshot) {
	s.ScheduledOn, s.DeadlineOn = nil, nil
	if previous != nil {
		s.ScheduledOn, s.DeadlineOn = previous.ScheduledOn, previous.DeadlineOn
	}
}

// ImportChangedLabels lists the labels the source added or removed since the
// last snapshot, plus its presentation labels. Nil means every label.
func ImportChangedLabels(previous, incoming *SourceSnapshot, presentationLabels []string) map[string]bool {
	if previous == nil || previous.Labels == nil || incoming == nil {
		return nil
	}
	changed := map[string]bool{}
	for _, label := range presentationLabels {
		changed[label] = true
	}
	for _, label := range slices.Concat(previous.Labels, incoming.Labels) {
		if !slices.Contains(previous.Labels, label) || !slices.Contains(incoming.Labels, label) {
			changed[label] = true
		}
	}
	return changed
}

func beadsBlocks(params ImportBatchParams, item ImportItem) []string {
	if params.Source != "beads" {
		return nil
	}
	blocks := []string{}
	for _, link := range item.Links {
		if link.Type == "blocks" {
			blocks = append(blocks, link.TargetExternalID)
		}
	}
	slices.Sort(blocks)
	return slices.Compact(blocks)
}

// AddsBlock reports whether a Beads import may add a missing blocks link between
// two issues it imported before. Beads keeps updated_at when only a dependency
// changes, so the links recorded for the blocker decide: a missing link that was
// already recorded was removed in Kata. Without a record, only a newer blocker
// adds its links.
func (s *SourceSnapshot) AddsBlock(waitingID string, newer, current bool) bool {
	if s == nil || s.Blocks == nil {
		return newer
	}
	return (newer || current) && !slices.Contains(s.Blocks, waitingID)
}

// ImportPresentationTitle reports whether to refresh a title's prefix. A local
// title keeps its own text.
func ImportPresentationTitle(mapping ImportMapping, existing Issue, item ImportItem, incoming *SourceSnapshot) bool {
	previous := mapping.SourceSnapshot
	if incoming == nil || previous == nil || previous.Title == nil {
		return ImportOwnsSameSourceVersionTitle(mapping, existing, item)
	}
	return mapping.SourceUpdatedAt != nil && SameImportTimestamp(*mapping.SourceUpdatedAt, item.UpdatedAt) && item.Title != existing.Title &&
		equalImportOptionalString(previous.Title, incoming.Title) && previous.matchesTitle(item, existing.Title)
}

func (s SourceSnapshot) matchesTitle(item ImportItem, title string) bool {
	if s.ImportedTitle != nil {
		return title == *s.ImportedTitle
	}
	// Older GitHub snapshots only recorded the unprefixed title.
	return s.Title != nil && strings.TrimSpace(strings.TrimPrefix(title, item.TitlePrefix)) == *s.Title
}

// WithPresentationTitle records a prefix change without acknowledging other source changes.
func (s *SourceSnapshot) WithPresentationTitle(title string) *SourceSnapshot {
	if s == nil || s.Title == nil {
		return nil
	}
	next := *s
	next.ImportedTitle = &title
	return &next
}

// ImportBaseline fills in fields missing from a pre-upgrade mapping without applying them.
// It also records changed blocks links, which can change without a new source version.
func ImportBaseline(mapping ImportMapping, item ImportItem, incoming *SourceSnapshot) *SourceSnapshot {
	previous := mapping.SourceSnapshot
	if incoming == nil || mapping.SourceUpdatedAt == nil || !SameImportTimestamp(*mapping.SourceUpdatedAt, item.UpdatedAt) {
		return nil
	}
	if previous != nil && previous.Title != nil {
		if incoming.Blocks == nil || (previous.Blocks != nil && slices.Equal(previous.Blocks, incoming.Blocks)) {
			return nil
		}
		next := *previous
		next.Blocks = incoming.Blocks
		return &next
	}
	baseline := *incoming
	baseline.keepImportedDates(previous)
	if previous != nil {
		baseline.KeepPublishedOwner = previous.KeepPublishedOwner
	}
	return &baseline
}

// ImportSourceNewer reports whether this observation can update the mapped issue.
func ImportSourceNewer(mapping ImportMapping, existing Issue, item ImportItem, incoming *SourceSnapshot) bool {
	if mapping.SourceUpdatedAt != nil && item.UpdatedAt.Before(*mapping.SourceUpdatedAt) {
		return false
	}
	if incoming == nil {
		return item.UpdatedAt.After(existing.UpdatedAt)
	}
	if mapping.SourceUpdatedAt == nil || !SameImportTimestamp(item.UpdatedAt, *mapping.SourceUpdatedAt) {
		return true
	}
	// Edits can share a timestamp. Older mappings lack a snapshot.
	previous := mapping.SourceSnapshot
	return previous != nil && previous.Title != nil && !mapping.fromOlderBeadsCommand(item) && (!equalImportOptionalString(previous.Title, incoming.Title) ||
		!equalImportOptionalString(previous.Body, incoming.Body) ||
		!equalImportOptionalString(previous.State, incoming.State) ||
		!equalImportOptionalString(previous.Assignee, incoming.Assignee) ||
		!equalImportOptionalInt64(previous.Priority, incoming.Priority) ||
		(item.UpdatedAtUnknown && previous.Labels != nil && !slices.Equal(previous.Labels, incoming.Labels)))
}

// ImportNeedsReopenTime limits history lookups to incoming closes that can change status.
func ImportNeedsReopenTime(mapping ImportMapping, item ImportItem, incoming *SourceSnapshot) bool {
	if incoming == nil || item.Status != "closed" {
		return false
	}
	previous := mapping.SourceSnapshot
	return (previous != nil && previous.ClosedBeforeAttach) ||
		((previous == nil || !equalImportOptionalString(previous.State, incoming.State)) && ImportSourceNewer(mapping, Issue{}, item, incoming))
}

var beadsDependencyLines = regexp.MustCompile(`(?m)(^beads_external_dependency: .*\n?)+\z`)

// BeadsSourceBody omits the trailing dependency lines the Beads importer adds:
// they can change while the Beads issue's updated_at does not.
func BeadsSourceBody(source, body string) *string {
	if source != "beads" {
		return nil
	}
	body = beadsDependencyLines.ReplaceAllString(body, "")
	return &body
}

// fromOlderBeadsCommand reports whether a Beads command that omits dates and
// body sections sent item after a newer one imported the issue.
func (m ImportMapping) fromOlderBeadsCommand(item ImportItem) bool {
	return m.Source == "beads" && m.SourceSnapshot != nil && m.SourceSnapshot.ScheduledOn != nil && item.ScheduledOn == nil
}

func (m ImportMapping) keepEditedBeadsBody(previous *string, body string, updatedAt time.Time) bool {
	return m.Source == "beads" && previous != nil && !m.SourceSnapshot.BodyBehind && equalImportOptionalTime(m.SourceUpdatedAt, &updatedAt) &&
		beadsDependencyLines.ReplaceAllString(body, "") != *previous
}

// ImportedContent merges source changes with local edits and reports whether to apply the update.
func ImportedContent(params ImportBatchParams, mapping ImportMapping, existing Issue, item ImportItem, incoming *SourceSnapshot, reopenedAt time.Time) (ImportItem, bool) {
	if recorded := mapping.SourceSnapshot; incoming != nil && item.SameSourceBody != nil && recorded != nil && recorded.Body != nil &&
		item.SameSourceBody(*recorded.Body, *incoming.Body) {
		incoming.Body = recorded.Body
	}
	newer := ImportSourceNewer(mapping, existing, item, incoming)
	if !newer || incoming == nil {
		return item, newer
	}
	previous := mapping.SourceSnapshot
	if previous == nil {
		previous = &SourceSnapshot{}
	}
	if equalImportOptionalString(previous.Title, incoming.Title) && !previous.matchesTitle(item, existing.Title) {
		item.Title = existing.Title
	}
	if mapping.fromOlderBeadsCommand(item) {
		// Its body lacks sections. Keep ours until a newer command imports again.
		incoming.Body, incoming.BodyBehind = previous.Body, true
	}
	if equalImportOptionalString(previous.Body, incoming.Body) || mapping.keepEditedBeadsBody(previous.Body, existing.Body, item.UpdatedAt) {
		item.Body = existing.Body
	}
	if !item.OccurrenceMoved && (equalImportOptionalString(previous.State, incoming.State) || (item.Status == "closed" && reopenedAt.After(*item.ClosedAt))) {
		item.Status, item.ClosedReason, item.ClosedAt = existing.Status, existing.ClosedReason, existing.ClosedAt
	}
	incoming.keepImportedDates(previous)
	incoming.KeepPublishedOwner = previous.KeepPublishedOwner && *incoming.Assignee == ""
	if incoming.KeepPublishedOwner || !params.SourceOwnsOwner && (equalImportOptionalString(previous.Assignee, incoming.Assignee) || (previous.Assignee == nil && *incoming.Assignee == "")) {
		item.Owner = existing.Owner
	} else {
		item.ClearAssignmentExpiry = true
	}
	if equalImportOptionalInt64(previous.Priority, incoming.Priority) {
		item.Priority = existing.Priority
	}
	if existing.UpdatedAt.After(item.UpdatedAt) {
		item.UpdatedAt = existing.UpdatedAt
	}
	return item, true
}

// ImportedIssueUpdatedPayload builds the scalar diff folded by import update events.
func ImportedIssueUpdatedPayload(source, externalID string, existing Issue, item ImportItem) (string, error) {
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
	closedReasonChanged := !equalImportOptionalString(existing.ClosedReason, item.ClosedReason)
	closedAtChanged := !equalImportOptionalTime(existing.ClosedAt, item.ClosedAt)
	if item.Status != existing.Status || closedReasonChanged || closedAtChanged {
		payload["status"] = item.Status
		payload["closed_reason"] = optionalStringValue(item.ClosedReason)
		payload["closed_at"] = optionalFormattedTime(item.ClosedAt)
		if item.Status == "closed" {
			payload["assignment_expires_on"] = nil
		}
	}
	if (item.ClearAssignmentExpiry || item.Status == "closed") && existing.AssignmentExpiresOn != nil {
		payload["assignment_expires_on"] = nil
	}
	if item.CreatedAt.Before(existing.CreatedAt) {
		payload["created_at"] = item.CreatedAt.UTC().Format(EventTimestampFormat)
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("marshal import event payload: %w", err)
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
// otherwise only the provider's explicit presentation labels are eligible. A
// newer row with changed labels reconciles only those.
func ImportLabelReconcileFilter(params ImportBatchParams, item ImportItem, created, sourceNewer, sourceCurrent bool, changed map[string]bool) (map[string]bool, bool) {
	if created || sourceNewer {
		return changed, true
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

// ImportSourceCurrent reports whether the export is at least as recent as the last import.
func ImportSourceCurrent(previous *time.Time, updated time.Time) bool {
	return previous != nil && (SameImportTimestamp(*previous, updated) || updated.After(*previous))
}

// ImportLinkCanPrune limits an unchanged Beads issue to replacing the blockers
// older imports made from other dependency types. The importer can't add every
// link an unchanged issue gained, so removing more would lose relationships.
// Beads records a dependency on the issue that waits, so an outdated copy of
// that issue cannot end it, even when the blocker is newer.
// peer returns a batch item and whether this export is current for it.
func ImportLinkCanPrune(source string, newer bool, issueID, linkID string, peer func(string) (ImportItem, bool)) bool {
	if source != "beads" {
		return true
	}
	target, blocks := strings.CutPrefix(linkID, issueID+":blocks:")
	if !blocks {
		return newer
	}
	item, current := peer(target)
	if newer {
		return current || item.ExternalID == ""
	}
	return current && slices.ContainsFunc(item.Links, func(link ImportLink) bool {
		return link.Type != "blocks" && link.TargetExternalID == issueID
	})
}

// ImportRelatedLinkHeir returns the batch item that still lists a relation which
// issueID dropped, and its identity for the link. Both issues can list the same
// relation, but only one of them owns the stored link.
func ImportRelatedLinkHeir(issueID, linkID string, peer func(string) (ImportItem, bool)) (heir, heirLinkID string, ok bool) {
	target, related := strings.CutPrefix(linkID, issueID+":related:")
	if !related {
		return "", "", false
	}
	item, _ := peer(target)
	link := ImportLink{Type: "related", TargetExternalID: issueID}
	if !slices.Contains(item.Links, link) {
		return "", "", false
	}
	return target, ImportLinkExternalID(target, link), true
}

// ImportParentCycleError names the source issues whose parent link closes a cycle.
func ImportParentCycleError(item ImportItem, link ImportLink) error {
	return fmt.Errorf("%w: issue %q under parent %q", ErrParentCycle, item.ExternalID, link.TargetExternalID)
}

// ImportParentCycleSkipReason is the ImportItemResult.Reason for a parent link
// that PreserveLocalParentConflicts left out because it closes a cycle.
func ImportParentCycleSkipReason(parentShortID string) string {
	return fmt.Sprintf("skipped parent %s because it would create a parent cycle", parentShortID)
}

// ImportLinkReconcileFilter selects link types eligible for this import pass.
func ImportLinkReconcileFilter(
	params ImportBatchParams,
	item ImportItem,
	created bool,
	sourceNewer, sourceCurrent bool,
) (map[string]bool, bool) {
	// Older Beads imports turned every dependency into a blocker. A current
	// export can correct those managed links without rewriting issue content.
	if created || sourceNewer || (params.Source == "beads" && sourceCurrent) {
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

// InvalidClosedReasonMessage lists the reasons accepted by ValidClosedReason.
const InvalidClosedReasonMessage = "reason must be one of done, wontfix, duplicate, superseded, or audit-no-change"

// ValidClosedReason reports whether reason identifies a supported issue closure.
func ValidClosedReason(reason string) bool {
	switch reason {
	case "done", "wontfix", "duplicate", "superseded", "audit-no-change":
		return true
	default:
		return false
	}
}

// InvalidLabelMessage describes the rule enforced by ValidLabel.
const InvalidLabelMessage = "label must match charset [a-z0-9._:-] and length 1..64"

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
