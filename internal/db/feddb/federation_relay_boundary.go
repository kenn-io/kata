package feddb

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/notification"
	"go.kenn.io/kata/internal/shortid"
)

// RelayEventPeerProjects resolves the projects named by a source event.
// The lookup must use an unrestricted project context on the held transaction.
// The visit callback receives a project UID and whether the reference is a link.
// An empty UID identifies an unresolved link endpoint.
func RelayEventPeerProjects(event db.RemoteEvent, lookup *db.EventIssueLookup, visit func(string, bool) error) error {
	add := func(issue db.Issue, err error, link bool) (bool, error) {
		if errors.Is(err, db.ErrNotFound) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if issue.ProjectUID != "" {
			return false, visit(issue.ProjectUID, link)
		}
		return false, nil
	}
	issueUID := func(uid string) (bool, error) {
		if uid == "" {
			return false, nil
		}
		issue, err := lookup.IssueByUID(uid)
		return add(issue, err, false)
	}
	linkUID := func(uid string) (bool, error) {
		if uid == "" {
			return false, nil
		}
		issue, err := lookup.IssueByUID(uid)
		if errors.Is(err, db.ErrNotFound) || (err == nil && issue.ProjectUID == "") {
			return false, visit("", true)
		}
		return add(issue, err, true)
	}
	issueRef := func(ref string) (bool, error) {
		if ref == "" {
			return false, nil
		}
		issue, err := lookup.IssueByRef(event.ProjectUID, ref)
		return add(issue, err, false)
	}
	comment := func(uid, kind string) (bool, error) {
		if len(uid) != 26 || !db.ValidCommentReplyKind(kind) {
			return false, nil
		}
		issue, err := lookup.CommentIssueByUID(uid)
		return add(issue, err, false)
	}
	project := func(uid string) (bool, error) {
		if uid != "" {
			return false, visit(uid, false)
		}
		return false, nil
	}
	if event.IssueUID != nil && *event.IssueUID != "" {
		if _, err := issueUID(*event.IssueUID); err != nil {
			return err
		}
	}
	// Relay release checks reply and link targets that scoped readers handle elsewhere.
	switch event.Type {
	case "issue.commented":
		var payload struct {
			ReplyToUID string `json:"reply_to_uid"`
			ReplyKind  string `json:"reply_kind"`
		}
		if json.Unmarshal(event.Payload, &payload) == nil && (payload.ReplyToUID != "" || payload.ReplyKind != "") {
			if _, err := comment(payload.ReplyToUID, payload.ReplyKind); err != nil {
				return err
			}
		}
	}
	_, err := db.WalkEventProjectReferences(db.Event{ProjectUID: event.ProjectUID, RelatedIssueUID: event.RelatedIssueUID, Type: event.Type, Payload: string(event.Payload)}, issueUID, linkUID, issueRef, comment, project)
	if err != nil {
		return err
	}
	snapshot := db.FederationMoveSnapshotEvent(event)
	_, err = notification.WalkEventPayload(snapshot.Payload, snapshot.Type, func(slot jsontext.Value) (bool, error) {
		for _, uid := range notification.References(slot) {
			issue, err := lookup.CommentIssueByUID(uid)
			_, err = add(issue, err, false)
			if err != nil {
				return false, err
			}
		}
		for _, uid := range notification.IssueReferences(slot) {
			if _, err := issueUID(uid); err != nil {
				return false, err
			}
		}
		return true, nil
	})
	if err != nil {
		return err
	}
	return nil
}

// AuthorizeRelayRelease checks every distinct peer before releasing a batch.
func AuthorizeRelayRelease(ctx context.Context, tx db.Transaction, lookup *db.EventIssueLookup, ownProjectUID string, events []db.RemoteEvent) error {
	_, err := AuthorizeRelayReleasePrefix(ctx, tx, lookup, ownProjectUID, events)
	return err
}

