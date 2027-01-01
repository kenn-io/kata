package db

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"strings"
	"time"

	"go.kenn.io/kata/internal/uid"
)

// AdoptionClose keeps the original close identity and ordering across adoption.
type AdoptionClose struct {
	IssueID           int64                     `json:"-"`
	IssueUID          string                    `json:"-"`
	UID               string                    `json:"close_uid"`
	OriginInstanceUID string                    `json:"origin_instance_uid,omitempty"`
	Author            string                    `json:"author"`
	CreatedAt         time.Time                 `json:"created_at"`
	PhysicalMS        int64                     `json:"hlc_physical_ms"`
	Counter           int64                     `json:"hlc_counter"`
	Payload           map[string]jsontext.Value `json:",embed"`
}

// A close follows its issue even when it was recorded in a former project.
const adoptionCloseSQL = `type='issue.closed' AND issue_uid IN (SELECT uid FROM issues WHERE project_id=$1)`

// A task that moved out keeps its status changes here, beside the closes.
// Imports and hub restatements record one only as a status in the payload.
const retainedAdoptionEventSQL = `(type IN ('issue.closed','close.throttled') OR ((type='issue.reopened' OR (type IN ('issue.updated','issue.restated') AND payload LIKE '%"status":%')) AND NOT EXISTS (SELECT 1 FROM issues WHERE project_id=$1 AND uid=events.issue_uid)))`

// AdoptionRetainedEventIDsSQL selects events to rehash when the project UID changes.
const AdoptionRetainedEventIDsSQL = `SELECT id FROM events WHERE project_id=$1 AND ` + retainedAdoptionEventSQL

// DeleteAdoptionEventsSQL retains original closes even if the spoke leaves before uploading.
const DeleteAdoptionEventsSQL = `DELETE FROM events WHERE project_id=$1 AND NOT ` + retainedAdoptionEventSQL

// MarkAdoptionClosesSQL turns retained closes into history, as on the hub.
var MarkAdoptionClosesSQL = fmt.Sprintf(`UPDATE events SET hlc_physical_ms=hlc_physical_ms/1000 WHERE project_id=$1 AND `+adoptionCloseSQL+` AND hlc_physical_ms>=%d`, int64(ImportedCloseClockLimit))

// ReplaceRetainedClose drops the retained copy of a close the hub sends as a
// live event, which then decides status again. It reports whether a retained
// copy was replaced.
func ReplaceRetainedClose(ctx context.Context, tx Transaction, event RemoteEvent) (bool, error) {
	if event.Type != "issue.closed" || IsImportedClose(event.Type, event.HLCPhysicalMS) {
		return false, nil
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM events WHERE uid=$1 AND type='issue.closed' AND hlc_physical_ms>=$2 AND hlc_physical_ms<$3`, event.EventUID, importedCloseClockFloor, ImportedCloseClockLimit)
	if err != nil {
		return false, err
	}
	rows, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return rows > 0, nil
}

// IsRetainedCloseEcho reports whether the hub sent the live copy of a close
// this computer kept as history when it joined.
func IsRetainedCloseEcho(existing Event, remote RemoteEvent) bool {
	return IsImportedClose(existing.Type, existing.HLCPhysicalMS) && remote.Type == existing.Type &&
		remote.HLCPhysicalMS/1000 == existing.HLCPhysicalMS && remote.HLCCounter == existing.HLCCounter &&
		remote.OriginInstanceUID == existing.OriginInstanceUID && remote.Actor == existing.Actor &&
		StringPointersEqual(existing.IssueUID, remote.IssueUID)
}

// AdoptionCloseFeatures reports the hub feature needed to preserve existing closes.
func AdoptionCloseFeatures(ctx context.Context, tx Transaction, projectID int64) (string, error) {
	var found bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM events WHERE `+adoptionCloseSQL+`)`, projectID).Scan(&found); err != nil {
		return "", err
	}
	if found {
		return AdoptionClosesEventFeature, nil
	}
	return "", nil
}

