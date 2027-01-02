package httpd

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/shortid"
	"go.kenn.io/kata/internal/teammate"
)

// ScopedMutationEvent limits a mutation's event to what the caller may read.
// It returns nil when the caller may not see the event.
func ScopedMutationEvent(
	ctx context.Context, store db.Storage, event *db.Event,
) (*db.Event, error) {
	scope := IssueScopeFromContext(ctx)
	if event == nil {
		return event, nil
	}
	if scope == nil {
		if _, restricted := db.AuthorizedProjects(ctx); !restricted {
			return event, nil
		}
		return projectScopedMutationEvent(ctx, store, event)
	}
	allowed, _, err := IssueScopedAllowedIDSet(ctx, store)
	if err != nil {
		return nil, err
	}
	projectedEvents, visibleEvents, err := ProjectIssueScopedEvents(ctx, store, []db.Event{*event}, allowed, scope.ProjectUID)
	if err != nil {
		return nil, InternalAPIError(err)
	}
	if !visibleEvents[0] {
		return nil, nil
	}
	return &projectedEvents[0], nil
}

// projectScopedMutationEvent applies the event-read reference boundary to
// mutation receipts. A receipt may refer to issues that are no longer inside
// the caller's authorized project scope, even when its subject issue remains
// accessible.
func projectScopedMutationEvent(
	ctx context.Context, store db.Storage, event *db.Event,
) (*db.Event, error) {
	lookup := newProjectScopeEventIssueLookup(ctx, store)
	reset, err := db.EventRequiresProjectScopeReset(ctx, *event, lookup.IssueByUID, lookup.IssueByRef, lookup.CommentIssueByUID)
	if err != nil {
		return nil, err
	}
	if reset {
		return nil, nil
	}
	return event, nil
}

func newProjectScopeEventIssueLookup(ctx context.Context, store db.Storage) *db.EventIssueLookup {
	return db.NewEventIssueLookup(
		func(uid string) (db.Issue, error) {
			return store.IssueByUID(ctx, uid, db.IncludeDeletedYes)
		},
		func(projectUID, ref string) (db.Issue, error) {
			parsed, err := shortid.Parse(ref)
			if err != nil {
				return db.Issue{}, db.ErrNotFound
			}
			if parsed.ULID != "" {
				return store.IssueByUID(ctx, parsed.ULID, db.IncludeDeletedYes)
			}

			var project db.Project
			if parsed.Project != "" {
				project, err = store.ProjectByNameIncludingArchived(ctx, parsed.Project)
			} else {
				project, err = store.ProjectByUID(ctx, projectUID)
			}
			if err != nil {
				return db.Issue{}, err
			}
			issue, err := store.IssueByShortID(ctx, project.ID, parsed.ShortID, db.IncludeDeletedYes)
			if err != nil {
				return db.Issue{}, err
			}
			// Event projection uses direct reference lookup. IssueByShortID can
			// follow historical moved aliases, so reject a result that is not the
			// current row for this exact project-local reference.
			if issue.ProjectID != project.ID || issue.ShortID != parsed.ShortID {
				return db.Issue{}, db.ErrNotFound
			}
			return issue, nil
		},
		func(uid string) (db.Issue, error) {
			owners, err := store.CommentIssueIDsByUIDs(ctx, []string{uid})
			if err != nil {
				return db.Issue{}, err
			}
			id, found := owners[uid]
			if !found {
				return db.Issue{}, db.ErrNotFound
			}
			return store.IssueByID(ctx, id)
		},
	)
}

// ScopedMutationEvents is the multi-event form of ScopedMutationEvent for
// responses that carry an ordered batch (e.g. the atomic edit response).
// Return the allowed issue IDs for other projections, or nil for unrestricted callers.
func ScopedMutationEvents(
	ctx context.Context, store db.Storage, events []db.Event,
) ([]db.Event, map[int64]struct{}, error) {
	scope := IssueScopeFromContext(ctx)
	if scope == nil {
		return events, nil, nil
	}
	if len(events) == 0 {
		return events, map[int64]struct{}{}, nil
	}
	allowed, _, err := IssueScopedAllowedIDSet(ctx, store)
	if err != nil {
		return nil, nil, err
	}
	projected, visible, err := ProjectIssueScopedEvents(ctx, store, events, allowed, scope.ProjectUID)
	if err != nil {
		return nil, nil, InternalAPIError(err)
	}
	projectedEvents := make([]db.Event, 0, len(events))
	for index := range events {
		if !visible[index] {
			continue
		}
		projectedEvents = append(projectedEvents, projected[index])
	}
	return projectedEvents, allowed, nil
}