// AuthorizeRelayReleasePrefix returns the first event that cannot be released.
func AuthorizeRelayReleasePrefix(ctx context.Context, tx db.Transaction, lookup *db.EventIssueLookup, ownProjectUID string, events []db.RemoteEvent) (int, error) {
	lookup = replicaStreamLookup(ctx, tx, lookup, ownProjectUID)
	seen := map[string]bool{ownProjectUID: true}
	visit := func(uid string, link bool) error {
		if link && uid != ownProjectUID {
			if err := db.RequireEventFeatures(db.RelayPeerEventFeatures(ctx), db.RelayCrossLinksEventFeature); err != nil {
				return err
			}
		}
		if uid == "" {
			return nil
		}
		if seen[uid] {
			return nil
		}
		seen[uid] = true
		return db.CheckProjectAccessTransaction(ctx, tx, uid)
	}
	for i, event := range events {
		// Internal relay work without a requesting peer has no negotiation boundary.
		if features, scoped := ctx.Value(db.RelayPeerEventFeaturesKey{}).(string); scoped {
			required, err := db.RunSessionFeature(event.Type, string(event.Payload))
			if err != nil {
				return i, err
			}
			if err := db.RequireEventFeatures(features, required); err != nil {
				return i, err
			}
		}
		if err := RelayEventPeerProjects(event, lookup, visit); err != nil {
			return i, err
		}
	}
	return len(events), nil
}

// RelayIssueRefHeldLocally reports whether ref (a ULID or bare short ID) names
// a hub-stream issue of projectUID held locally in another project.
func RelayIssueRefHeldLocally(ctx context.Context, tx db.Transaction, projectUID, ref string, postgres bool) (bool, error) {
	parsed, err := shortid.Parse(ref)
	if err != nil {
		return false, nil
	}
	if parsed.ULID != "" {
		return db.RelayIssueHeldLocally(ctx, tx, parsed.ULID, projectUID)
	}
	if parsed.Project == "" && parsed.ShortID != "" {
		return db.RelayShortIDHeldLocally(ctx, tx, projectUID, parsed.ShortID, postgres)
	}
	return false, nil
}

// RelayCloseEvidenceCrossesProject reports whether close evidence in payload
// references an issue outside projectID (allowing locally held hub-stream
// issues when allowHeldLocal is set on a non-root relay).
func RelayCloseEvidenceCrossesProject(
	ctx context.Context,
	tx db.Transaction,
	projectID int64,
	payload map[string]jsontext.Value,
	allowHeldLocal bool,
	postgres bool,
	resolveRef func(context.Context, string, string) (db.Issue, error),
) (bool, error) {
	raw, ok := payload["evidence"]
	if !ok {
		return false, nil
	}
	var evidence []db.Evidence
	if err := json.Unmarshal(raw, &evidence); err != nil {
		return true, nil
	}
	if evidence == nil {
		return true, nil
	}
	var projectUID string
	if err := tx.QueryRowContext(ctx, `SELECT uid FROM projects WHERE id=$1`, projectID).Scan(&projectUID); err != nil {
		return false, err
	}
	for _, item := range evidence {
		if item.Type != "duplicate-of" && item.Type != "superseded-by" {
			continue
		}
		if item.IssueRef == "" {
			return true, nil
		}
		target, err := resolveRef(ctx, projectUID, item.IssueRef)
		if errors.Is(err, db.ErrNotFound) || (err == nil && target.ProjectID != projectID) {
			if allowHeldLocal {
				held, heldErr := RelayIssueRefHeldLocally(ctx, tx, projectUID, item.IssueRef, postgres)
				if heldErr != nil {
					return false, heldErr
				}
				if held {
					continue
				}
			}
			return true, nil
		}
		if err != nil {
			return false, err
		}
	}
	return false, nil
}