// AdoptionCloses includes earlier closes even if the issue was reopened.
func AdoptionCloses(ctx context.Context, tx projectStreamResetQuery, projectID int64, hubFeatures string) ([]AdoptionClose, error) {
	includeOrigin := RequireEventFeatures(hubFeatures, BaselineClosesEventFeature) == nil
	rows, err := tx.QueryContext(ctx, `SELECT (SELECT id FROM issues WHERE uid=events.issue_uid),issue_uid,uid,origin_instance_uid,actor,created_at,hlc_physical_ms,hlc_counter,payload FROM events WHERE `+adoptionCloseSQL+` ORDER BY events.id`, projectID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []AdoptionClose
	for rows.Next() {
		var created, payload string
		var c AdoptionClose
		if err := rows.Scan(&c.IssueID, &c.IssueUID, &c.UID, &c.OriginInstanceUID, &c.Author, &created, &c.PhysicalMS, &c.Counter, &payload); err != nil {
			return nil, err
		}
		if !includeOrigin {
			c.OriginInstanceUID = ""
		}
		c.CreatedAt, err = ParseFederatedTimestamp(created)
		if err != nil {
			return nil, err
		}
		required, err := PayloadRequiredFeatures("issue.close_history", payload)
		if err != nil {
			return nil, err
		}
		if err := RequireEventFeatures(hubFeatures, required); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(payload), &c.Payload); err != nil {
			return nil, err
		}
		delete(c.Payload, "origin_instance_uid")
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// BaselineEffectiveCloses returns the current effective close event (recorded
// in projectID) for each currently-closed issue in issues, plus the
// effective_close_uid value to write into each closed issue's baseline
// snapshot: the close UID when recorded in projectID, BaselineNoEffectiveClose
// when the issue has no effective close, or omitted ("") when the effective
// close lives in another project before a move so instances holding that
// former project's retained close can still resolve it without leaking cross-
// project close bodies into projectID's baseline.
func BaselineEffectiveCloses(ctx context.Context, tx projectStreamResetQuery, projectID int64, issues []Issue, postgres bool) ([]AdoptionClose, map[string]string, error) {
	closedUIDs := make([]string, 0, len(issues))
	for _, issue := range issues {
		if issue.Status == "closed" {
			closedUIDs = append(closedUIDs, issue.UID)
		}
	}
	if len(closedUIDs) == 0 {
		return nil, nil, nil
	}
	eventTypes := FoldStatusEventTypes()
	var (
		query string
		args  []any
	)
	if postgres {
		query = `SELECT e.uid, e.origin_instance_uid, e.project_id, p.uid, e.issue_uid,
 COALESCE(e.related_issue_uid, ''), e.type, e.actor, e.payload, e.hlc_physical_ms,
 e.hlc_counter, CAST(e.created_at AS TEXT)
 FROM events e JOIN projects p ON p.id=e.project_id
 WHERE e.issue_uid = ANY($1::text[]) AND e.type = ANY($2::text[])
 ORDER BY e.id ASC`
		args = []any{closedUIDs, eventTypes}
	} else {
		encoded, err := json.Marshal(closedUIDs)
		if err != nil {
			return nil, nil, err
		}
		placeholders := make([]string, len(eventTypes))
		args = make([]any, 0, 1+len(eventTypes))
		args = append(args, string(encoded))
		for i, eventType := range eventTypes {
			placeholders[i] = fmt.Sprintf("$%d", i+2)
			args = append(args, eventType)
		}
		query = `SELECT e.uid, e.origin_instance_uid, e.project_id, p.uid, e.issue_uid,
 COALESCE(e.related_issue_uid, ''), e.type, e.actor, e.payload, e.hlc_physical_ms,
 e.hlc_counter, CAST(e.created_at AS TEXT)
 FROM events e JOIN projects p ON p.id=e.project_id
 WHERE e.issue_uid IN (SELECT value FROM json_each($1))
   AND e.type IN (` + strings.Join(placeholders, ",") + `)
 ORDER BY e.id ASC`
	}
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, nil, fmt.Errorf("read baseline effective closes: %w", err)
	}
	type storedClose struct {
		uid               string
		originInstanceUID string
		actor             string
		createdAt         string
		physicalMS        int64
		counter           int64
		payload           string
	}
	var foldEvents []FoldEvent
	closesByUID := make(map[string]storedClose)
	otherProjectCloses := make(map[string]bool)
	for rows.Next() {
		var (
			evUID, originUID, projUID, issueUID, relatedUID, kind, actor, payload, createdAt string
			evProjectID, physicalMS, counter                                                 int64
			issueUIDNull                                                                     sql.NullString
		)
		if err := rows.Scan(&evUID, &originUID, &evProjectID, &projUID, &issueUIDNull, &relatedUID, &kind, &actor, &payload, &physicalMS, &counter, &createdAt); err != nil {
			_ = rows.Close()
			return nil, nil, fmt.Errorf("scan baseline effective close: %w", err)
		}
		if issueUIDNull.Valid {
			issueUID = issueUIDNull.String
		}
		foldEvents = append(foldEvents, FoldEvent{
			UID:               evUID,
			OriginInstanceUID: originUID,
			ProjectUID:        projUID,
			IssueUID:          issueUID,
			RelatedIssueUID:   relatedUID,
			Type:              kind,
			Actor:             actor,
			Payload:           jsontext.Value(payload),
			HLCPhysicalMS:     physicalMS,
			HLCCounter:        counter,
			CreatedAt:         createdAt,
		})
		if kind == "issue.closed" {
			if evProjectID == projectID {
				closesByUID[evUID] = storedClose{
					uid:               evUID,
					originInstanceUID: originUID,
					actor:             actor,
					createdAt:         createdAt,
					physicalMS:        physicalMS,
					counter:           counter,
					payload:           payload,
				}
			} else {
				otherProjectCloses[evUID] = true
			}
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, nil, fmt.Errorf("iterate baseline effective closes: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, nil, fmt.Errorf("close baseline effective closes: %w", err)
	}
	folded := FoldEvents(foldEvents).Issues
	out := make([]AdoptionClose, 0, len(closedUIDs))
	effectiveCloseByIssue := make(map[string]string, len(closedUIDs))
	for _, issue := range issues {
		if issue.Status != "closed" {
			continue
		}
		state := folded[issue.UID]
		if state.Status != "closed" || state.StatusIntentUID == "" {
			effectiveCloseByIssue[issue.UID] = BaselineNoEffectiveClose
			continue
		}
		if otherProjectCloses[state.StatusIntentUID] {
			// Effective close lives in another project before a move; leave
			// effective_close_uid omitted so instances retaining that close
			// still resolve it while projectID's baseline emits no cross-project close.
			continue
		}
		raw, ok := closesByUID[state.StatusIntentUID]
		if !ok || !uid.Valid(raw.uid) || strings.TrimSpace(raw.actor) == "" || raw.physicalMS <= 0 || raw.counter < 0 {
			effectiveCloseByIssue[issue.UID] = BaselineNoEffectiveClose
			continue
		}
		createdAt, err := ParseFederatedTimestamp(raw.createdAt)
		if err != nil {
			return nil, nil, err
		}
		var payloadMap map[string]jsontext.Value
		if err := json.Unmarshal([]byte(raw.payload), &payloadMap); err != nil {
			return nil, nil, err
		}
		delete(payloadMap, "origin_instance_uid")
		effectiveCloseByIssue[issue.UID] = raw.uid
		out = append(out, AdoptionClose{
			IssueID:           issue.ID,
			IssueUID:          issue.UID,
			UID:               raw.uid,
			OriginInstanceUID: raw.originInstanceUID,
			Author:            raw.actor,
			CreatedAt:         createdAt,
			PhysicalMS:        raw.physicalMS,
			Counter:           raw.counter,
			Payload:           payloadMap,
		})
	}
	return out, effectiveCloseByIssue, nil
}

// ImportedCloseClockLimit separates imported clocks in seconds from local clocks in milliseconds.
// Keep the timestamp in seconds on subsequent adoptions too.
const (
	importedCloseClockFloor = 1_000_000_000
	ImportedCloseClockLimit = 10_000_000_000
)

// IsImportedClose identifies historical closes by their clock units.
func IsImportedClose(kind string, physicalMS int64) bool {
	return kind == "issue.closed" && physicalMS >= importedCloseClockFloor && physicalMS < ImportedCloseClockLimit
}

// IsImportedCloseSQL returns a SQL predicate matching historical imported closes.
func IsImportedCloseSQL(alias string) string {
	return fmt.Sprintf("(%s.type='issue.closed' AND %s.hlc_physical_ms>=%d AND %s.hlc_physical_ms<%d)",
		alias, alias, importedCloseClockFloor, alias, ImportedCloseClockLimit)
}

// HistoryPayload encodes the original close inside an adoption snapshot.
func (c AdoptionClose) HistoryPayload() (string, error) {
	raw, err := json.Marshal(c)
	return string(raw), err
}

// FreshAdoptionRetryError reports a new event after the baseline was accepted.
func FreshAdoptionRetryError(item RemoteEvent) error {
	return fmt.Errorf("%w: adoption baseline retry contains fresh event %s", ErrFederationIngestValidation, item.EventUID)
}

// ValidateAdoptionCloseRetry checks that the original close is already stored.
func ValidateAdoptionCloseRetry(ctx context.Context, tx Transaction, item RemoteEvent) error {
	event, err := AdoptionCloseEvent(item)
	if err != nil {
		return err
	}
	var exists bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM events WHERE uid=$1 AND type='issue.closed')`, event.EventUID).Scan(&exists); err != nil {
		return err
	}
	if !exists {
		return FreshAdoptionRetryError(item)
	}
	return nil
}

// ImportAdoptionCloses runs after authorization and projection. Only the
// baseline cursor advances; historical closes never enter the hook queue.
func ImportAdoptionCloses(ctx context.Context, tx Transaction, history []RemoteEvent, result *FederationIngestResult, insert func(RemoteEvent) (bool, error)) error {
	for _, item := range history {
		event, err := AdoptionCloseEvent(item)
		if err != nil {
			return err
		}
		var exists bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM events WHERE uid=$1)`, event.EventUID).Scan(&exists); err != nil {
			return err
		}
		if exists {
			result.Duplicates++
			continue
		}
		if _, err := insert(event); err != nil {
			return err
		}
		result.Accepted++
	}
	return nil
}

