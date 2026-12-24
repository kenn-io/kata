package issueapi

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/danielgtaylor/huma/v2"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/daemon/claimapi"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/daemon/projectapi"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/metadata"
	"go.kenn.io/kata/internal/notification"
	"go.kenn.io/kata/internal/teammate"
)

func registerNotificationHandlers(humaAPI huma.API, cfg httpd.Config) {
	huma.Register(humaAPI, huma.Operation{OperationID: "getProjectNotificationActor", Method: http.MethodGet, Path: "/api/v1/projects/{project_id}/notifications/actor"}, func(ctx context.Context, in *api.ProjectNotificationActorRequest) (*api.ProjectNotificationActorResponse, error) {
		project, err := httpd.ActiveProjectByID(ctx, cfg.DB, in.ProjectID)
		if err != nil {
			return nil, err
		}

		requestedActor := httpd.ActorFor(ctx, in.RequestedActor)
		if err := httpd.ValidateActor(requestedActor); err != nil {
			return nil, err
		}

		binding, err := cfg.DB.FederationBindingByProject(ctx, project.ID)
		if errors.Is(err, db.ErrNotFound) {
			binding = db.FederationBinding{}
		} else if err != nil {
			return nil, httpd.InternalAPIError(err)
		}
		actor := httpd.NotificationMutationActor(requestedActor, httpd.NotificationActorBinding{
			Role: binding.Role, Actor: binding.Actor, Enabled: binding.Enabled,
			PushEnabled: binding.PushEnabled, HasRelay: binding.RelayConfig != nil,
		})
		out := &api.ProjectNotificationActorResponse{}
		out.Body.EffectiveActor = actor
		return out, nil
	})

	huma.Register(humaAPI, huma.Operation{OperationID: "notifyIssue", Method: http.MethodPost, Path: "/api/v1/projects/{project_id}/issues/{ref}/notifications"}, projectapi.WithResolvedProject(cfg, func(ctx context.Context, in *api.NotifyIssueRequest) (*api.NotifyIssueResponse, error) {
		actor, err := httpd.AttributedActor(ctx, in.Body.Actor)
		if err != nil {
			return nil, err
		}
		tm := in.Body.Teammate
		err = teammate.Validate(tm)
		if err != nil {
			return nil, api.NewError(400, "validation", err.Error(), "", nil)
		}
		noReplace := in.Body.Replace != nil && !*in.Body.Replace
		switch {
		case noReplace && in.Body.Broadcast:
			return nil, api.NewError(400, "validation", "replace=false cannot be combined with broadcast", "", nil)
		case in.Body.ScheduledOn != nil && in.Body.Broadcast:
			return nil, api.NewError(400, "validation", "scheduled_on cannot be combined with broadcast", "", nil)
		case strings.TrimSpace(in.Body.Message) == "" || !utf8.ValidString(in.Body.Message) || len(in.Body.Message) > notification.MessageMaxBytes:
			return nil, api.NewError(400, "validation", "message must be nonblank valid UTF-8 and at most 1024 bytes", "", nil)
		}
		if in.Body.Broadcast && in.Body.To != "" {
			return nil, api.NewError(400, "validation", "--broadcast and --to are mutually exclusive", "", nil)
		}
		if !in.Body.Broadcast && in.Body.Teammates {
			return nil, api.NewError(400, "validation", "--teammates requires --broadcast", "", nil)
		}
		to := ""
		if !in.Body.Broadcast {
			to, err = notification.NormalizeRecipient(in.Body.To)
			if err != nil {
				return nil, api.NewError(400, "validation", err.Error(), "", nil)
			}
		}
		issue, err := httpd.ActiveIssueByRef(ctx, cfg.DB, in.ProjectID, in.Ref, db.IncludeDeletedNo)
		if err != nil {
			return nil, err
		}
		if err := claimapi.RequireFederatedIssueClaim(ctx, cfg, in.ProjectID, issue, actor); err != nil {
			return nil, err
		}
		re := ""
		if in.Body.Re != "" {
			re, err = resolveNotificationComment(ctx, cfg.DB, issue, in.Body.Re)
			if err != nil {
				return nil, err
			}
		}
		recipients := []string{}
		ctx = db.WithMetadataPatchHook(ctx, func(ctx context.Context, tx *sql.Tx, current db.Issue) (map[string]jsontext.Value, error) {
			recipients = nil
			mutationActor, err := httpd.NotificationMutationActorTx(ctx, tx, current.ProjectID, actor)
			if err != nil {
				return nil, err
			}
			if current.Status != "open" {
				return nil, api.NewError(400, "validation", "cannot notify on a closed issue", "", nil)
			}
			allowed, err := httpd.NotificationAllowedTx(ctx, tx)
			if err != nil {
				return nil, err
			}
			if noReplace {
				if held, raw, ok := heldNotification(current, to); ok {
					// Reads drop a request whose reference the caller cannot
					// read; the conflict names it only under the same rule.
					var details map[string]any
					visible, err := heldNotificationVisibleTx(ctx, tx, raw, allowed)
					if err != nil {
						return nil, err
					}
					if visible {
						details = map[string]any{"from": held.From, "message": held.Message}
					}
					return nil, api.NewError(409, "notification_held", "recipient already has an unanswered request on this issue", "send with replace omitted or true to replace it, or wait for it to be cleared", details)
				}
			}
			if re != "" {
				if err := httpd.NotificationCommentTx(ctx, tx, current, re, allowed); err != nil {
					return nil, err
				}
			}
			if in.Body.Broadcast {
				candidates, err := broadcastCandidatesTx(ctx, tx, current, allowed)
				if err != nil {
					return nil, err
				}
				recipients, err = notification.BroadcastRecipients(candidates, notification.Identity{Actor: mutationActor, Teammate: tm}, in.Body.Teammates)
				if err != nil {
					return nil, api.NewError(400, "broadcast_recipient_limit", err.Error(), "use targeted --to … --re requests", nil)
				}
				records, err := broadcastHistoryTx(ctx, tx, current.ID, cfg.DB.InstanceUID(), time.Now().UTC())
				if err != nil {
					return nil, err
				}
				if httpd.NotificationReadRestricted(ctx) {
					for index := range records {
						if records[index].Re == "" {
							continue
						}
						visible, err := httpd.NotificationHistoryVisibleTx(ctx, tx, records[index].Re, allowed)
						if err != nil {
							return nil, err
						}
						records[index].Hidden = !visible
					}
				}
				if limited := notification.CheckBroadcastRate(records, notification.Address(mutationActor, tm), in.Body.Message, time.Now().UTC()); limited != nil {
					return nil, api.NewError(429, "broadcast_rate_limited", limited.Error(), "use targeted --to <actor> --re <comment> instead", map[string]any{"retry_after_seconds": limited.RetryAfterSeconds, "window": limited.Window, "last_broadcast_at": limited.LastBroadcastAt, "last_broadcast_by": limited.LastBroadcastBy, "last_message_prefix": limited.LastMessagePrefix})
				}
			} else {
				recipients = []string{to}
			}
			// Both replace=false and follow-up requests route through
			// POST /notifications instead of direct metadata patches; preserve
			// the requesting actor on targeted non-reply sends so callers see
			// the actor they submitted (for if_from clears and push-spoke writes).
			useRequestedActor := noReplace || in.Body.ScheduledOn != nil
			value, err := json.Marshal(notification.Value{From: notificationSender(mutationActor, actor, in.Body.Broadcast, re != "", useRequestedActor), Teammate: tm, Message: in.Body.Message, Re: re, Broadcast: in.Body.Broadcast})
			if err != nil {
				return nil, err
			}
			patch := map[string]jsontext.Value{}
			for _, recipient := range recipients {
				patch[notification.MetadataKey(recipient)] = value
			}
			if in.Body.ScheduledOn != nil {
				encoded, err := json.Marshal(*in.Body.ScheduledOn)
				if err != nil {
					return nil, err
				}
				patch["scheduled_on"] = encoded
			}
			if err := validatePortablePatch(string(current.Metadata), patch); err != nil {
				return nil, err
			}
			return patch, nil
		})
		result, err := cfg.DB.PatchIssueMetadata(ctx, db.PatchIssueMetadataIn{
			IssueID: issue.ID,
			Actor:   actor,
		})
		err = httpd.FinishPeerFenceRejection(ctx, err)
		if errors.Is(err, db.ErrTransactionFinalizationFailed) {
			// A failed rollback or host cleanup is retryable; it must not read
			// as the denial or missing comment that it may also carry.
			return nil, httpd.InternalAPIError(err)
		}
		if errors.Is(err, metadata.ErrInvalidValue) {
			return nil, api.NewError(400, "invalid_metadata_value", err.Error(), "", nil)
		}
		if errors.Is(err, db.ErrNotFound) {
			return nil, api.NewError(404, "comment_not_found", "comment not found", "", nil)
		}
		if err != nil {
			if _, ok := errors.AsType[huma.StatusError](err); ok {
				return nil, err
			}
			if apiErr := httpd.FederationReadOnlyError(err); apiErr != nil {
				return nil, apiErr
			}
			return nil, httpd.InternalAPIError(err)
		}
		if result.Changed {
			cfg.Publish().Event(result.Event.ProjectID, result.Event)
		}
		out := &api.NotifyIssueResponse{}
		out.Body.Issue = result.Issue
		out.Body.Changed = result.Changed
		out.Body.Recipients = recipients
		if out.Body.Recipients == nil {
			out.Body.Recipients = []string{}
		}
		if result.Changed {
			out.Body.Event, err = httpd.ScopedMutationEvent(ctx, cfg.DB, &result.Event)
			if err != nil {
				return nil, err
			}
		}
		return out, nil
	}))
}