// IssueScopedEventMembership returns the issue IDs and UIDs inside scope.
func IssueScopedEventMembership(
	ctx context.Context, store db.Storage, scope db.APITokenScope,
) (map[int64]struct{}, map[string]int64, error) {
	members, err := store.IssueScopedMembers(ctx, scope)
	if err != nil {
		return nil, nil, InternalAPIError(err)
	}
	ids := make(map[int64]struct{}, len(members))
	uids := make(map[string]int64, len(members))
	for _, issue := range members {
		ids[issue.ID] = struct{}{}
		uids[issue.UID] = issue.ID
	}
	return ids, uids, nil
}

func projectIssueScopedEvent(
	event db.Event, allowed map[int64]struct{}, projectUID string,
) (db.Event, bool) {
	if event.Type == "issue.commented" {
		// A reply's target issue can sit outside the subtree. Scoped readers get
		// the source comment without the target until reply rendering is authorized.
		event.RelatedIssueID, event.RelatedIssueUID, event.RelatedIssueShortID = nil, nil, nil
	}
	if !IssueScopedEventInScope(event, allowed, projectUID) {
		return db.Event{}, false
	}
	if (event.Type == "issue.linked" || event.Type == "issue.unlinked") && event.RelatedIssueID == nil {
		// Project-only export/restore can omit the peer identity while keeping
		// its payload. Without an authorized peer, clients must reload instead.
		return db.Event{}, false
	}
	payload, projectable := scopedEventPayload(event)
	if !projectable {
		// In-scope but not safely projectable (unknown issue.* type, malformed
		// payload, or a marshal failure): fail closed. Callers treat this like
		// a hidden event so clients re-sync instead of trusting a hollow frame.
		return db.Event{}, false
	}
	event.Payload = payload
	event.ContentHash = ""
	// OriginInstanceUID is infrastructure identity (which federated instance
	// produced the row). It stays internal to the daemon; scoped clients only
	// ever see the zero value.
	event.OriginInstanceUID = ""
	return event, true
}

// IssueScopedEventInScope reports whether the event describes a granted
// issue inside the scoped project, independent of payload redactability.
func IssueScopedEventInScope(event db.Event, allowed map[int64]struct{}, projectUID string) bool {
	if event.IssueID == nil || !strings.HasPrefix(event.Type, "issue.") {
		return false
	}
	if event.ProjectUID != projectUID {
		return false
	}
	if _, ok := allowed[*event.IssueID]; !ok {
		return false
	}
	if event.RelatedIssueUID != nil && *event.RelatedIssueUID != "" && event.RelatedIssueID == nil {
		return false
	}
	if event.RelatedIssueID != nil {
		if _, ok := allowed[*event.RelatedIssueID]; !ok {
			return false
		}
	}
	return true
}

