package federationtest

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/dbtest"
	"go.kenn.io/kata/internal/teammate/selection"
	"go.kenn.io/kata/internal/uid"
)

// repeatedImportHub is one hub project that already holds a first import of a
// spoke project, plus the snapshot events that import pushed.
type repeatedImportHub struct {
	hub       db.Storage
	target    db.Project
	first     []db.Event
	firstUID  string
	firstID   int64
	issueUID  string
	otherUID  string
	commentAt time.Time
}

func newRepeatedImportHub(t *testing.T, source db.Storage, backend dbtest.Backend) repeatedImportHub {
	t.Helper()
	ctx := t.Context()
	project, err := source.CreateProject(ctx, "spoke-project")
	require.NoError(t, err)
	owner := "bob"
	priority := int64(2)
	issue, _, err := source.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID, Title: "First import", Body: "old body", Author: "alice",
		Labels: []string{"bug", "stale"}, Owner: &owner, Priority: &priority,
	})
	require.NoError(t, err)
	other, _, err := source.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Untouched", Author: "alice"})
	require.NoError(t, err)
	comment, _, err := source.CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Author: "alice", Body: "first"})
	require.NoError(t, err)

	hub, target, enrollment, events := adoptionHelpers(backend).Push(t, source, project)
	return repeatedImportHub{
		hub: hub, target: target, first: events, firstUID: source.InstanceUID(),
		firstID: enrollment, issueUID: issue.UID, otherUID: other.UID,
		commentAt: comment.CreatedAt,
	}
}

// pushRepeatedImportBaseline sends events as one complete adoption baseline,
// the shape a migrate or adoption push uses.
func pushRepeatedImportBaseline(t *testing.T, hub db.Storage, projectID, enrollmentID int64, spokeUID string, events []db.RemoteEvent) (db.FederationIngestResult, error) {
	t.Helper()
	return pushRepeatedImportBaselineWithFeatures(t.Context(), t, hub, projectID, enrollmentID, spokeUID, events, db.SupportedEventFeatures)
}

func pushRepeatedImportBaselineWithFeatures(ctx context.Context, t *testing.T, hub db.Storage, projectID, enrollmentID int64, spokeUID string, events []db.RemoteEvent, features string) (db.FederationIngestResult, error) {
	t.Helper()
	batch := make([]db.FederationIngestEvent, 0, len(events))
	for index, event := range events {
		batch = append(batch, db.FederationIngestEvent{SourceEventID: int64(index + 1), Event: event})
	}
	return hub.IngestFederationEvents(ctx, db.FederationIngestParams{
		EventFeatures: features, ProjectID: projectID, FederationEnrollmentID: enrollmentID,
		SpokeInstanceUID: spokeUID, BoundActor: "operator", AllowSnapshotAuthorPreservation: true,
		AdoptionBaseline:                 db.FederationAdoptionBaselineComplete,
		AdoptionBaselineEndSourceEventID: int64(len(batch)), Events: batch,
	})
}

// repeatedImportCopy builds the adoption snapshots another Kata home would
// push for its own copy of the same project. edit changes each issue's
// snapshot payload; the events get that home's origin, fresh UIDs and a later
// clock. It also enrolls the home on the hub project.
func (h repeatedImportHub) repeatedImportCopy(t *testing.T, target db.Project, edit func(issueUID string, payload map[string]any)) (string, int64, []db.RemoteEvent) {
	t.Helper()
	origin, err := uid.New()
	require.NoError(t, err)
	enrollment, err := h.hub.CreateFederationEnrollment(t.Context(), db.CreateFederationEnrollmentParams{
		SpokeInstanceUID: origin, ProjectID: &target.ID, Actor: "operator",
		Capabilities: "pull,push", AllowAdoptionSnapshotAuthors: true,
	})
	require.NoError(t, err)
	copied := make([]db.RemoteEvent, 0, len(h.first))
	for _, source := range h.first {
		if source.Type != "issue.snapshot" {
			continue
		}
		event := dbtest.PortableNativeEvent(source)
		event.EventUID, err = uid.New()
		require.NoError(t, err)
		event.OriginInstanceUID = origin
		event.ProjectUID = target.UID
		event.ProjectName = target.Name
		event.HLCPhysicalMS += 60_000
		event.CreatedAt = event.CreatedAt.Add(time.Minute)
		payload := map[string]any{}
		require.NoError(t, json.Unmarshal(event.Payload, &payload))
		edit(*event.IssueUID, payload)
		event.Payload = dbtest.MustNativeJSON(t, payload)
		dbtest.ResignNativeEvent(t, &event)
		copied = append(copied, event)
	}
	return origin, enrollment.Enrollment.ID, copied
}

func repeatedImportShiftUpdatedAt(t *testing.T, payload map[string]any, delta time.Duration) {
	t.Helper()
	current, err := time.Parse(time.RFC3339Nano, payload["updated_at"].(string))
	require.NoError(t, err)
	payload["updated_at"] = current.Add(delta).UTC().Format(db.EventTimestampFormat)
}

func repeatedImportLabels(t *testing.T, hub db.Storage, issueID int64) []string {
	t.Helper()
	rows, err := hub.LabelsByIssue(t.Context(), issueID)
	require.NoError(t, err)
	labels := make([]string, 0, len(rows))
	for _, row := range rows {
		labels = append(labels, row.Label)
	}
	return labels
}