// notificationSender picks the stored from actor. Broadcasts and replies keep
// the mutation actor (the push-enabled spoke's bound actor). Targeted sends
// that opt into useRequestedActor (replace=false or scheduled_on) store the
// requesting actor so callers see the actor they passed.
func notificationSender(mutationActor, requestedActor string, broadcast, reply, useRequestedActor bool) string {
	if useRequestedActor && !broadcast && !reply {
		return requestedActor
	}
	return mutationActor
}

func broadcastCandidatesTx(ctx context.Context, tx *sql.Tx, issue db.Issue, allowed map[int64]bool) ([]notification.Identity, error) {
	rows, err := tx.QueryContext(ctx, `SELECT i.id,i.project_id,p.uid,COALESCE(i.owner,''),COALESCE(c.author,''),COALESCE(c.teammate,'') FROM issues i JOIN projects p ON p.id=i.project_id LEFT JOIN comments c ON c.issue_id=i.id AND NOT EXISTS(SELECT 1 FROM import_mappings m WHERE m.comment_id=c.id AND m.object_type='comment') WHERE i.deleted_at IS NULL AND p.deleted_at IS NULL AND (i.id=$1 OR (i.status='open' AND EXISTS(SELECT 1 FROM links l WHERE l.from_issue_id=i.id AND l.to_issue_id=$1 AND l.type='parent'))) ORDER BY i.id,c.uid`, issue.ID)
	if err != nil {
		return nil, err
	}
	type candidate struct {
		projectID           int64
		projectUID          string
		owner, actor, tmate string
	}
	// Drain the rows first: the live project check below queries the same
	// transaction, which cannot run a second statement while rows are open.
	var candidates []candidate
	for rows.Next() {
		var id int64
		var c candidate
		if err := rows.Scan(&id, &c.projectID, &c.projectUID, &c.owner, &c.actor, &c.tmate); err != nil {
			_ = rows.Close()
			return nil, err
		}
		if httpd.NotificationIssueAllowed(allowed, id) {
			candidates = append(candidates, c)
		}
	}
	err = rows.Err()
	if closeErr := rows.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return nil, err
	}
	var out []notification.Identity
	readableProjects := map[int64]bool{issue.ProjectID: true}
	for _, c := range candidates {
		readable, known := readableProjects[c.projectID]
		if !known {
			readable, err = httpd.NotificationPeerProjectReadableTx(ctx, tx, c.projectID, c.projectUID)
			if err != nil {
				return nil, err
			}
			readableProjects[c.projectID] = readable
		}
		if readable {
			out = append(out, notification.Identity{Actor: c.owner}, notification.Identity{Actor: c.actor, Teammate: c.tmate})
		}
	}
	return out, nil
}

