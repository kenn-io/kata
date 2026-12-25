package db

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"strings"
	"time"

	"go.kenn.io/kata/internal/uid"
)

// AdoptionClose keeps the original close identity and ordering across adoption.
type AdoptionClose struct {
	IssueID    int64                     `json:"-"`
	IssueUID   string                    `json:"-"`
	UID        string                    `json:"close_uid"`
	Author     string                    `json:"author"`
	CreatedAt  time.Time                 `json:"created_at"`
	PhysicalMS int64                     `json:"hlc_physical_ms"`
	Counter    int64                     `json:"hlc_counter"`
	Payload    map[string]jsontext.Value `json:",embed"`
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

// RelayEventSQL selects the events a relay may pass on.
func RelayEventSQL(e string) string {
	return fmt.Sprintf(`%s.type IN (%s) AND NOT %s`, e, FederationPushEventTypesSQL(), relayLocalHistorySQL(e))
}

// History from before a join stays local: it has no introduction before it,
// and is a historical close or belongs to a task that moved out.
func relayLocalHistorySQL(e string) string {
	return fmt.Sprintf(`(%[1]s.type IN ('issue.closed','issue.reopened','issue.updated','issue.restated')
 AND ((%[1]s.type='issue.closed' AND %[1]s.hlc_physical_ms>=%[2]d AND %[1]s.hlc_physical_ms<%[3]d)
  OR NOT EXISTS (SELECT 1 FROM issues o WHERE o.uid=%[1]s.issue_uid AND o.project_id=%[1]s.project_id))
 AND NOT EXISTS (SELECT 1 FROM events n WHERE n.project_id=%[1]s.project_id AND n.issue_uid=%[1]s.issue_uid
  AND n.type IN ('issue.created','issue.snapshot') AND n.id<%[1]s.id))`,
		e, int64(importedCloseClockFloor), int64(ImportedCloseClockLimit))
}

// A relay reset keeps catalog and local history, which no receipt can restore.
var (
	DeleteRelayResetEventsSQL = `DELETE FROM events WHERE project_id=$1 AND NOT (((type IN (` + RelayResetRetainedEventTypesSQL() + `) AND issue_uid IS NULL AND issue_id IS NULL)
		OR ` + relayLocalHistorySQL("events") + `) AND NOT EXISTS(SELECT 1 FROM federation_event_provenance p WHERE p.project_uid=$2 AND p.event_uid=events.uid))`
	DetachRelayResetEventsSQL = `UPDATE events SET issue_id=NULL,related_issue_id=NULL WHERE project_id=$1 AND issue_id IN (SELECT id FROM issues WHERE project_id=$1)`
	// A purged task leaves no issue in any project, so its local history goes too.
	DeletePurgedRelayHistorySQL = `DELETE FROM events WHERE project_id=$1 AND ` + relayLocalHistorySQL("events") + ` AND NOT EXISTS (SELECT 1 FROM issues WHERE uid=events.issue_uid)`
)

// MarkAdoptionClosesSQL turns retained closes into history, as on the hub.
var MarkAdoptionClosesSQL = fmt.Sprintf(`UPDATE events SET hlc_physical_ms=hlc_physical_ms/1000 WHERE project_id=$1 AND `+adoptionCloseSQL+` AND hlc_physical_ms>=%d`, int64(ImportedCloseClockLimit))

// ReplaceRetainedClose drops the retained copy of a close the hub sends as a
// live event, which then decides status again.
func ReplaceRetainedClose(ctx context.Context, tx Transaction, event RemoteEvent) error {
	if event.Type != "issue.closed" || IsImportedClose(event.Type, event.HLCPhysicalMS) {
		return nil
	}
	_, err := tx.ExecContext(ctx, `DELETE FROM events WHERE uid=$1 AND type='issue.closed' AND hlc_physical_ms>=$2 AND hlc_physical_ms<$3`, event.EventUID, importedCloseClockFloor, ImportedCloseClockLimit)
	return err
}

// IsRetainedCloseEcho reports whether the hub sent the live copy of a close
// this computer kept as history when it joined.
func IsRetainedCloseEcho(existing Event, remote RemoteEvent) bool {
	return IsImportedClose(existing.Type, existing.HLCPhysicalMS) && remote.Type == existing.Type &&
		remote.HLCPhysicalMS/1000 == existing.HLCPhysicalMS && remote.HLCCounter == existing.HLCCounter &&
		remote.OriginInstanceUID == existing.OriginInstanceUID && remote.Actor == existing.Actor &&
		stringPointersEqual(existing.IssueUID, remote.IssueUID)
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
func AdoptionCloses(ctx context.Context, tx projectStreamResetQuery, p AdoptProjectIntoFederationParams) ([]AdoptionClose, error) {
	if p.LocalCloses {
		return nil, nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT (SELECT id FROM issues WHERE uid=events.issue_uid),issue_uid,uid,actor,created_at,hlc_physical_ms,hlc_counter,payload FROM events WHERE `+adoptionCloseSQL+` ORDER BY events.id`, p.ProjectID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []AdoptionClose
	for rows.Next() {
		var created, payload string
		var c AdoptionClose
		if err := rows.Scan(&c.IssueID, &c.IssueUID, &c.UID, &c.Author, &created, &c.PhysicalMS, &c.Counter, &payload); err != nil {
			return nil, err
		}
		c.CreatedAt, err = ParseFederatedTimestamp(created)
		if err != nil {
			return nil, err
		}
		required, err := PayloadRequiredFeatures("issue.close_history", payload)
		if err != nil {
			return nil, err
		}
		if err := RequireEventFeatures(p.HubEventFeatures, required); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(payload), &c.Payload); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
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