// A hub accepts a repeated adoption or migrate push for issues it already
// holds: newer copies update the issue, older and identical copies change
// nothing, and comments merge by UID with their original author and time.
func checkFederationRepeatedImport(t *testing.T, source db.Storage, backend dbtest.Backend) error {
	ctx := t.Context()
	h := newRepeatedImportHub(t, source, backend)
	hub := h.hub

	laterComment := h.commentAt.Add(2 * time.Hour).UTC().Format(db.EventTimestampFormat)
	newIssueUID, err := uid.New()
	require.NoError(t, err)
	newerOrigin, newerEnrollment, newer := h.repeatedImportCopy(t, h.target, func(issueUID string, payload map[string]any) {
		if issueUID != h.issueUID {
			return
		}
		// The copy is newer than the hub issue and older than anything the
		// hub writes from now on.
		repeatedImportShiftUpdatedAt(t, payload, 10*time.Millisecond)
		payload["title"] = "Current copy"
		payload["body"] = "new body"
		payload["status"] = "closed"
		payload["closed_reason"] = "done"
		payload["closed_at"] = payload["updated_at"]
		delete(payload, "owner")
		delete(payload, "priority")
		payload["labels"] = []string{"bug", "shipped"}
		payload["metadata"] = map[string]any{"team": "core"}
		comments := payload["comments"].([]any)
		// The current copy re-saved the known comment without changing its text.
		require.NotEmpty(t, comments)
		known, ok := comments[0].(map[string]any)
		require.True(t, ok)
		known["edited_at"] = laterComment
		payload["comments"] = append(comments, map[string]any{
			"comment_uid": "01ARZ3NDEKTSV4RRFFQ69G5FC2", "author": "carol",
			"body": "second", "created_at": laterComment,
		})
	})
	// The newer copy also has a task the first import never saw.
	require.NotEmpty(t, newer)
	extra := newer[0]
	extra.EventUID, err = uid.New()
	require.NoError(t, err)
	extra.IssueUID = &newIssueUID
	extra.Payload = dbtest.MustNativeJSON(t, map[string]any{
		"uid": newIssueUID, "short_id": strings.ToLower(newIssueUID[len(newIssueUID)-4:]), "title": "Only in the current copy", "body": "", "author": "carol",
		"status": "open", "metadata": map[string]any{}, "created_at": laterComment, "updated_at": laterComment,
	})
	dbtest.ResignNativeEvent(t, &extra)
	newer = append(newer, extra)

	// A spoke that cannot replay a repeated import keeps the old refusal.
	_, err = pushRepeatedImportBaselineWithFeatures(ctx, t, hub, h.target.ID, newerEnrollment, newerOrigin, newer, db.CronEventFeature)
	require.ErrorIs(t, err, db.ErrFederationIngestValidation)
	require.ErrorContains(t, err, "targets existing issue")

	result, err := pushRepeatedImportBaseline(t, hub, h.target.ID, newerEnrollment, newerOrigin, newer)
	require.NoError(t, err, "a repeated import of known issues is accepted")
	require.Equal(t, len(newer), result.Accepted+result.Duplicates)
	// The hub writes ordinary events for the winning copy and stores no second
	// snapshot, so every snapshot in its log stays a complete baseline.
	snapshots, err := hub.EventsAfter(ctx, db.EventsAfterParams{ProjectID: h.target.ID, IssueUID: h.issueUID, Types: []string{"issue.snapshot"}, Limit: 10})
	require.NoError(t, err)
	require.Len(t, snapshots, 1)
	require.Equal(t, h.firstUID, snapshots[0].OriginInstanceUID)
	// The hub names the snapshots it did not store, so the pushing home can
	// delete them and take the hub's state.
	var held []string
	for _, event := range newer {
		if *event.IssueUID != newIssueUID {
			held = append(held, event.EventUID)
		}
	}
	require.ElementsMatch(t, held, result.SupersededEventUIDs)

	issue, err := hub.IssueByUID(ctx, h.issueUID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, "Current copy", issue.Title)
	require.Equal(t, "new body", issue.Body)
	require.Equal(t, "closed", issue.Status)
	require.NotNil(t, issue.ClosedReason)
	require.Equal(t, "done", *issue.ClosedReason)
	require.NotNil(t, issue.ClosedAt)
	require.Nil(t, issue.Owner)
	require.Nil(t, issue.Priority)
	require.JSONEq(t, `{"team":"core"}`, string(issue.Metadata))
	require.ElementsMatch(t, []string{"bug", "shipped"}, repeatedImportLabels(t, hub, issue.ID))
	comments, err := hub.CommentsByIssue(ctx, issue.ID)
	require.NoError(t, err)
	require.Len(t, comments, 2)
	require.Equal(t, "alice", comments[0].Author)
	require.Equal(t, "first", comments[0].Body)
	require.True(t, h.commentAt.Equal(comments[0].CreatedAt), "a known comment keeps its created time")
	require.NotNil(t, comments[0].EditedAt, "a newer copy's edit time is stored even when the text is unchanged")
	require.Equal(t, laterComment, comments[0].EditedAt.UTC().Format(db.EventTimestampFormat))
	require.Equal(t, "carol", comments[1].Author)
	require.Equal(t, laterComment, comments[1].CreatedAt.UTC().Format(db.EventTimestampFormat))
	added, err := hub.IssueByUID(ctx, newIssueUID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, "Only in the current copy", added.Title)
	untouched, err := hub.IssueByUID(ctx, h.otherUID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, "Untouched", untouched.Title)

	// The same push again succeeds and writes nothing.
	lastEvent, err := hub.MaxEventID(ctx)
	require.NoError(t, err)
	result, err = pushRepeatedImportBaseline(t, hub, h.target.ID, newerEnrollment, newerOrigin, newer)
	require.NoError(t, err)
	require.Zero(t, result.Accepted)
	require.Equal(t, len(newer), result.Duplicates)
	afterRetry, err := hub.MaxEventID(ctx)
	require.NoError(t, err)
	require.Equal(t, lastEvent, afterRetry, "an identical copy writes no event")

	// Someone edits the issue on the hub. Importing the same copy again, as a
	// retry or from another home, leaves the edit in place.
	hubBody := "edited on the hub"
	_, _, _, err = hub.EditIssue(ctx, db.EditIssueParams{IssueID: issue.ID, Actor: "worker", Body: &hubBody})
	require.NoError(t, err)
	lastEvent, err = hub.MaxEventID(ctx)
	require.NoError(t, err)
	result, err = pushRepeatedImportBaseline(t, hub, h.target.ID, newerEnrollment, newerOrigin, newer)
	require.NoError(t, err)
	require.Zero(t, result.Accepted)
	againOrigin, againEnrollment, againCopy := h.repeatedImportCopy(t, h.target, func(issueUID string, payload map[string]any) {
		if issueUID == h.issueUID {
			repeatedImportShiftUpdatedAt(t, payload, 10*time.Millisecond)
			payload["title"] = "Current copy"
			payload["body"] = "new body"
		}
	})
	result, err = pushRepeatedImportBaseline(t, hub, h.target.ID, againEnrollment, againOrigin, againCopy)
	require.NoError(t, err)
	require.Zero(t, result.Accepted)
	afterRetry, err = hub.MaxEventID(ctx)
	require.NoError(t, err)
	require.Equal(t, lastEvent, afterRetry, "importing the same copy after an edit writes nothing")
	edited, err := hub.IssueByUID(ctx, h.issueUID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, hubBody, edited.Body, "the edit wins over the same copy imported again")
	require.Equal(t, "Current copy", edited.Title)
	issue = edited
	again, err := hub.IssueByUID(ctx, h.issueUID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, issue.Revision, again.Revision)

	// An older copy must not overwrite the newer hub state.
	olderOrigin, olderEnrollment, older := h.repeatedImportCopy(t, h.target, func(issueUID string, payload map[string]any) {
		if issueUID == h.issueUID {
			payload["import_mappings"] = []any{map[string]any{"source": "github:R", "external_id": "I1"}}
		}
		repeatedImportShiftUpdatedAt(t, payload, -time.Hour)
		payload["title"] = "Stale copy"
		payload["labels"] = []string{"ancient"}
		if stale, ok := payload["comments"].([]any); ok {
			payload["comments"] = append(stale, map[string]any{
				"comment_uid": "01ARZ3NDEKTSV4RRFFQ69G5FC3", "author": "dave",
				"body": "only in the stale copy", "created_at": laterComment,
			})
		}
	})
	result, err = pushRepeatedImportBaseline(t, hub, h.target.ID, olderEnrollment, olderOrigin, older)
	require.NoError(t, err, "an older copy is accepted and skipped")
	require.Len(t, result.SupersededEventUIDs, len(older))
	mapped, err := hub.ImportMappingBySource(ctx, h.target.ID, "github:R", "issue", "I1")
	require.NoError(t, err)
	require.Equal(t, &issue.ID, mapped.IssueID)
	afterStale, err := hub.MaxEventID(ctx)
	require.NoError(t, err)
	require.Equal(t, lastEvent, afterStale, "an older copy writes no event")
	comments, err = hub.CommentsByIssue(ctx, issue.ID)
	require.NoError(t, err)
	require.Len(t, comments, 2, "an older copy adds no comment")
	kept, err := hub.IssueByUID(ctx, h.issueUID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, "Current copy", kept.Title)
	require.Equal(t, "closed", kept.Status)
	require.ElementsMatch(t, []string{"bug", "shipped"}, repeatedImportLabels(t, hub, kept.ID))
	untouched, err = hub.IssueByUID(ctx, h.otherUID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, "Untouched", untouched.Title)

	// A large adoption arrives in chunks. A first chunk that holds only issues
	// the hub already has stores nothing, and the next chunk must still be
	// accepted.
	splitOrigin, splitEnrollment, split := h.repeatedImportCopy(t, h.target, func(_ string, payload map[string]any) {
		repeatedImportShiftUpdatedAt(t, payload, -2*time.Hour)
	})
	require.Greater(t, len(split), 1)
	chunk := func(mode string, from, to int) (db.FederationIngestResult, error) {
		batch := make([]db.FederationIngestEvent, 0, to-from)
		for index := from; index < to; index++ {
			batch = append(batch, db.FederationIngestEvent{SourceEventID: int64(index + 1), Event: split[index]})
		}
		return hub.IngestFederationEvents(ctx, db.FederationIngestParams{
			EventFeatures: db.SupportedEventFeatures, ProjectID: h.target.ID, FederationEnrollmentID: splitEnrollment,
			SpokeInstanceUID: splitOrigin, BoundActor: "operator", AllowSnapshotAuthorPreservation: true,
			AdoptionBaseline: mode, AdoptionBaselineEndSourceEventID: int64(len(split)), Events: batch,
		})
	}
	_, err = chunk(db.FederationAdoptionBaselineOpen, 0, 1)
	require.NoError(t, err)
	_, err = chunk(db.FederationAdoptionBaselineOpen, 0, 1)
	require.NoError(t, err, "a retried chunk is accepted again")
	_, err = chunk(db.FederationAdoptionBaselineComplete, 1, len(split))
	require.NoError(t, err, "the adoption continues after a chunk that stored nothing")
	_, err = chunk(db.FederationAdoptionBaselineComplete, 1, len(split))
	require.NoError(t, err, "the finished adoption can be retried")
	afterSplit, err := hub.MaxEventID(ctx)
	require.NoError(t, err)
	require.Equal(t, lastEvent, afterSplit)

	// A copy may carry a link to an issue of another hub project. The hub
	// writes that link only with the pushing home's authority over the other
	// project, as it does for a fresh snapshot.
	elsewhere, err := hub.CreateProject(ctx, "other-hub-project")
	require.NoError(t, err)
	_, err = hub.EnableProjectFederation(ctx, elsewhere.ID, "operator")
	require.NoError(t, err)
	peer, _, err := hub.CreateIssue(ctx, db.CreateIssueParams{ProjectID: elsewhere.ID, Title: "peer", Author: "alice"})
	require.NoError(t, err)
	linkedOrigin, linkedEnrollment, linked := h.repeatedImportCopy(t, h.target, func(issueUID string, payload map[string]any) {
		repeatedImportShiftUpdatedAt(t, payload, 48*time.Hour)
		if issueUID == h.issueUID {
			payload["links"] = []any{map[string]any{"type": "blocks", "to_issue_uid": peer.UID, "author": "operator"}}
		}
	})
	_, err = pushRepeatedImportBaseline(t, hub, h.target.ID, linkedEnrollment, linkedOrigin, linked)
	require.Error(t, err, "a home enrolled in one project cannot link into another")
	peerLinks, err := hub.LinksByIssue(ctx, peer.ID)
	require.NoError(t, err)
	require.Empty(t, peerLinks)

	// Another holder has claimed the issue. A winning copy still applies, and
	// the hub records the conflict as it does for any other pushed change.
	holder, err := uid.New()
	require.NoError(t, err)
	_, err = hub.AcquireClaim(ctx, db.AcquireClaimParams{
		ProjectID: h.target.ID, IssueRef: issue.ShortID, ClaimKind: "hard", Now: time.Now().UTC(),
		Principal: db.ClaimPrincipal{HolderInstanceUID: holder, Holder: "holder"},
	})
	require.NoError(t, err)
	claimedOrigin, claimedEnrollment, claimed := h.repeatedImportCopy(t, h.target, func(issueUID string, payload map[string]any) {
		repeatedImportShiftUpdatedAt(t, payload, 72*time.Hour)
		if issueUID == h.issueUID {
			payload["title"] = "Changed under a claim"
		}
	})
	result, err = pushRepeatedImportBaseline(t, hub, h.target.ID, claimedEnrollment, claimedOrigin, claimed)
	require.NoError(t, err)
	var eventTypes []string
	for _, event := range result.Events {
		eventTypes = append(eventTypes, event.Type)
	}
	require.Contains(t, eventTypes, "claim.violated")

	// Outside an adoption baseline the create-only guard still applies.
	for _, eventType := range []string{"issue.snapshot", "issue.created"} {
		fresh := dbtest.PortableNativeEvent(h.first[0])
		for _, event := range h.first {
			if event.Type == "issue.snapshot" && *event.IssueUID == h.issueUID {
				fresh = dbtest.PortableNativeEvent(event)
			}
		}
		fresh.EventUID, err = uid.New()
		require.NoError(t, err)
		fresh.Type = eventType
		fresh.HLCPhysicalMS += 120_000
		// Use the bound actor throughout so the event reaches the guard.
		payload := map[string]any{}
		require.NoError(t, json.Unmarshal(fresh.Payload, &payload))
		payload["author"] = "operator"
		delete(payload, "comments")
		fresh.Payload = dbtest.MustNativeJSON(t, payload)
		dbtest.ResignNativeEvent(t, &fresh)
		_, err = hub.IngestFederationEvents(ctx, db.FederationIngestParams{
			EventFeatures: db.SupportedEventFeatures, ProjectID: h.target.ID, FederationEnrollmentID: h.firstID,
			SpokeInstanceUID: h.firstUID, BoundActor: "operator",
			Events: []db.FederationIngestEvent{{SourceEventID: 1000, Event: fresh}},
		})
		require.ErrorIs(t, err, db.ErrFederationIngestValidation)
		require.ErrorContains(t, err, "fresh "+eventType+" targets existing issue "+h.issueUID)
	}
	return nil
}