func scopedEventPayload(event db.Event) (string, bool) {
	allowedKeys := map[string]map[string]struct{}{
		"issue.created":            keySet("title", "body", "owner", "priority", "labels", "metadata", "created_at"),
		"issue.updated":            keySet("title", "body", "owner", "old_owner", "changes", "updated_at"),
		db.RepeatedImportEventType: keySet("title", "body", "owner", "updated_at"),
		"issue.commented":          keySet("comment_uid", "author", "teammate", "body", "created_at"),
		"issue.comment_edited":     keySet("comment_uid", "body", "edited_at"),
		"issue.assigned":           keySet("owner", "assignment_expires_on", "updated_at"),
		"issue.unassigned":         keySet("owner"),
		"issue.assignment_renewed": keySet(
			"owner", "old_assignment_expires_on", "assignment_expires_on", "updated_at",
		),
		"issue.assignment_expired": keySet(
			"previous_owner", "owner", "assignment_expires_on", "updated_at",
		),
		"issue.priority_set":      keySet("priority"),
		"issue.priority_cleared":  keySet("old_priority", "updated_at"),
		"issue.labeled":           keySet("label"),
		"issue.unlabeled":         keySet("label"),
		"issue.metadata_updated":  keySet("diff", "revision_new", "updated_at"),
		"issue.scheduled_reached": keySet("field", "value", "timezone", "instant"),
		"issue.linked":            keySet("type", "from_short_id", "from_uid", "to_short_id", "to_uid", "incoming"),
		"issue.unlinked":          keySet("type", "from_short_id", "from_uid", "to_short_id", "to_uid", "incoming"),
		"issue.closed":            keySet("reason", "closed_at", "message", "evidence", "transcript"),
		"issue.reopened":          keySet("reopened_at"),
		// Ladder verbs carry mutation timestamps; a delete also carries the
		// reason its caller gave.
		"issue.soft_deleted": keySet("deleted_at", "reason"),
		"issue.restored":     keySet("restored_at", "updated_at"),
		// Moves are recorded in the target project, so a scoped client only
		// ever sees arrivals into its own project. The projection keeps the
		// arrival identity (to_project_uid equals the granted project, and
		// to_short_id is the granted issue's new ref) plus the timestamp, and
		// strips the source project's UID and short id — coordinates of a
		// project the scope cannot see. The issue's own UID already travels
		// on the envelope (IssueUID).
		"issue.moved": keySet("to_project_uid", "to_short_id", "updated_at"),
		// History and mutation responses omit compound peers that may be
		// outside the subtree. Polling and SSE reset so linked issue views
		// refresh; reports re-add authorized peers (scoped_authorization.go).
		"issue.links_changed": keySet(),
	}
	keys, known := allowedKeys[event.Type]
	if !known {
		return "", false
	}
	if event.Payload == "" {
		return "", true
	}
	var raw map[string]jsontext.Value
	if json.Unmarshal([]byte(event.Payload), &raw) != nil {
		return "", false
	}
	projected := make(map[string]jsontext.Value, len(keys)+1)
	if value, ok := raw["attributed_teammate"]; ok {
		var handle string
		if json.Unmarshal(value, &handle) == nil && handle != "" && teammate.Validate(handle) == nil {
			projected["attributed_teammate"] = value
		} else {
			projected["attributed_teammate"] = jsontext.Value(`""`)
		}
	}
	for key := range keys {
		if value, ok := raw[key]; ok {
			projected[key] = value
		}
	}
	if event.Type == "issue.closed" {
		projected["evidence"] = scopedCloseEvidence(projected["evidence"])
	}
	encoded, err := json.Marshal(projected)
	if err != nil {
		return "", false
	}
	return string(encoded), true
}

func keySet(keys ...string) map[string]struct{} {
	out := make(map[string]struct{}, len(keys))
	for _, key := range keys {
		out[key] = struct{}{}
	}
	return out
}

func scopedCloseEvidence(raw jsontext.Value) jsontext.Value {
	if len(raw) == 0 {
		return nil
	}
	var entries []map[string]jsontext.Value
	if json.Unmarshal(raw, &entries) != nil {
		return nil
	}
	filtered := entries[:0]
	for _, entry := range entries {
		var kind string
		_ = json.Unmarshal(entry["type"], &kind)
		if kind == "duplicate-of" || kind == "superseded-by" {
			continue
		}
		filtered = append(filtered, entry)
	}
	encoded, err := json.Marshal(filtered)
	if err != nil {
		return nil
	}
	return encoded
}

// ToEnvelopes converts stored events to their API form.
func ToEnvelopes(rows []db.Event) []api.EventEnvelope {
	out := make([]api.EventEnvelope, 0, len(rows))
	for _, r := range rows {
		out = append(out, EventToEnvelope(r))
	}
	return out
}

// EventToEnvelope converts a stored event to its API form.
func EventToEnvelope(e db.Event) api.EventEnvelope {
	var payload jsontext.Value
	if e.Payload != "" {
		payload = jsontext.Value(e.Payload)
	}
	return api.EventEnvelope{
		AttributedTeammate: db.DisplayContribution(e.Type, []byte(e.Payload)),
		EventID:            e.ID,
		EventUID:           e.UID,
		OriginInstanceUID:  e.OriginInstanceUID,
		OriginSpokeName:    e.OriginSpokeName,
		Type:               e.Type,
		ProjectID:          e.ProjectID,
		ProjectUID:         e.ProjectUID,
		ProjectName:        e.ProjectName,
		IssueID:            e.IssueID,
		IssueUID:           e.IssueUID,
		// IssueShortID / RelatedIssueShortID are joined from issues.short_id
		// at query time so old events render correctly across short_id
		// shifts (project merge, federation merge). UIDs remain canonical.
		IssueShortID:        e.IssueShortID,
		RelatedIssueID:      e.RelatedIssueID,
		RelatedIssueUID:     e.RelatedIssueUID,
		RelatedIssueShortID: e.RelatedIssueShortID,
		Actor:               e.Actor,
		HLCPhysicalMS:       e.HLCPhysicalMS,
		HLCCounter:          e.HLCCounter,
		ContentHash:         e.ContentHash,
		Payload:             payload,
		CreatedAt:           e.CreatedAt,
	}
}

