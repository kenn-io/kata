package db

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
)

// WithholdPrivateLinks prepares an event that names an issue outside its shared
// project for publication when a bridge connects again. A disconnected project
// accepts links to any local issue, and the user has to remove them before the
// project can connect, but its history still names the other issues.
//
// The event loses those links when something else is left of it: the hub must
// get an issue's creation before any later edit, and one edit can change several
// links. It then reports true. An event about nothing but such a link stays on
// this computer: the hub never saw the link, and the bridge's own peers must not
// be asked to accept it. Events that the hub already has stay as they are.
func WithholdPrivateLinks(ctx context.Context, tx *sql.Tx, event Event, rehash func(eventIDs []int64) error) (bool, error) {
	var unpublished bool
	//nolint:gosec // G202: only fixed fragments are concatenated; values are bound.
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM events e WHERE e.id=$1 AND `+FederationUnresolvedEventSQL("e")+`
 AND NOT EXISTS(SELECT 1 FROM federation_event_provenance r JOIN projects p ON p.uid=r.project_uid WHERE p.id=e.project_id AND r.event_uid=e.uid))`, event.ID).Scan(&unpublished); err != nil {
		return false, fmt.Errorf("check publication of event %s: %w", event.UID, err)
	}
	if !unpublished {
		return false, nil
	}
	var lookupErr error
	removed := false
	outside := func(issueUID string) bool {
		var own bool
		err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM issues WHERE uid=$1 AND project_id=$2)`, issueUID, event.ProjectID).Scan(&own)
		lookupErr = errors.Join(lookupErr, err)
		removed = removed || !own
		return !own
	}
	var payload jsontext.Value
	var err error
	switch event.Type {
	case "issue.created":
		var stripped FoldEvent
		stripped, _, err = StripCrossProjectLinkAdditions(FoldEvent{UID: event.UID, Type: event.Type, Payload: jsontext.Value(event.Payload)}, outside)
		payload = stripped.Payload
	case "issue.links_changed":
		payload, err = stripLinksChanged(event, outside)
	case "issue.linked", "issue.unlinked":
	default:
		return false, nil
	}
	if err := errors.Join(lookupErr, err); err != nil {
		return false, err
	}
	if payload == nil {
		if _, err := tx.ExecContext(ctx, `INSERT INTO meta(key,value) SELECT $1 || uid || $2,'`+federationPrivateMark+`' FROM projects WHERE id=$3
 ON CONFLICT(key) DO NOTHING`, FederationAcknowledgedEventPrefix, "."+event.UID, event.ProjectID); err != nil {
			return false, fmt.Errorf("keep link event %s local: %w", event.UID, err)
		}
		return false, nil
	}
	if !removed {
		return false, nil
	}
	if _, err := tx.ExecContext(ctx, `UPDATE events SET payload=$1 WHERE id=$2`, string(payload), event.ID); err != nil {
		return false, fmt.Errorf("remove private links from event %s: %w", event.UID, err)
	}
	return true, rehash([]int64{event.ID})
}

// stripLinksChanged removes every change that names an outside issue, with the
// short ID shown for it. It returns nil when no change is left.
func stripLinksChanged(event Event, outside func(issueUID string) bool) (jsontext.Value, error) {
	var changes linksChangedWirePayload
	if err := json.Unmarshal([]byte(event.Payload), &changes); err != nil {
		return nil, fmt.Errorf("decode link changes of event %s: %w", event.UID, err)
	}
	var left bool
	parent := func(shortID, uid *string) (*string, *string) {
		if uid == nil || outside(*uid) {
			return nil, nil
		}
		left = true
		return shortID, uid
	}
	peers := func(shortIDs, uids []string) ([]string, []string) {
		var keptShortIDs, kept []string
		for i, uid := range uids {
			if outside(uid) {
				continue
			}
			left = true
			kept = append(kept, uid)
			if len(shortIDs) == len(uids) {
				keptShortIDs = append(keptShortIDs, shortIDs[i])
			}
		}
		return keptShortIDs, kept
	}
	changes.ParentSet, changes.ParentSetUID = parent(changes.ParentSet, changes.ParentSetUID)
	changes.ParentRemoved, changes.ParentRemovedUID = parent(changes.ParentRemoved, changes.ParentRemovedUID)
	changes.BlocksAdded, changes.BlocksAddedUIDs = peers(changes.BlocksAdded, changes.BlocksAddedUIDs)
	changes.BlocksRemoved, changes.BlocksRemovedUIDs = peers(changes.BlocksRemoved, changes.BlocksRemovedUIDs)
	changes.BlockedByAdded, changes.BlockedByAddedUIDs = peers(changes.BlockedByAdded, changes.BlockedByAddedUIDs)
	changes.BlockedByRemoved, changes.BlockedByRemovedUIDs = peers(changes.BlockedByRemoved, changes.BlockedByRemovedUIDs)
	changes.RelatedAdded, changes.RelatedAddedUIDs = peers(changes.RelatedAdded, changes.RelatedAddedUIDs)
	changes.RelatedRemoved, changes.RelatedRemovedUIDs = peers(changes.RelatedRemoved, changes.RelatedRemovedUIDs)
	if !left {
		return nil, nil
	}
	return json.Marshal(changes)
}