// A reader without the feature is refused a project with a winning copy, and
// a copy can give a parent to an issue that has none.
func checkFederationRepeatedImportPlacement(t *testing.T, source db.Storage, backend dbtest.Backend) error {
	ctx := t.Context()
	h := newRepeatedImportHub(t, source, backend)
	hub := h.hub
	issue, err := hub.IssueByUID(ctx, h.issueUID, db.IncludeDeletedNo)
	require.NoError(t, err)

	origin, enrollment, copied := h.repeatedImportCopy(t, h.target, func(issueUID string, payload map[string]any) {
		if issueUID == h.issueUID {
			repeatedImportShiftUpdatedAt(t, payload, 10*time.Millisecond)
			payload["title"] = "Newer copy"
		}
	})
	_, err = pushRepeatedImportBaseline(t, hub, h.target.ID, enrollment, origin, copied)
	require.NoError(t, err)
	won, err := hub.IssueByUID(ctx, h.issueUID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, "Newer copy", won.Title)

	// A reader that does not know the hub's event for a winning copy would
	// skip it and keep stale state, so the hub refuses to serve the project to
	// it, as it does for a move.
	older := db.CronEventFeature + "," + db.IssueMoveEventFeature
	_, err = hub.ReadFederation(ctx, db.FederationReadParams{ProjectID: h.target.ID, Features: older, Limit: 100})
	require.ErrorIs(t, err, db.ErrUnsupportedEventFeatures)
	_, err = hub.ReadFederation(ctx, db.FederationReadParams{ProjectID: h.target.ID, Features: db.SupportedEventFeatures, Limit: 100})
	require.NoError(t, err)

	// Neither issue has a parent on the hub. The newer copy makes one the
	// child of the other, and both of its snapshots list the link.
	origin, enrollment, copied = h.repeatedImportCopy(t, h.target, func(issueUID string, payload map[string]any) {
		repeatedImportShiftUpdatedAt(t, payload, 20*time.Millisecond)
		if issueUID == h.issueUID {
			payload["links"] = []any{map[string]any{"type": "parent", "to_issue_uid": h.otherUID, "author": "operator"}}
		} else {
			payload["links"] = []any{map[string]any{"type": "parent", "to_issue_uid": h.issueUID, "incoming": true, "author": "operator"}}
		}
	})
	// The push carries a request teammate, but the link the hub rebuilds
	// from the copy is the pushing home's history, not that teammate's work.
	pushed, err := pushRepeatedImportBaselineWithFeatures(selection.WithRequest(ctx, "worker-1"), t, hub, h.target.ID, enrollment, origin, copied, db.SupportedEventFeatures)
	require.NoError(t, err)
	var linked []db.Event
	for _, event := range pushed.Events {
		if event.Type == "issue.linked" {
			linked = append(linked, event)
		}
	}
	require.Len(t, linked, 1)
	require.NotContains(t, linked[0].Payload, "attributed_teammate", "a reconstructed link is imported history")
	links, err := hub.LinksByIssue(ctx, issue.ID)
	require.NoError(t, err)
	require.Len(t, links, 1, "the copy's parent link is added once")
	require.Equal(t, "parent", links[0].Type)
	require.Equal(t, h.issueUID, links[0].FromIssueUID)
	require.Equal(t, h.otherUID, links[0].ToIssueUID)

	// Two homes adopt newer copies. The home with the newest data adopted
	// first but pushes second. Its copy still wins on the hub and after a
	// rebuild from history.
	copyAt := func(title string, updated, adoptedAfter time.Duration) (string, int64, []db.RemoteEvent) {
		origin, enrollment, copied := h.repeatedImportCopy(t, h.target, func(issueUID string, payload map[string]any) {
			repeatedImportShiftUpdatedAt(t, payload, updated)
			if issueUID == h.issueUID {
				payload["title"] = title
			}
		})
		for i := range copied {
			copied[i].HLCPhysicalMS += adoptedAfter.Milliseconds()
			dbtest.ResignNativeEvent(t, &copied[i])
		}
		return origin, enrollment, copied
	}
	newestOrigin, newestEnrollment, newest := copyAt("Newest copy", 40*time.Millisecond, 30*time.Second)
	laterOrigin, laterEnrollment, later := copyAt("Adopted later", 30*time.Millisecond, time.Minute)
	_, err = pushRepeatedImportBaseline(t, hub, h.target.ID, laterEnrollment, laterOrigin, later)
	require.NoError(t, err)
	_, err = pushRepeatedImportBaseline(t, hub, h.target.ID, newestEnrollment, newestOrigin, newest)
	require.NoError(t, err)
	current, err := hub.IssueByUID(ctx, h.issueUID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, "Newest copy", current.Title, "the newest copy wins whichever home adopted first")
	require.NoError(t, hub.MaterializeFederatedProject(ctx, h.target.ID))
	current, err = hub.IssueByUID(ctx, h.issueUID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, "Newest copy", current.Title, "a rebuild from history keeps the newest copy")
	return nil
}