// ScopedEventStillVisible reports whether the caller may still read event.
// Streams check this right before they write a frame.
func ScopedEventStillVisible(ctx context.Context, store db.Storage, event db.Event) (bool, error) {
	if IssueScopeFromContext(ctx) == nil {
		return NotificationEventStillVisible(ctx, store, event)
	}
	if event.IssueID == nil {
		return false, nil
	}
	ids := []*int64{event.IssueID}
	if event.RelatedIssueID != nil {
		ids = append(ids, event.RelatedIssueID)
	}
	for _, issueID := range ids {
		issue, err := store.IssueByID(ctx, *issueID)
		if errors.Is(err, db.ErrNotFound) {
			return false, nil
		}
		if err != nil {
			return false, InternalAPIError(err)
		}
		if err := AuthorizeIssueScopedIssue(ctx, store, issue); err != nil {
			if apiErr, ok := errors.AsType[*api.APIError](err); ok && apiErr.Status == http.StatusNotFound {
				return false, nil
			}
			return false, err
		}
	}
	if event.Type == "issue.commented" {
		if targetUID, ok := scopedEventReplyTarget(event.Payload); ok {
			targetIssueIDs, err := store.CommentIssueIDsByUIDs(ctx, []string{targetUID})
			if err != nil {
				return false, InternalAPIError(err)
			}
			targetIssueID, found := targetIssueIDs[targetUID]
			if !found {
				return false, nil
			}
			targetIssue, err := store.IssueByID(ctx, targetIssueID)
			if errors.Is(err, db.ErrNotFound) {
				return false, nil
			}
			if err != nil {
				return false, InternalAPIError(err)
			}
			if err := AuthorizeIssueScopedIssue(ctx, store, targetIssue); err != nil {
				if apiErr, ok := errors.AsType[*api.APIError](err); ok && apiErr.Status == http.StatusNotFound {
					return false, nil
				}
				return false, err
			}
		}
	}
	return NotificationEventStillVisible(ctx, store, event)
}

// RevalidateEventStream rechecks a stream's project access. With adoptGained,
// it also admits projects the caller gained.
func RevalidateEventStream(ctx context.Context, store db.Storage, adoptGained bool) (context.Context, error) {
	if decision, _ := ctx.Value(ProjectAccessContextKey{}).(*ProjectAccessDecision); decision != nil && (!decision.Owner || decision.FixedUIDs != nil) {
		gained, kept, _, err := decision.refresh(ctx)
		if err != nil {
			return ctx, err
		}
		if !kept || (!adoptGained && len(gained) > 0) {
			return ctx, ProjectAccessDenied()
		}
		ctx = db.WithAuthorizedProjects(ctx, decision.ProjectUIDs)
		for _, projectUID := range gained {
			appeared, err := projectAppearedAfter(ctx, store, projectUID, decision.streamCursor)
			if err != nil {
				return ctx, err
			}
			if !appeared {
				return ctx, ProjectAccessDenied()
			}
		}
	}
	if err := revalidateSSEAuthority(ctx); err != nil {
		return ctx, err
	}
	return ctx, RevalidateIssueScopedPrincipal(ctx, store)
}

// projectAppearedAfter reports whether the project was created or restored
// after the event cursor.
func projectAppearedAfter(ctx context.Context, store db.Storage, projectUID string, cursor int64) (bool, error) {
	project, err := store.ProjectByUID(ctx, projectUID)
	if errors.Is(err, db.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("resolving gained project %s: %w", projectUID, err)
	}
	rows, err := store.EventsAfter(ctx, db.EventsAfterParams{
		AfterID: cursor, ProjectID: project.ID, Types: []string{"project.created", "project.restored"}, Limit: 1,
	})
	if err != nil {
		return false, fmt.Errorf("reading lifecycle events of project %s: %w", projectUID, err)
	}
	return len(rows) > 0, nil
}

// EffectiveIssueCloseEvent returns the event that closed issue, limited to
// what the caller may read.
func EffectiveIssueCloseEvent(ctx context.Context, store db.Storage, issue db.Issue) (*db.Event, error) {
	return FoldIssueCloseEvent(ctx, store, issue, false)
}