// AdoptionCloseEvent unwraps an authorized baseline item into ordinary history.
func AdoptionCloseEvent(item RemoteEvent) (RemoteEvent, error) {
	var c AdoptionClose
	if err := json.Unmarshal(item.Payload, &c); err != nil || !uid.Valid(c.UID) || strings.TrimSpace(c.Author) == "" || c.CreatedAt.IsZero() || c.PhysicalMS <= 0 || c.Counter < 0 {
		return RemoteEvent{}, fmt.Errorf("%w: invalid adoption close %s", ErrFederationIngestValidation, item.EventUID)
	}
	if c.OriginInstanceUID != "" {
		if !uid.Valid(c.OriginInstanceUID) {
			return RemoteEvent{}, fmt.Errorf("%w: invalid adoption close origin %s", ErrFederationIngestValidation, item.EventUID)
		}
		item.OriginInstanceUID = c.OriginInstanceUID
	}
	if c.PhysicalMS >= ImportedCloseClockLimit {
		c.PhysicalMS /= 1000
	}
	item.Type, item.EventUID, item.Actor, item.CreatedAt = "issue.closed", c.UID, c.Author, c.CreatedAt
	item.HLCPhysicalMS, item.HLCCounter = c.PhysicalMS, c.Counter
	var err error
	item.Payload, err = json.Marshal(c.Payload)
	if err != nil {
		return RemoteEvent{}, err
	}
	if err := ValidateFederationEntries(item.Type, item.EventUID, item.Payload); err != nil {
		return RemoteEvent{}, err
	}
	item.ContentHash, err = RemoteEventContentHash(item)
	return item, err
}

type federationHubPulledKey struct{}

// WithFederationHubPulled marks an InsertRemoteEvents call whose batch was
// pulled directly from a hub, allowing live own-origin events restored by the
// hub (for example during move backfill after a baseline reset) to be recorded
// as acknowledged without affecting direct InsertRemoteEvent callers.
func WithFederationHubPulled(ctx context.Context) context.Context {
	return context.WithValue(ctx, federationHubPulledKey{}, true)
}

// FederationHubPulled reports whether ctx marks a hub pull batch.
func FederationHubPulled(ctx context.Context) bool {
	pulled, _ := ctx.Value(federationHubPulledKey{}).(bool)
	return pulled
}