// An issue UID is unique across the hub. A snapshot for a UID that another
// project holds is refused with a validation error that names the conflict,
// including when that project is archived.
func checkFederationImportIssueHeldElsewhere(t *testing.T, source db.Storage, backend dbtest.Backend) error {
	ctx := t.Context()
	h := newRepeatedImportHub(t, source, backend)
	hub := h.hub
	replacement, err := hub.CreateProject(ctx, "replacement-project")
	require.NoError(t, err)
	_, err = hub.EnableProjectFederation(ctx, replacement.ID, "operator")
	require.NoError(t, err)

	for _, archived := range []bool{false, true} {
		if archived {
			_, _, err = hub.RemoveProject(ctx, db.RemoveProjectParams{ProjectID: h.target.ID, Actor: "operator", Force: true})
			require.NoError(t, err)
		}
		origin, enrollment, copied := h.repeatedImportCopy(t, replacement, func(string, map[string]any) {})
		_, err = pushRepeatedImportBaseline(t, hub, replacement.ID, enrollment, origin, copied)
		require.ErrorIs(t, err, db.ErrFederationIngestValidation, "archived=%v", archived)
		require.NotErrorIs(t, err, db.ErrNotFound, "archived=%v", archived)
		require.ErrorContains(t, err, "another project on this hub")
		var named bool
		for _, issueUID := range []string{h.issueUID, h.otherUID} {
			named = named || strings.Contains(err.Error(), issueUID)
		}
		require.True(t, named, "the error names the conflicting issue: %v", err)
		_, lookupErr := hub.IssueByUID(ctx, h.issueUID, db.IncludeDeletedYes)
		require.NoError(t, lookupErr, "the refused push leaves the held issue in place")
	}
	return nil
}

