package db

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"errors"
	"fmt"
)

// WithholdPrivateLinks prepares an event that names an issue outside its shared
// project for publication when a bridge connects again. A disconnected project
// accepts links to any local issue, and the user has to remove them before the
// project can connect, but its history still names the other issues.
//
// The creation of an issue loses those links, because the hub must get it
// before any later edit. It reports true when it rewrote the event. Link
// events stay on this computer: the hub never saw the link, and the bridge's
// own peers must not be asked to accept it. Events that the hub already has
// stay as they are.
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
	switch event.Type {
	case "issue.created":
		return stripStoredCreationLinks(ctx, tx, event, rehash)
	case "issue.linked", "issue.unlinked", "issue.links_changed":
		if _, err := tx.ExecContext(ctx, `INSERT INTO meta(key,value) SELECT $1 || uid || $2,'`+federationPrivateMark+`' FROM projects WHERE id=$3
 ON CONFLICT(key) DO NOTHING`, FederationAcknowledgedEventPrefix, "."+event.UID, event.ProjectID); err != nil {
			return false, fmt.Errorf("keep link event %s local: %w", event.UID, err)
		}
	}
	return false, nil
}

func stripStoredCreationLinks(ctx context.Context, tx *sql.Tx, event Event, rehash func(eventIDs []int64) error) (bool, error) {
	var lookupErr error
	removed := false
	outside := func(issueUID string) bool {
		var own bool
		err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM issues WHERE uid=$1 AND project_id=$2)`, issueUID, event.ProjectID).Scan(&own)
		lookupErr = errors.Join(lookupErr, err)
		removed = removed || !own
		return !own
	}
	stripped, _, err := StripCrossProjectLinkAdditions(FoldEvent{UID: event.UID, Type: event.Type, Payload: jsontext.Value(event.Payload)}, outside)
	if err := errors.Join(lookupErr, err); err != nil || !removed {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE events SET payload=$1 WHERE id=$2`, string(stripped.Payload), event.ID); err != nil {
		return false, fmt.Errorf("remove private links from event %s: %w", event.UID, err)
	}
	return true, rehash([]int64{event.ID})
}
