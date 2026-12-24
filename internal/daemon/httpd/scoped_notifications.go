package httpd

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"

	"github.com/danielgtaylor/huma/v2"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/notification"
)

// Notification references can appear in snapshots and in both sides of an
// event diff. Project them at the common response boundary so new read routes
// cannot accidentally bypass the same authorization policy.
func scopedNotificationTransformer(store db.Storage) func(huma.Context, string, any) (any, error) {
	return func(hctx huma.Context, _ string, value any) (any, error) {
		ctx := hctx.Context()
		if !NotificationReadRestricted(ctx) || federationReplicationOperation(hctx.Operation()) {
			return value, nil
		}
		raw, err := json.Marshal(value)
		if err != nil {
			return nil, err
		}
		projected, err := ProjectNotificationJSON(ctx, store, raw)
		if err != nil {
			return nil, err
		}
		return projected, nil
	}
}

// federationReplicationOperation reports routes that serve replicated events
// and project state to a federation peer. The peer is authorized for the whole
// project and checks each payload against its content hash, so the payloads
// must leave verbatim.
func federationReplicationOperation(operation *huma.Operation) bool {
	if operation == nil {
		return false
	}
	switch operation.OperationID {
	case "pollFederationProjectEvents", "getFederationProjectMetadata",
		"offerRelayDeliveries", "getRelayReset":
		return true
	default:
		return false
	}
}

// NotificationReadRestricted reports whether the caller sees only part of the
// notifications.
func NotificationReadRestricted(ctx context.Context) bool {
	_, projectRestricted := db.AuthorizedProjects(ctx)
	return IssueScopeFromContext(ctx) != nil || projectRestricted || HostAccessGoverns(ctx)
}

func notificationIssueReadable(ctx context.Context, store db.Storage, issueID int64) (bool, error) {
	issue, err := store.IssueByID(ctx, issueID)
	if errors.Is(err, db.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	project, err := store.ProjectByID(ctx, issue.ProjectID)
	if errors.Is(err, db.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if project.DeletedAt != nil {
		return false, nil
	}
	return notificationProjectReadable(ctx, issue.ProjectID, issue.ProjectUID)
}

// ProjectNotificationJSON removes notification targets the caller cannot read.
func ProjectNotificationJSON(ctx context.Context, store db.Storage, raw jsontext.Value) (jsontext.Value, error) {
	return projectNotificationJSONWithWalker(ctx, store, raw, WalkNotificationJSON)
}

// ProjectNotificationEventPayload removes notification targets that the caller
// may not read from event's payload.
func ProjectNotificationEventPayload(ctx context.Context, store db.Storage, event db.Event) (jsontext.Value, error) {
	return projectNotificationJSONWithWalker(ctx, store, jsontext.Value(event.Payload), func(
		raw jsontext.Value, keep func(jsontext.Value) (bool, error),
	) (jsontext.Value, error) {
		return notification.WalkEventPayload(raw, event.Type, keep)
	})
}

type notificationJSONWalker func(
	jsontext.Value, func(jsontext.Value) (bool, error),
) (jsontext.Value, error)

func projectNotificationJSONWithWalker(
	ctx context.Context,
	store db.Storage,
	raw jsontext.Value,
	walk notificationJSONWalker,
) (jsontext.Value, error) {
	// A slot key either appears literally or hides behind a JSON escape, at
	// any string-encoding depth. Most responses have neither and skip the
	// decode entirely.
	if !NotificationReadRestricted(ctx) ||
		(!bytes.Contains(raw, []byte(notification.KeyPrefix)) && !bytes.Contains(raw, []byte(`\u`))) {
		return raw, nil
	}
	uids, issueUIDs := map[string]bool{}, map[string]bool{}
	_, err := walk(raw, func(slot jsontext.Value) (bool, error) {
		for _, uid := range notification.References(slot) {
			uids[uid] = true
		}
		for _, uid := range notification.IssueReferences(slot) {
			issueUIDs[uid] = true
		}
		return true, nil
	})
	if err != nil {
		return nil, err
	}
	if len(uids) == 0 && len(issueUIDs) == 0 {
		return raw, nil
	}
	targets := make([]string, 0, len(uids))
	for uid := range uids {
		targets = append(targets, uid)
	}
	ids, err := store.CommentIssueIDsByUIDs(ctx, targets)
	if err != nil {
		return nil, err
	}
	blockers, err := notificationBlockersByUIDs(ctx, store, issueUIDs)
	if err != nil {
		return nil, err
	}
	allowed, scoped, err := IssueScopedAllowedIDSet(ctx, store)
	if err != nil {
		return nil, err
	}
	readable := make(map[int64]bool)
	blockerReadable := make(map[int64]bool)
	return walk(raw, func(slot jsontext.Value) (bool, error) {
		for _, uid := range notification.References(slot) {
			id, ok := ids[uid]
			if !ok {
				return false, nil
			}
			if _, ok := allowed[id]; scoped && !ok {
				return false, nil
			}
			visible, known := readable[id]
			if !known {
				visible, err = notificationIssueReadable(ctx, store, id)
				if err != nil {
					return false, err
				}
				readable[id] = visible
			}
			if !visible {
				return false, nil
			}
			db.RecordIssueScopeTarget(ctx, id)
		}
		for _, uid := range notification.IssueReferences(slot) {
			blocker, ok := blockers[uid]
			if !ok {
				return false, nil
			}
			if _, ok := allowed[blocker.ID]; scoped && !ok {
				return false, nil
			}
			visible, known := blockerReadable[blocker.ID]
			if !known {
				visible, err = notificationProjectReadable(ctx, blocker.ProjectID, blocker.ProjectUID)
				if err != nil {
					return false, err
				}
				blockerReadable[blocker.ID] = visible
			}
			if !visible {
				return false, nil
			}
			db.RecordIssueScopeTarget(ctx, blocker.ID)
		}
		return true, nil
	})
}

// notificationBlockersByUIDs resolves the blockers an unblock request lists,
// all in the request's own project. A deleted blocker still departed and still
// resolves, so a project-restricted caller or a host that reads the issue sees
// the request. The lookup applies the caller's scope: an issue-scoped token
// sees it only when every blocker is a live issue in its subtree, since deleted
// issues are outside every subtree. notification.OtherProjectBlocker resolves to
// nothing, so a request with a blocker in another project is always hidden.
func notificationBlockersByUIDs(ctx context.Context, store db.Storage, uids map[string]bool) (map[string]db.Issue, error) {
	if len(uids) == 0 {
		return nil, nil
	}
	list := make([]string, 0, len(uids))
	for uid := range uids {
		list = append(list, uid)
	}
	return store.IssuesByUIDs(ctx, list, db.IncludeDeletedYes)
}

// WalkNotificationJSON visits the notification references in raw and drops the
// ones keep rejects. Only event payload and metadata strings are decoded as
// JSON. Bodies and other user strings remain opaque, including strings that
// resemble JSON.
func WalkNotificationJSON(raw jsontext.Value, keep func(jsontext.Value) (bool, error)) (jsontext.Value, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return raw, nil
	}
	switch raw[0] {
	case '{':
		var object map[string]jsontext.Value
		if err := json.Unmarshal(raw, &object); err != nil {
			return nil, err
		}
		var eventType string
		_ = json.Unmarshal(object["type"], &eventType)
		for key, value := range object {
			var err error
			switch key {
			case "metadata":
				value, err = walkNotificationMetadata(value, keep)
			case "payload":
				value, err = notification.WalkEventPayload(value, eventType, keep)
			default:
				value, err = WalkNotificationJSON(value, keep)
			}
			if err != nil {
				return nil, err
			}
			object[key] = value
		}
		return json.Marshal(object, json.Deterministic(true))
	case '[':
		var items []jsontext.Value
		if err := json.Unmarshal(raw, &items); err != nil {
			return nil, err
		}
		for i, v := range items {
			var err error
			items[i], err = WalkNotificationJSON(v, keep)
			if err != nil {
				return nil, err
			}
		}
		return json.Marshal(items)
	default:
		return raw, nil
	}
}

func walkNotificationMetadata(raw jsontext.Value, keep func(jsontext.Value) (bool, error)) (jsontext.Value, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return raw, nil
	}
	if raw[0] == '"' {
		var encoded string
		if err := json.Unmarshal(raw, &encoded); err != nil {
			return nil, err
		}
		if !jsontext.Value(encoded).IsValid() {
			return raw, nil
		}
		projected, err := walkNotificationMetadata(jsontext.Value(encoded), keep)
		if err != nil {
			return nil, err
		}
		return json.Marshal(string(projected))
	}
	if raw[0] != '{' {
		return raw, nil
	}
	var slots map[string]jsontext.Value
	if err := json.Unmarshal(raw, &slots); err != nil {
		return nil, err
	}
	return notification.WalkSlots(slots, keep)
}