func broadcastHistoryTx(ctx context.Context, tx *sql.Tx, issueID int64, origin string, now time.Time) ([]notification.BroadcastRecord, error) {
	rows, err := tx.QueryContext(ctx, `SELECT payload,created_at FROM events WHERE issue_id=$1 AND type='issue.metadata_updated' AND origin_instance_uid=$2 AND created_at>$3 ORDER BY created_at DESC,uid DESC`, issueID, origin, now.Add(-time.Hour).UTC().Format("2006-01-02T15:04:05.000Z"))
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []notification.BroadcastRecord
	for rows.Next() {
		var payload, at string
		if err := rows.Scan(&payload, &at); err != nil {
			return nil, err
		}
		instant, err := time.Parse(time.RFC3339Nano, at)
		if err != nil {
			return nil, err
		}
		out = append(out, notification.BroadcastsFromPayload(jsontext.Value(payload), instant)...)
	}
	return out, rows.Err()
}

// Resolve notification pointers through the same authorized graph as replies.
func resolveNotificationComment(ctx context.Context, store db.Storage, issue db.Issue, ref string) (string, error) {
	target, err := httpd.ResolveCommentReference(ctx, store, issue, ref)
	if err != nil {
		return "", err
	}
	return target.UID, nil
}

// heldNotification returns the request stored for recipient, if the slot
// holds a usable one. A malformed slot is invisible to the inbox, so it does
// not block a new request.
func heldNotification(issue db.Issue, recipient string) (notification.Value, jsontext.Value, bool) {
	var slots map[string]jsontext.Value
	if issue.Metadata == "" || json.Unmarshal([]byte(issue.Metadata), &slots) != nil {
		return notification.Value{}, nil, false
	}
	raw, ok := slots[notification.MetadataKey(recipient)]
	if !ok {
		return notification.Value{}, nil, false
	}
	value, _, err := notification.DecodeValue(raw)
	return value, raw, err == nil
}

// heldNotificationVisibleTx applies the reference visibility rule that reads
// use to conflict details.
func heldNotificationVisibleTx(ctx context.Context, tx *sql.Tx, raw jsontext.Value, allowed map[int64]bool) (bool, error) {
	if httpd.NotificationReadRestricted(ctx) {
		for _, ref := range notification.References(raw) {
			visible, err := httpd.NotificationHistoryVisibleTx(ctx, tx, ref, allowed)
			if err != nil || !visible {
				return visible, err
			}
		}
		for _, ref := range notification.IssueReferences(raw) {
			visible, err := httpd.NotificationIssueVisibleTx(ctx, tx, ref, allowed)
			if err != nil || !visible {
				return visible, err
			}
		}
	}
	return true, nil
}