// A home acknowledges a push by deleting its own adoption snapshots that the
// hub did not store, advancing its push cursor, and rebuilding the project,
// all together. It waits while one of those snapshots is its only record of an
// issue. Nothing else may go: not another event of this home, and not a
// snapshot another home wrote.
func checkFederationAcknowledgePush(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "spoke-project")
	require.NoError(t, err)
	_, _, err = store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "first", Author: "alice"})
	require.NoError(t, err)
	_, _, err = store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "second", Author: "alice"})
	require.NoError(t, err)
	adopted, err := store.AdoptProjectIntoFederation(ctx, db.AdoptProjectIntoFederationParams{
		ProjectID: project.ID, HubURL: "https://daemon.example", HubProjectID: 7, HubProjectUID: project.UID, Actor: "operator",
	})
	require.NoError(t, err)
	listSnapshots := func() []string {
		events, err := store.EventsAfter(ctx, db.EventsAfterParams{ProjectID: project.ID, Types: []string{"issue.snapshot"}, Limit: 10})
		require.NoError(t, err)
		uids := make([]string, 0, len(events))
		for _, event := range events {
			uids = append(uids, event.UID)
		}
		return uids
	}
	snapshots, err := store.EventsAfter(ctx, db.EventsAfterParams{ProjectID: project.ID, Types: []string{"issue.snapshot"}, Limit: 10})
	require.NoError(t, err)
	require.Len(t, snapshots, 2)
	waiting, held := snapshots[0], snapshots[1]

	// The home edits the issue whose snapshot stays.
	kept, err := store.IssueByUID(ctx, *waiting.IssueUID, db.IncludeDeletedNo)
	require.NoError(t, err)
	edited := "edited at home"
	_, edit, _, err := store.EditIssue(ctx, db.EditIssueParams{IssueID: kept.ID, Title: &edited, Actor: "alice"})
	require.NoError(t, err)
	require.NotNil(t, edit)

	// A pull brought the hub's copy of the other issue.
	otherHome, err := uid.New()
	require.NoError(t, err)
	foreignUID, err := uid.New()
	require.NoError(t, err)
	remote := dbtest.PortableNativeEvent(held)
	remote.EventUID, remote.OriginInstanceUID = foreignUID, otherHome
	payload := map[string]any{}
	require.NoError(t, json.Unmarshal(remote.Payload, &payload))
	payload["title"] = "hub copy"
	remote.Payload = dbtest.MustNativeJSON(t, payload)
	dbtest.ResignNativeEvent(t, &remote)
	_, err = store.InsertRemoteEvents(ctx, project.ID, []db.RemoteEvent{remote})
	require.NoError(t, err)

	// The first snapshot is the home's only record of its issue, so nothing
	// is acknowledged.
	err = store.AcknowledgeFederationPush(ctx, project.ID, edit.ID, []string{waiting.UID, held.UID})
	require.ErrorIs(t, err, db.ErrFederationPushAwaitsPull)
	require.ElementsMatch(t, []string{waiting.UID, held.UID, foreignUID}, listSnapshots())
	binding, err := store.FederationBindingByProject(ctx, project.ID)
	require.NoError(t, err)
	require.Equal(t, adopted.Binding.PushCursorEventID, binding.PushCursorEventID, "a waiting push leaves the cursor")

	shown, err := store.MaxEventID(ctx)
	require.NoError(t, err)
	for round := range 2 {
		publishCtx, published := db.WithFederationMoveResetCapture(ctx)
		require.NoError(t, store.AcknowledgeFederationPush(publishCtx, project.ID, edit.ID, []string{held.UID, edit.UID, foreignUID}))
		cursor, err := store.MaxEventID(ctx)
		require.NoError(t, err)
		require.Greater(t, cursor, shown, "the rebuild changes visible rows, so it writes an event that moves a browser's cursor")
		if round == 0 {
			require.Equal(t, []db.FederationProjectReset{{ProjectID: project.ID, EventID: cursor}}, published.Resets,
				"the caller gets the committed reset to publish to open clients")
		} else {
			require.Empty(t, published.Resets, "a repeat deletes nothing and publishes nothing")
		}
		binding, err := store.FederationBindingByProject(ctx, project.ID)
		require.NoError(t, err)
		require.Equal(t, edit.ID, binding.PushCursorEventID, "the push cursor advances with the deletion")
		require.ElementsMatch(t, []string{waiting.UID, foreignUID}, listSnapshots(), "only this home's named snapshot is deleted")
		stays, err := store.EventsByUIDs(ctx, project.ID, []string{edit.UID})
		require.NoError(t, err)
		require.Len(t, stays, 1, "an event that is not a snapshot stays")
		rebuilt, err := store.IssueByUID(ctx, *held.IssueUID, db.IncludeDeletedNo)
		require.NoError(t, err)
		require.Equal(t, "hub copy", rebuilt.Title, "the issue is rebuilt from the history that remains")
		untouched, err := store.IssueByUID(ctx, *waiting.IssueUID, db.IncludeDeletedNo)
		require.NoError(t, err)
		require.Equal(t, "edited at home", untouched.Title)
	}

	// The hub's history of an issue is not always another home's creation.
	// When this home adopted the issue before, the hub returns the home's own
	// earlier creation, and that is enough to let the newer snapshot go.
	earlier := dbtest.PortableNativeEvent(waiting)
	earlier.EventUID, err = uid.New()
	require.NoError(t, err)
	earlier.HLCPhysicalMS -= 60_000
	dbtest.ResignNativeEvent(t, &earlier)
	_, err = store.InsertRemoteEvents(ctx, project.ID, []db.RemoteEvent{earlier})
	require.NoError(t, err)
	require.NoError(t, store.AcknowledgeFederationPush(ctx, project.ID, edit.ID, []string{waiting.UID}))
	require.ElementsMatch(t, []string{earlier.EventUID, foreignUID}, listSnapshots())
	return nil
}