// NotificationEventStillVisible reports whether the caller may still read the
// event's notification targets. Stream frames recheck notification targets after page projection, immediately
// before release. Membership read during projection is only a snapshot.
func NotificationEventStillVisible(ctx context.Context, store db.Storage, event db.Event) (bool, error) {
	if !NotificationReadRestricted(ctx) {
		return true, nil
	}
	var uids, issueUIDs []string
	_, err := notification.WalkEventPayload(jsontext.Value(event.Payload), event.Type, func(slot jsontext.Value) (bool, error) {
		uids = append(uids, notification.References(slot)...)
		issueUIDs = append(issueUIDs, notification.IssueReferences(slot)...)
		return true, nil
	})
	if err != nil {
		return false, err
	}
	if len(uids) == 0 && len(issueUIDs) == 0 {
		return true, nil
	}
	targets, err := store.CommentIssueIDsByUIDs(ctx, uids)
	if err != nil {
		return false, err
	}
	named := make(map[string]bool, len(issueUIDs))
	for _, uid := range issueUIDs {
		named[uid] = true
	}
	blockers, err := notificationBlockersByUIDs(ctx, store, named)
	if err != nil {
		return false, err
	}
	var ids []int64
	seen := make(map[int64]bool)
	for _, uid := range uids {
		id, ok := targets[uid]
		if !ok {
			return false, nil
		}
		if !seen[id] {
			readable, err := notificationIssueReadable(ctx, store, id)
			if err != nil || !readable {
				return false, err
			}
			seen[id] = true
			ids = append(ids, id)
		}
	}
	for _, uid := range issueUIDs {
		blocker, ok := blockers[uid]
		if !ok {
			return false, nil
		}
		if !seen[blocker.ID] {
			readable, err := notificationProjectReadable(ctx, blocker.ProjectID, blocker.ProjectUID)
			if err != nil || !readable {
				return false, err
			}
			seen[blocker.ID] = true
			ids = append(ids, blocker.ID)
		}
	}
	if scope := IssueScopeFromContext(ctx); scope != nil {
		return store.IssueInScope(ctx, *scope, ids...)
	}
	return true, nil
}