// FoldIssueCloseEvent returns the close event that explains the current status of
// issue, or nil. storedOnly skips response visibility checks for internal chain validation.
// Never return the resulting event to a caller.
func FoldIssueCloseEvent(ctx context.Context, store db.Storage, issue db.Issue, storedOnly bool) (*db.Event, error) {
	scope := IssueScopeFromContext(ctx)
	projectUIDs, projectRestricted := db.AuthorizedProjects(ctx)
	visibleProjects := make(map[string]struct{}, len(projectUIDs))
	for _, projectUID := range projectUIDs {
		visibleProjects[projectUID] = struct{}{}
	}
	var allowed map[int64]struct{}
	if storedOnly {
		scope = nil
	} else if scope != nil {
		if err := RevalidateIssueScopedPrincipal(ctx, store); err != nil {
			return nil, err
		}
		var err error
		allowed, _, err = IssueScopedEventMembership(ctx, store, *scope)
		if err != nil {
			return nil, err
		}
	}

	const batchLimit = PollLimitMax
	afterID := int64(0)
	var foldEvents []db.FoldEvent
	visibleCloses := make(map[string]db.Event)
	eventIssueLookup := newProjectScopeEventIssueLookup(ctx, store)
	// Status provenance must include transitions in projects the caller cannot
	// inspect. Only a selected close event whose project, issue scope, and
	// structured references are visible may be returned to the caller.
	// Hidden scan endpoints must not become response release dependencies.
	historyCtx := db.WithExposedIssues(db.WithAuthorizedProjects(ctx, nil))
	for {
		rows, err := store.EventsAfter(historyCtx, db.EventsAfterParams{
			AfterID: afterID, IssueUID: issue.UID, StatusHistory: true, Limit: batchLimit,
		})
		if err != nil {
			return nil, err
		}
		rows = AttachResolvedIssueID(issue, rows)
		previousAfterID := afterID
		for _, event := range rows {
			projected := event
			visible := !projectRestricted
			if projectRestricted {
				_, visible = visibleProjects[event.ProjectUID]
			}
			if visible && scope != nil {
				projected, visible = projectIssueScopedEvent(event, allowed, scope.ProjectUID)
			}
			if !storedOnly && visible && event.Type == "issue.closed" {
				requiresReset, err := db.EventRequiresProjectScopeReset(
					ctx, event, eventIssueLookup.IssueByUID, eventIssueLookup.IssueByRef,
					eventIssueLookup.CommentIssueByUID,
				)
				if err != nil {
					return nil, err
				}
				visible = !requiresReset
			}
			foldEvents = append(foldEvents, db.FoldEvent{
				UID: event.UID, OriginInstanceUID: event.OriginInstanceUID,
				ProjectUID: event.ProjectUID, IssueUID: issue.UID,
				Type: event.Type, Actor: event.Actor,
				HLCPhysicalMS: event.HLCPhysicalMS, HLCCounter: event.HLCCounter,
				CreatedAt: event.CreatedAt.UTC().Format(db.EventTimestampFormat),
				Payload:   jsontext.Value(event.Payload),
			})
			if visible && event.Type == "issue.closed" {
				visibleCloses[event.UID] = projected
			}
			afterID = event.ID
		}
		if len(rows) < batchLimit {
			break
		}
		if afterID <= previousAfterID {
			return nil, fmt.Errorf("issue history cursor did not advance")
		}
	}

	state := db.FoldEvents(foldEvents).Issues[issue.UID]
	if state.Status != "closed" || state.StatusIntentUID == "" {
		return nil, nil
	}
	event, ok := visibleCloses[state.StatusIntentUID]
	if !ok {
		return nil, nil
	}
	if !storedOnly && event.ProjectUID != "" && event.ProjectUID != issue.ProjectUID {
		allowed, err := HostAccessAllowsProjectUID(ctx, event.ProjectUID)
		if err != nil || !allowed {
			return nil, err
		}
	}
	return &event, nil
}

// AttachResolvedIssueID lets the scoped projection authorize federated history
// rows, which name their issue by header UID and store a NULL local issue_id.
// The history query already filtered this exact subject; attach its local ID
// so clients and scoped projection can identify the issue.
func AttachResolvedIssueID(issue db.Issue, events []db.Event) []db.Event {
	for index := range events {
		event := &events[index]
		if event.IssueID == nil && db.EventIssueUID(event.IssueUID) == issue.UID {
			issueID := issue.ID
			event.IssueID = &issueID
		}
	}
	return events
}