// A newer copy that joins an existing hub project with --adopt-existing keeps
// incoming blockers and related links pointing from older unchanged (or
// hub-edited) issues to new or winning issues, without re-emitting already-held
// links on later winning copies.
func checkFederationRepeatedImportIncomingLinks(t *testing.T, hub db.Storage, backend dbtest.Backend) error {
	ctx := t.Context()
	hubProject, err := hub.CreateProject(ctx, "hub-project")
	require.NoError(t, err)
	_, err = hub.EnableProjectFederation(ctx, hubProject.ID, "operator")
	require.NoError(t, err)
	hubBinding, err := hub.FederationBindingByProject(ctx, hubProject.ID)
	require.NoError(t, err)

	oldBlocker, _, err := hub.CreateIssue(ctx, db.CreateIssueParams{ProjectID: hubProject.ID, Title: "Old blocker", Author: "alice"})
	require.NoError(t, err)
	oldPeer, _, err := hub.CreateIssue(ctx, db.CreateIssueParams{ProjectID: hubProject.ID, Title: "Old peer", Author: "alice"})
	require.NoError(t, err)
	oldTask, _, err := hub.CreateIssue(ctx, db.CreateIssueParams{ProjectID: hubProject.ID, Title: "Old task", Author: "alice"})
	require.NoError(t, err)
	oldLinkOnly, _, err := hub.CreateIssue(ctx, db.CreateIssueParams{ProjectID: hubProject.ID, Title: "Link-only old task", Author: "alice"})
	require.NoError(t, err)

	// Edit oldBlocker on the hub so its copy on the joining home is strictly older.
	hubBlockerTitle := "Hub-updated blocker"
	_, _, _, err = hub.EditIssue(ctx, db.EditIssueParams{IssueID: oldBlocker.ID, Title: &hubBlockerTitle, Actor: "operator"})
	require.NoError(t, err)
	oldBlocker, err = hub.IssueByUID(ctx, oldBlocker.UID, db.IncludeDeletedNo)
	require.NoError(t, err)

	adoptAndPush := func(copyStore db.Storage, localProjectID int64) db.FederationIngestResult {
		t.Helper()
		enrollment, err := hub.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
			SpokeInstanceUID: copyStore.InstanceUID(), ProjectID: &hubProject.ID,
			Actor: "operator", Capabilities: "pull,push", AllowAdoptionSnapshotAuthors: true,
		})
		require.NoError(t, err)
		_, err = copyStore.AdoptProjectIntoFederation(ctx, db.AdoptProjectIntoFederationParams{
			ProjectID: localProjectID, HubURL: "https://hub.example",
			HubProjectID: hubProject.ID, HubProjectUID: hubProject.UID,
			ReplayHorizonEventID: hubBinding.ReplayHorizonEventID,
			Actor:                "operator", HubEventFeatures: db.SupportedEventFeatures,
		})
		require.NoError(t, err)
		stored, err := copyStore.PendingFederationPushEvents(ctx, localProjectID, copyStore.InstanceUID(), 0, 100)
		require.NoError(t, err)
		var snapshots []db.RemoteEvent
		for _, event := range stored {
			if event.Type == "issue.snapshot" {
				snapshots = append(snapshots, dbtest.PortableNativeEvent(event))
			}
		}
		res, err := pushRepeatedImportBaseline(t, hub, hubProject.ID, enrollment.Enrollment.ID, copyStore.InstanceUID(), snapshots)
		require.NoError(t, err)
		return res
	}

	setUpdatedAt := func(store db.Storage, issueID int64, at time.Time) {
		t.Helper()
		sqlStore := store.(interface {
			ExecContext(context.Context, string, ...any) (sql.Result, error)
		})
		_, err := sqlStore.ExecContext(ctx, `UPDATE issues SET updated_at=$1 WHERE id=$2`, at.UTC().Format(db.EventTimestampFormat), issueID)
		require.NoError(t, err)
	}

	copyStore := backend.Open(t)
	t.Cleanup(func() { _ = copyStore.Close() })
	localProject, err := copyStore.CreateProject(ctx, "spoke-project")
	require.NoError(t, err)
	copyBlocker, _, err := copyStore.CreateIssue(ctx, db.CreateIssueParams{ProjectID: localProject.ID, UID: oldBlocker.UID, Title: "Old blocker", Author: "alice"})
	require.NoError(t, err)
	copyPeer, _, err := copyStore.CreateIssue(ctx, db.CreateIssueParams{ProjectID: localProject.ID, UID: oldPeer.UID, Title: oldPeer.Title, Author: "alice"})
	require.NoError(t, err)
	copyTask, _, err := copyStore.CreateIssue(ctx, db.CreateIssueParams{ProjectID: localProject.ID, UID: oldTask.UID, Title: oldTask.Title, Author: "alice"})
	require.NoError(t, err)
	copyLinkOnly, _, err := copyStore.CreateIssue(ctx, db.CreateIssueParams{ProjectID: localProject.ID, UID: oldLinkOnly.UID, Title: oldLinkOnly.Title, Author: "alice"})
	require.NoError(t, err)

	// Make oldBlocker older and oldPeer equal so neither wins repeated adoption.
	setUpdatedAt(copyStore, copyBlocker.ID, oldBlocker.UpdatedAt.Add(-time.Hour))
	setUpdatedAt(copyStore, copyPeer.ID, oldPeer.UpdatedAt)

	newBlocked, _, err := copyStore.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: localProject.ID, Title: "New blocked task", Author: "alice",
		Links: []db.InitialLink{{Type: "blocks", ToNumber: copyBlocker.ID, Incoming: true}},
	})
	require.NoError(t, err)
	newRelated, _, err := copyStore.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: localProject.ID, Title: "New related task", Author: "alice",
		Links: []db.InitialLink{{Type: "related", ToNumber: copyBlocker.ID}},
	})
	require.NoError(t, err)
	editedTitle := "Edited old task"
	_, err = copyStore.EditIssueAtomic(ctx, db.EditIssueAtomicParams{
		IssueID:      copyTask.ID,
		Actor:        "alice",
		Title:        &editedTitle,
		AddBlockedBy: []int64{copyBlocker.ID},
		AddRelated:   []int64{copyPeer.ID},
	})
	require.NoError(t, err)
	setUpdatedAt(copyStore, copyTask.ID, oldTask.UpdatedAt.Add(time.Hour))

	// Link-only edit (no title/body change) must advance updated_at on its own
	// so it wins repeated adoption and carries its incoming blocker.
	olderTime := oldLinkOnly.UpdatedAt.Add(-time.Hour)
	setUpdatedAt(hub, oldLinkOnly.ID, olderTime)
	setUpdatedAt(copyStore, copyLinkOnly.ID, olderTime)
	_, err = copyStore.EditIssueAtomic(ctx, db.EditIssueAtomicParams{
		IssueID:      copyLinkOnly.ID,
		Actor:        "alice",
		AddBlockedBy: []int64{copyBlocker.ID},
	})
	require.NoError(t, err)

	// A fresh task blocking a winning existing task in the same push must not
	// emit a redundant issue.linked event or lose its original link date.
	freshBlocker, _, err := copyStore.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: localProject.ID, Title: "Fresh blocker", Author: "alice",
		Links: []db.InitialLink{{Type: "blocks", ToNumber: copyTask.ID}},
	})
	require.NoError(t, err)
	historicalLinkDate := "2025-01-15T10:00:00.000Z"
	copySQLStore := copyStore.(interface {
		ExecContext(context.Context, string, ...any) (sql.Result, error)
	})
	_, err = copySQLStore.ExecContext(ctx,
		`UPDATE links SET created_at=$1 WHERE from_issue_id=$2 AND to_issue_id=$3 AND type='blocks'`,
		historicalLinkDate, freshBlocker.ID, copyTask.ID)
	require.NoError(t, err)

	firstResult := adoptAndPush(copyStore, localProject.ID)

	// oldBlocker lost repeated adoption and kept its hub title.
	hubBlocker, err := hub.IssueByUID(ctx, oldBlocker.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, hubBlockerTitle, hubBlocker.Title)
	hubPeer, err := hub.IssueByUID(ctx, oldPeer.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	hubNewBlocked, err := hub.IssueByUID(ctx, newBlocked.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	hubNewRelated, err := hub.IssueByUID(ctx, newRelated.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	hubEditedTask, err := hub.IssueByUID(ctx, oldTask.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, editedTitle, hubEditedTask.Title)
	hubLinkOnly, err := hub.IssueByUID(ctx, oldLinkOnly.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	hubFreshBlocker, err := hub.IssueByUID(ctx, freshBlocker.UID, db.IncludeDeletedNo)
	require.NoError(t, err)

	_, err = hub.LinkByEndpoints(ctx, hubBlocker.ID, hubNewBlocked.ID, "blocks")
	require.NoError(t, err, "new task --blocked-by unchanged old task must survive")
	_, err = hub.LinkByEndpoints(ctx, hubBlocker.ID, hubEditedTask.ID, "blocks")
	require.NoError(t, err, "winning old task --blocked-by unchanged old task must survive")
	_, err = hub.LinkByEndpoints(ctx, hubBlocker.ID, hubLinkOnly.ID, "blocks")
	require.NoError(t, err, "link-only edited old task --blocked-by unchanged old task must survive")
	relFrom, relTo := min(hubBlocker.ID, hubNewRelated.ID), max(hubBlocker.ID, hubNewRelated.ID)
	_, err = hub.LinkByEndpoints(ctx, relFrom, relTo, "related")
	require.NoError(t, err, "new task --related unchanged old task must survive")
	relFrom, relTo = min(hubPeer.ID, hubEditedTask.ID), max(hubPeer.ID, hubEditedTask.ID)
	_, err = hub.LinkByEndpoints(ctx, relFrom, relTo, "related")
	require.NoError(t, err, "winning old task --related unchanged old task must survive")

	freshLink, err := hub.LinkByEndpoints(ctx, hubFreshBlocker.ID, hubEditedTask.ID, "blocks")
	require.NoError(t, err, "fresh blocker -> winning old task link must exist")
	require.True(t, db.SameFederatedTimestamp(historicalLinkDate, freshLink.CreatedAt.UTC().Format(db.EventTimestampFormat)),
		"fresh blocker link must keep its original created_at %s, got %s", historicalLinkDate, freshLink.CreatedAt.UTC().Format(db.EventTimestampFormat))
	for _, event := range firstResult.Events {
		if event.Type != "issue.linked" {
			continue
		}
		var payload map[string]any
		require.NoError(t, json.Unmarshal([]byte(event.Payload), &payload))
		require.False(t, payload["from_uid"] == freshBlocker.UID && payload["to_uid"] == oldTask.UID,
			"fresh blocker -> winning task must not emit a redundant issue.linked event")
	}

	ready, err := hub.ReadyIssues(ctx, hubProject.ID, 20, db.ReadyIssuesFilter{})
	require.NoError(t, err)
	readyUIDs := make([]string, 0, len(ready))
	for _, item := range ready {
		readyUIDs = append(readyUIDs, item.UID)
	}
	require.NotContains(t, readyUIDs, newBlocked.UID)
	require.NotContains(t, readyUIDs, oldTask.UID)
	require.NotContains(t, readyUIDs, oldLinkOnly.UID)

	// A later winning copy carrying the same already-held incoming links must
	// win its content update without emitting duplicate issue.linked events.
	secondStore := backend.Open(t)
	t.Cleanup(func() { _ = secondStore.Close() })
	secondProject, err := secondStore.CreateProject(ctx, "spoke-project-2")
	require.NoError(t, err)
	secondBlocker, _, err := secondStore.CreateIssue(ctx, db.CreateIssueParams{ProjectID: secondProject.ID, UID: oldBlocker.UID, Title: "Old blocker", Author: "alice"})
	require.NoError(t, err)
	secondPeer, _, err := secondStore.CreateIssue(ctx, db.CreateIssueParams{ProjectID: secondProject.ID, UID: oldPeer.UID, Title: oldPeer.Title, Author: "alice"})
	require.NoError(t, err)
	secondTask, _, err := secondStore.CreateIssue(ctx, db.CreateIssueParams{ProjectID: secondProject.ID, UID: oldTask.UID, Title: "Edited twice", Author: "alice"})
	require.NoError(t, err)
	_, err = secondStore.EditIssueAtomic(ctx, db.EditIssueAtomicParams{
		IssueID:      secondTask.ID,
		Actor:        "alice",
		AddBlockedBy: []int64{secondBlocker.ID},
		AddRelated:   []int64{secondPeer.ID},
	})
	require.NoError(t, err)
	setUpdatedAt(secondStore, secondBlocker.ID, oldBlocker.UpdatedAt.Add(-time.Hour))
	setUpdatedAt(secondStore, secondPeer.ID, oldPeer.UpdatedAt)
	setUpdatedAt(secondStore, secondTask.ID, oldTask.UpdatedAt.Add(2*time.Hour))

	secondResult := adoptAndPush(secondStore, secondProject.ID)
	afterSecond, err := hub.IssueByUID(ctx, oldTask.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, "Edited twice", afterSecond.Title, "second copy must win before asserting no duplicate link events")
	for _, event := range secondResult.Events {
		require.NotEqual(t, "issue.linked", event.Type, "already-held incoming link must not emit a duplicate issue.linked event")
	}
	return nil
}

// Regression test: an offline move of X into Y's project after Alice created Y
// with `--blocks X` and later removed that link on the hub must be accepted
// without tripping unverified move snapshot link attribution.
func checkFederatedMoveOfflineUnlinkedCrossProjectBlocker(t *testing.T, hub db.Storage, backend dbtest.Backend) error {
	ctx := t.Context()
	sourceHub, err := hub.CreateProject(ctx, "source-hub")
	require.NoError(t, err)
	destHub, err := hub.CreateProject(ctx, "dest-hub")
	require.NoError(t, err)
	_, err = hub.EnableProjectFederation(ctx, sourceHub.ID, "alice")
	require.NoError(t, err)
	_, err = hub.EnableProjectFederation(ctx, destHub.ID, "alice")
	require.NoError(t, err)

	issueX, _, err := hub.CreateIssue(ctx, db.CreateIssueParams{ProjectID: sourceHub.ID, Title: "Issue X", Author: "alice"})
	require.NoError(t, err)
	issueY, _, err := hub.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: destHub.ID, Title: "Issue Y", Author: "alice",
		Links: []db.InitialLink{{Type: "blocks", ToNumber: issueX.ID}},
	})
	require.NoError(t, err)

	spoke := backend.Open(t)
	t.Cleanup(func() { _ = spoke.Close() })
	sourceSpoke, err := spoke.CreateProjectWithUID(ctx, "source-spoke", sourceHub.UID)
	require.NoError(t, err)
	destSpoke, err := spoke.CreateProjectWithUID(ctx, "dest-spoke", destHub.UID)
	require.NoError(t, err)
	for _, pair := range []struct {
		local, remote db.Project
	}{{sourceSpoke, sourceHub}, {destSpoke, destHub}} {
		_, err = spoke.UpsertFederationBinding(ctx, db.FederationBinding{
			ProjectID: pair.local.ID, Role: db.FederationRoleSpoke,
			HubURL: "https://hub.example", HubProjectID: pair.remote.ID, HubProjectUID: pair.remote.UID,
			Actor: "bob", PushEnabled: true, Enabled: true,
		})
		require.NoError(t, err)
		read, err := hub.ReadFederation(ctx, db.FederationReadParams{ProjectID: pair.remote.ID, Limit: 100, Features: db.SupportedEventFeatures})
		require.NoError(t, err)
		remoteEvents := make([]db.RemoteEvent, 0, len(read.Events))
		for _, ev := range read.Events {
			remoteEvents = append(remoteEvents, dbtest.PortableNativeEvent(ev))
		}
		_, err = spoke.InsertRemoteEvents(ctx, pair.local.ID, remoteEvents)
		require.NoError(t, err)
		require.NoError(t, spoke.MaterializeFederatedProject(ctx, pair.local.ID))
	}

	// Confirm the spoke materialized Alice's cross-project Y blocks X link
	// before Bob goes offline and moves X into Y's project.
	spokeX, err := spoke.IssueByUID(ctx, issueX.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	spokeY, err := spoke.IssueByUID(ctx, issueY.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	_, err = spoke.LinkByEndpoints(ctx, spokeY.ID, spokeX.ID, "blocks")
	require.NoError(t, err)

	// Bob enrolls on both hub projects.
	var sourceEnrollmentID, destEnrollmentID int64
	for _, remote := range []db.Project{sourceHub, destHub} {
		created, err := hub.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
			SpokeInstanceUID: spoke.InstanceUID(), ProjectID: &remote.ID,
			Actor: "bob", Capabilities: "pull,push",
		})
		require.NoError(t, err)
		if remote.ID == sourceHub.ID {
			sourceEnrollmentID = created.Enrollment.ID
		} else {
			destEnrollmentID = created.Enrollment.ID
		}
	}

	// Alice removes the cross-project blocker on the hub while Bob is offline.
	_, err = hub.EditIssueAtomic(ctx, db.EditIssueAtomicParams{
		IssueID:      issueY.ID,
		Actor:        "alice",
		RemoveBlocks: []int64{issueX.ID},
	})
	require.NoError(t, err)

	// Offline, Bob moves X into Y's project. X's move snapshot must not embed
	// Alice's stale incoming same-project link Y blocks X.
	moved, err := spoke.MoveIssueProject(ctx, db.MoveIssueProjectIn{
		IssueID:       spokeX.ID,
		FromProjectID: sourceSpoke.ID,
		ToProjectID:   destSpoke.ID,
		IfMatchRev:    spokeX.Revision,
		Actor:         "bob",
	})
	require.NoError(t, err)
	require.NotNil(t, moved.Event)

	_, err = hub.IngestFederationEvents(ctx, db.FederationIngestParams{
		EventFeatures:           db.SupportedEventFeatures,
		ProjectID:               destHub.ID,
		FederationEnrollmentID:  destEnrollmentID,
		MoveSourceEnrollmentIDs: map[string]int64{sourceHub.UID: sourceEnrollmentID},
		SpokeInstanceUID:        spoke.InstanceUID(),
		BoundActor:              "bob",
		Events: []db.FederationIngestEvent{{
			SourceEventID: moved.Event.ID,
			Event:         dbtest.PortableNativeEvent(*moved.Event),
		}},
	})
	require.NoError(t, err, "offline move into a project whose peer unlinked its blocker must be accepted")
	hubX, err := hub.IssueByUID(ctx, issueX.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, destHub.ID, hubX.ProjectID)
	return nil
}