// RelayCloseParentCrossesProject reports whether parent fields in a close
// payload reference an issue outside projectID (allowing locally held
// hub-stream issues when allowHeldLocal is set on a non-root relay).
func RelayCloseParentCrossesProject(
	ctx context.Context,
	tx db.Transaction,
	projectID int64,
	projectUID string,
	payload map[string]jsontext.Value,
	allowHeldLocal bool,
	postgres bool,
) (bool, error) {
	parentUID, uidPresent := db.StringValue(payload["parent_uid"])
	parentShortID, shortIDPresent := db.StringValue(payload["parent_short_id"])
	if _, exists := payload["parent_uid"]; exists && !uidPresent {
		return true, nil
	}
	if _, exists := payload["parent_short_id"]; exists && !shortIDPresent {
		return true, nil
	}
	if parentUID == "" && parentShortID == "" {
		return false, nil
	}
	if parentUID != "" {
		var own bool
		query := `SELECT EXISTS(SELECT 1 FROM issues WHERE uid=$1 AND project_id=$2`
		args := []any{parentUID, projectID}
		if parentShortID != "" {
			query += ` AND short_id=$3`
			args = append(args, parentShortID)
		}
		query += `)`
		if err := tx.QueryRowContext(ctx, query, args...).Scan(&own); err != nil {
			return false, err
		}
		if !own && allowHeldLocal {
			held, err := db.RelayIssueHeldLocally(ctx, tx, parentUID, projectUID)
			if err != nil {
				return false, err
			}
			return !held, nil
		}
		return !own, nil
	}
	var matches int
	var resolvedProjectID int64
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*), COALESCE(MIN(project_id),0) FROM issues WHERE short_id=$1`, parentShortID,
	).Scan(&matches, &resolvedProjectID); err != nil {
		return false, err
	}
	if matches == 1 && resolvedProjectID == projectID {
		return false, nil
	}
	if allowHeldLocal {
		held, err := db.RelayShortIDHeldLocally(ctx, tx, projectUID, parentShortID, postgres)
		if err != nil {
			return false, err
		}
		return !held, nil
	}
	return true, nil
}

// RelaySeedFilter tracks issues whose introduction event was withheld while
// seeding ordered relay history so follow-up events for an unintroduced issue
// (or unaccepted local events referencing it) are not emitted to peers that
// never saw the issue created.
type RelaySeedFilter struct {
	introduced map[string]bool
	withheld   map[string]bool
}

// IsWithheld reports whether issueUID had its introduction event withheld and
// has not been introduced into the seeded stream.
func (f *RelaySeedFilter) IsWithheld(issueUID string) bool {
	return f != nil && issueUID != "" && f.withheld[issueUID]
}

// ObserveIntroduced records an issue whose creation or snapshot is already
// present in the seeded stream or an installed checkpoint.
func (f *RelaySeedFilter) ObserveIntroduced(event db.RemoteEvent) {
	if event.Type != "issue.created" && event.Type != "issue.snapshot" {
		return
	}
	issueUID := db.EventIssueUID(event.IssueUID)
	if issueUID == "" {
		return
	}
	if f.introduced == nil {
		f.introduced = map[string]bool{}
	}
	f.introduced[issueUID] = true
	delete(f.withheld, issueUID)
}

func (f *RelaySeedFilter) observeWithheld(event db.RemoteEvent) {
	if event.Type != "issue.created" && event.Type != "issue.snapshot" {
		return
	}
	issueUID := db.EventIssueUID(event.IssueUID)
	if issueUID == "" || f.introduced[issueUID] {
		return
	}
	if f.withheld == nil {
		f.withheld = map[string]bool{}
	}
	f.withheld[issueUID] = true
}

// ShouldSkipSeededEvent reports whether a non-root relay should withhold an
// unaccepted local event that crosses a project boundary or depends on an
// issue whose introduction was withheld earlier in the ordered stream.
func (f *RelaySeedFilter) ShouldSkipSeededEvent(
	ctx context.Context,
	tx db.Transaction,
	instanceUID, projectUID string,
	event db.RemoteEvent,
	crosses func(db.RemoteEvent) (bool, error),
) (bool, error) {
	inHubStream, err := db.RelayEventInHubStream(ctx, tx, instanceUID, projectUID, event)
	if err != nil {
		return false, err
	}
	if inHubStream {
		f.ObserveIntroduced(event)
		return false, nil
	}
	return f.ShouldSkipLocalEvent(event, crosses)
}

// ShouldSkipLocalEvent reports whether an unaccepted local event should be
// withheld because it crosses a project boundary or depends on an issue whose
// introduction was withheld earlier in the ordered stream.
func (f *RelaySeedFilter) ShouldSkipLocalEvent(
	event db.RemoteEvent,
	crosses func(db.RemoteEvent) (bool, error),
) (bool, error) {
	if f.referencesWithheld(event) {
		f.observeWithheld(event)
		return true, nil
	}
	crossing, err := crosses(event)
	if err != nil {
		return false, err
	}
	if crossing {
		f.observeWithheld(event)
		return true, nil
	}
	f.ObserveIntroduced(event)
	return false, nil
}

func (f *RelaySeedFilter) referencesWithheld(event db.RemoteEvent) bool {
	if len(f.withheld) == 0 {
		return false
	}
	issueUID := db.EventIssueUID(event.IssueUID)
	isIntro := event.Type == "issue.created" || event.Type == "issue.snapshot"
	if !isIntro && issueUID != "" && f.withheld[issueUID] {
		return true
	}
	if event.RelatedIssueUID != nil && f.withheld[*event.RelatedIssueUID] {
		return true
	}
	payload := db.PayloadMap(event.Payload)
	if len(payload) == 0 {
		return false
	}
	for _, key := range []string{"from_uid", "to_uid", "from_issue_uid", "to_issue_uid", "link_from_uid", "link_to_uid", "parent_uid"} {
		if uid, ok := db.StringValue(payload[key]); ok && f.withheld[uid] {
			return true
		}
	}
	if event.Type == "issue.links_changed" {
		for _, key := range []string{"parent_set_uid", "parent_removed_uid"} {
			if uid, ok := db.StringValue(payload[key]); ok && f.withheld[uid] {
				return true
			}
		}
		for _, key := range []string{
			"blocks_added_uids", "blocks_removed_uids",
			"blocked_by_added_uids", "blocked_by_removed_uids",
			"related_added_uids", "related_removed_uids",
		} {
			raw, found := payload[key]
			if !found {
				continue
			}
			var uids []string
			if json.Unmarshal(raw, &uids) == nil {
				for _, uid := range uids {
					if f.withheld[uid] {
						return true
					}
				}
			}
		}
	}
	if isIntro || event.Type == db.RepeatedImportEventType {
		if raw, found := payload["links"]; found {
			var links []db.IssueDocumentLink
			if json.Unmarshal(raw, &links) == nil {
				for _, link := range links {
					if f.withheld[link.ToIssueUID] {
						return true
					}
				}
			}
		}
	}
	if event.Type == "issue.closed" || event.Type == "issue.close_history" {
		if raw, found := payload["evidence"]; found {
			var evidence []db.Evidence
			if json.Unmarshal(raw, &evidence) == nil {
				for _, item := range evidence {
					if item.Type != "duplicate-of" && item.Type != "superseded-by" {
						continue
					}
					if parsed, err := shortid.Parse(item.IssueRef); err == nil && parsed.ULID != "" && f.withheld[parsed.ULID] {
						return true
					}
				}
			}
		}
	}
	return false
}

// replicaStreamLookup resolves a hub-stream issue that left a replica through a
// local move as part of the replica's stream. Downstream peers may receive the
// hub's copy whether or not they may see the local project holding it.
func replicaStreamLookup(ctx context.Context, tx db.Transaction, lookup *db.EventIssueLookup, streamUID string) *db.EventIssueLookup {
	if lookup == nil || tx == nil || streamUID == "" {
		return lookup
	}
	inStream := func(issue db.Issue, err error) (db.Issue, error) {
		if err != nil || issue.ProjectUID == "" || issue.ProjectUID == streamUID {
			return issue, err
		}
		held, err := db.RelayIssueHeldLocally(ctx, tx, issue.UID, streamUID)
		if held {
			issue.ProjectUID = streamUID
		}
		return issue, err
	}
	return db.NewEventIssueLookup(
		func(uid string) (db.Issue, error) { return inStream(lookup.IssueByUID(uid)) },
		func(projectUID, ref string) (db.Issue, error) { return inStream(lookup.IssueByRef(projectUID, ref)) },
		func(uid string) (db.Issue, error) { return inStream(lookup.CommentIssueByUID(uid)) },
	)
}
