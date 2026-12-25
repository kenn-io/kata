// Package adoption checks close history across federation joins.
package adoption

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/uid"
)

// Push adopts a project and sends its baseline to a fresh hub.
type Push func(*testing.T, db.Storage, db.Project) (db.Storage, db.Project, int64, []db.Event)

// Push joins source's project to a new hub and uploads the adoption baseline.
func (h Helpers) Push(t *testing.T, source db.Storage, project db.Project) (db.Storage, db.Project, int64, []db.Event) {
	t.Helper()
	ctx := t.Context()
	hub := h.Open(t)
	t.Cleanup(func() { require.NoError(t, hub.Close()) })
	target, err := hub.CreateProject(ctx, "hub-project")
	require.NoError(t, err)
	_, err = hub.EnableProjectFederation(ctx, target.ID, "operator")
	require.NoError(t, err)
	enrollment, err := hub.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
		SpokeInstanceUID: source.InstanceUID(), ProjectID: &target.ID, Actor: "operator",
		Capabilities: "pull,push", AllowAdoptionSnapshotAuthors: true,
	})
	require.NoError(t, err)
	adopted, err := source.AdoptProjectIntoFederation(ctx, db.AdoptProjectIntoFederationParams{
		ProjectID: project.ID, HubURL: "https://daemon.example", HubProjectID: target.ID,
		HubProjectUID: target.UID, HubEventFeatures: db.SupportedEventFeatures, Actor: "operator",
	})
	require.NoError(t, err)
	events, err := source.PendingFederationPushEvents(ctx, project.ID, source.InstanceUID(), adopted.Binding.PushCursorEventID, 100)
	require.NoError(t, err)
	batch := make([]db.RemoteEvent, 0, len(events))
	for _, event := range events {
		batch = append(batch, h.PortableEvent(event))
	}
	result, err := h.PushBaseline(t, hub, target.ID, enrollment.Enrollment.ID, source.InstanceUID(), batch)
	require.NoError(t, err)
	require.Equal(t, len(events), result.Accepted)
	for _, event := range result.Events {
		require.NotEqual(t, "issue.closed", event.Type)
	}
	return hub, target, enrollment.Enrollment.ID, events
}

// OlderCopy enrolls a second spoke with older copies of the same issues.
type OlderCopy func(*testing.T, db.Storage, db.Project, []db.Event) (string, int64, []db.RemoteEvent)

// CloseRejoin checks that leaving before upload preserves close order on rejoin.
func CloseRejoin(t *testing.T, source db.Storage, push Push) error {
	ctx := t.Context()
	project, err := source.CreateProject(ctx, "spoke-project")
	require.NoError(t, err)
	var want []*db.Event
	var first db.Issue
	for _, title := range []string{"First", "Second"} {
		issue, _, err := source.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: title, Author: "operator"})
		require.NoError(t, err)
		if title == "First" {
			first = issue
		}
		_, ev, _, err := source.CloseIssue(ctx, issue.ID, "done", "alice", title, []db.Evidence{{Type: "commit", SHA: "abc1234"}})
		require.NoError(t, err)
		want = append(want, ev)
	}
	_, _, _, err = source.ReopenIssue(ctx, first.ID, "alice")
	require.NoError(t, err)
	_, ev, _, err := source.CloseIssue(ctx, first.ID, "done", "alice", "Fixed again", []db.Evidence{{Type: "test", Command: "make test"}})
	require.NoError(t, err)
	want = append(want, ev)

	// The earlier close shared a millisecond with another edit, but the
	// later close was the first edit in the next millisecond.
	q := source.(interface {
		ExecContext(context.Context, string, ...any) (sql.Result, error)
	})
	_, err = q.ExecContext(ctx, `UPDATE events SET hlc_physical_ms=1700000000100, hlc_counter=1 WHERE uid=$1`, want[0].UID)
	require.NoError(t, err)
	_, err = q.ExecContext(ctx, `UPDATE events SET hlc_physical_ms=1700000000101, hlc_counter=0 WHERE uid=$1`, ev.UID)
	require.NoError(t, err)

	_, err = source.AdoptProjectIntoFederation(ctx, db.AdoptProjectIntoFederationParams{ProjectID: project.ID, HubURL: "https://first.example", HubProjectID: 42, HubProjectUID: "01HZZZZZZZZZZZZZZZZZZZZZ01", HubEventFeatures: db.SupportedEventFeatures, Actor: "operator"})
	require.NoError(t, err)
	_, err = source.LeaveFederationReplica(ctx, project.ID)
	require.NoError(t, err)
	hub, _, _, _ := push(t, source, project)
	for _, store := range []db.Storage{hub, source} {
		issue, err := store.IssueByUID(ctx, first.UID, db.IncludeDeletedNo)
		require.NoError(t, err)
		messages, err := store.EffectiveCloseMessages(ctx, issue.ProjectID, []string{first.UID})
		require.NoError(t, err)
		assert.Equal(t, "Fixed again", messages[first.UID])
		rows, err := store.EventsAfter(ctx, db.EventsAfterParams{Types: []string{"issue.closed"}, Limit: 100})
		require.NoError(t, err)
		require.Len(t, rows, len(want))
		for i, row := range rows {
			require.Equal(t, want[i].UID, row.UID)
			require.Equal(t, want[i].IssueUID, row.IssueUID)
			require.Equal(t, want[i].Actor, row.Actor)
			require.True(t, want[i].CreatedAt.Equal(row.CreatedAt))
			require.JSONEq(t, want[i].Payload, row.Payload)
		}
	}
	return nil
}

// Closes checks moved issues, baseline retries, and downstream replay.
func Closes(t *testing.T, source db.Storage, open func(*testing.T) db.Storage, push Push, olderCopy OlderCopy) error {
	ctx := t.Context()
	project, err := source.CreateProject(ctx, "spoke-project")
	require.NoError(t, err)
	want := map[string]*db.Event{}
	var reopened db.Issue
	var adoptLast db.Project
	for _, title := range []string{"Reopened", "Completed"} {
		former, err := source.CreateProject(ctx, "former-"+title)
		require.NoError(t, err)
		issue, _, err := source.CreateIssue(ctx, db.CreateIssueParams{ProjectID: former.ID, Title: title, Author: "operator"})
		require.NoError(t, err)
		closeIssue := func() {
			_, ev, _, err := source.CloseIssue(ctx, issue.ID, "done", "alice", "Cleared stale cookie", []db.Evidence{{Type: "commit", SHA: "abc1234"}, {Type: "test", Command: "make test"}})
			require.NoError(t, err)
			want[ev.UID] = ev
		}
		closeIssue()
		_, _, _, err = source.ReopenIssue(ctx, issue.ID, "alice")
		require.NoError(t, err)
		if title == "Completed" {
			closeIssue()
		} else {
			reopened = issue
			adoptLast = former
		}
		current, err := source.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
		require.NoError(t, err)
		_, err = source.MoveIssueProject(ctx, db.MoveIssueProjectIn{IssueID: issue.ID, FromProjectID: former.ID, ToProjectID: project.ID, IfMatchRev: current.Revision, Actor: "operator"})
		require.NoError(t, err)
		if title == "Completed" {
			_, err = source.AdoptProjectIntoFederation(ctx, db.AdoptProjectIntoFederationParams{ProjectID: former.ID, HubURL: "https://daemon.example", HubProjectID: 42, HubProjectUID: "01HZZZZZZZZZZZZZZZZZZZZZ01", Actor: "operator"})
			require.NoError(t, err)
		}
	}
	_, err = source.AdoptProjectIntoFederation(ctx, db.AdoptProjectIntoFederationParams{ProjectID: project.ID, HubURL: "https://daemon.example", HubProjectID: 43, HubProjectUID: "01HZZZZZZZZZZZZZZZZZZZZZ02", Actor: "operator"})
	require.ErrorIs(t, err, db.ErrUnsupportedEventFeatures)
	hub, target, _, snapshots := push(t, source, project)
	require.Len(t, snapshots, 5)
	check := func(store db.Storage, id int64) []db.RemoteEvent {
		t.Helper()
		rows, err := store.EventsAfter(ctx, db.EventsAfterParams{Types: []string{"issue.closed"}, Limit: 100})
		require.NoError(t, err)
		require.Len(t, rows, len(want))
		var batch []db.RemoteEvent
		for _, row := range rows {
			original := want[row.UID]
			require.NotNil(t, original)
			require.Equal(t, original.Actor, row.Actor)
			require.Equal(t, original.IssueUID, row.IssueUID)
			require.True(t, original.CreatedAt.Equal(row.CreatedAt))
			_, _, err := db.ValidateRemoteEventContentHash(db.RemoteEventFromStored(row))
			require.NoError(t, err)
			require.JSONEq(t, original.Payload, row.Payload)
			batch = append(batch, db.RemoteEventFromStored(row))
		}
		hits, err := store.SearchFTS(ctx, db.SearchFTSParams{ProjectID: id, Query: "cookie"})
		require.NoError(t, err)
		require.Len(t, hits, 2)
		issue, err := store.IssueByUID(ctx, reopened.UID, db.IncludeDeletedNo)
		require.NoError(t, err)
		require.Equal(t, "open", issue.Status)
		return batch
	}
	_, err = source.InsertRemoteEvents(ctx, project.ID, check(hub, target.ID))
	require.NoError(t, err)
	_, err = source.AdoptProjectIntoFederation(ctx, db.AdoptProjectIntoFederationParams{ProjectID: adoptLast.ID, HubURL: "https://daemon.example", HubProjectID: 44, HubProjectUID: adoptLast.UID, Actor: "operator"})
	require.NoError(t, err)
	check(source, project.ID)

	// A second home has an older issue and one more close. Its final chunk
	// contains only history, and can be retried after the grant is consumed.
	origin, enrollment, older := olderCopy(t, hub, target, snapshots)
	var item db.RemoteEvent
	for _, event := range snapshots {
		if event.Type == "issue.close_history" && *event.IssueUID == reopened.UID {
			item = db.RemoteEventFromStored(event)
		}
	}
	require.NotEmpty(t, item.EventUID)
	item.OriginInstanceUID = origin
	require.NotEmpty(t, older)
	item.HLCPhysicalMS = older[0].HLCPhysicalMS
	item.EventUID, err = uid.New()
	require.NoError(t, err)
	extra, err := uid.New()
	require.NoError(t, err)
	fields := db.PayloadMap(item.Payload)
	setCloseUID := func(event *db.RemoteEvent, id string) {
		fields["close_uid"], err = json.Marshal(id)
		require.NoError(t, err)
		event.Payload, err = json.Marshal(fields)
		require.NoError(t, err)
		event.ContentHash, err = db.RemoteEventContentHash(*event)
		require.NoError(t, err)
	}
	setCloseUID(&item, extra)
	params := db.FederationIngestParams{EventFeatures: db.SupportedEventFeatures, ProjectID: target.ID, FederationEnrollmentID: enrollment, SpokeInstanceUID: origin, BoundActor: "operator", AllowSnapshotAuthorPreservation: true, AdoptionBaseline: db.FederationAdoptionBaselineOpen, AdoptionBaselineEndSourceEventID: int64(len(older) + 1)}
	for i, event := range older {
		params.Events = append(params.Events, db.FederationIngestEvent{SourceEventID: int64(i + 1), Event: event})
	}
	_, err = hub.IngestFederationEvents(ctx, params)
	require.NoError(t, err)
	params.AdoptionBaseline = db.FederationAdoptionBaselineComplete
	params.Events = []db.FederationIngestEvent{{SourceEventID: params.AdoptionBaselineEndSourceEventID, Event: item}}
	for _, count := range []int{1, 0} {
		result, err := hub.IngestFederationEvents(ctx, params)
		require.NoError(t, err)
		require.Equal(t, count, result.Accepted)
		require.Empty(t, result.Events)
	}
	fresh, err := uid.New()
	require.NoError(t, err)
	setCloseUID(&params.Events[0].Event, fresh)
	_, err = hub.IngestFederationEvents(ctx, params)
	require.ErrorIs(t, err, db.ErrFederationIngestValidation)
	require.ErrorContains(t, err, "retry contains fresh event")
	records, err := hub.EventsByUIDs(ctx, target.ID, []string{extra})
	require.NoError(t, err)
	require.Len(t, records, 1)
	require.Equal(t, "issue.closed", records[0].Type)
	third := open(t)
	t.Cleanup(func() { require.NoError(t, third.Close()) })
	replica, err := third.CreateProjectWithUID(ctx, target.Name, target.UID)
	require.NoError(t, err)
	_, err = third.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: replica.ID, Role: db.FederationRoleSpoke, HubURL: "https://daemon.example", HubProjectID: target.ID, HubProjectUID: target.UID, ReplayHorizonEventID: 1, Enabled: true})
	require.NoError(t, err)
	feed, err := hub.EventsAfter(ctx, db.EventsAfterParams{ProjectID: target.ID, Types: []string{"issue.snapshot", "issue.closed"}, Limit: 100})
	require.NoError(t, err)
	var downloaded []db.RemoteEvent
	for _, event := range feed {
		downloaded = append(downloaded, db.RemoteEventFromStored(event))
	}
	_, err = third.InsertRemoteEvents(ctx, replica.ID, downloaded)
	require.NoError(t, err)
	require.NoError(t, third.MaterializeFederatedProject(ctx, replica.ID))
	for _, store := range []db.Storage{hub, third} {
		current, err := store.IssueByUID(ctx, reopened.UID, db.IncludeDeletedNo)
		require.NoError(t, err)

		require.Equal(t, "open", current.Status)
	}
	return nil
}

// MovedClose checks that a task closed after a move keeps its closing message,
// and that one reopened before a move, including by a restatement, has none
// after its old project joins.
func MovedClose(t *testing.T, source db.Storage, h Helpers) error {
	t.Helper()
	ctx := t.Context()
	former, err := source.CreateProject(ctx, "former")
	require.NoError(t, err)
	project, err := source.CreateProject(ctx, "current")
	require.NoError(t, err)
	evidence := []db.Evidence{{Type: "commit", SHA: "abc1234"}}
	stale, _, err := source.CreateIssue(ctx, db.CreateIssueParams{ProjectID: former.ID, Title: "Reopened", Author: "operator"})
	require.NoError(t, err)
	_, _, _, err = source.CloseIssue(ctx, stale.ID, "done", "operator", "Stale fix", evidence)
	require.NoError(t, err)
	_, _, _, err = source.ReopenIssue(ctx, stale.ID, "operator")
	require.NoError(t, err)
	retitled, _, _, err := source.EditIssue(ctx, db.EditIssueParams{IssueID: stale.ID, Title: new("Retitled"), Actor: "operator"})
	require.NoError(t, err)
	_, err = source.MoveIssueProject(ctx, db.MoveIssueProjectIn{IssueID: stale.ID, FromProjectID: former.ID, ToProjectID: project.ID, IfMatchRev: retitled.Revision, Actor: "operator"})
	require.NoError(t, err)
	imported := reopenedByImport(t, source, former, project)
	issue, _, err := source.CreateIssue(ctx, db.CreateIssueParams{ProjectID: former.ID, Title: "Moved", Author: "operator"})
	require.NoError(t, err)
	_, err = source.MoveIssueProject(ctx, db.MoveIssueProjectIn{IssueID: issue.ID, FromProjectID: former.ID, ToProjectID: project.ID, IfMatchRev: issue.Revision, Actor: "operator"})
	require.NoError(t, err)
	_, _, _, err = source.CloseIssue(ctx, issue.ID, "done", "operator", "Fixed after move", []db.Evidence{{Type: "commit", SHA: "abc1234"}})
	require.NoError(t, err)
	_, err = source.AdoptProjectIntoFederation(ctx, db.AdoptProjectIntoFederationParams{ProjectID: former.ID, HubURL: "https://daemon.example", HubProjectID: 42, HubProjectUID: "01HZZZZZZZZZZZZZZZZZZZZZ01", Actor: "operator"})
	require.NoError(t, err)
	rows, err := source.EventsAfter(ctx, db.EventsAfterParams{Types: []string{"issue.reopened"}, Limit: 100})
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, &stale.UID, rows[0].IssueUID)
	updates, err := source.EventsAfter(ctx, db.EventsAfterParams{Types: []string{"issue.updated"}, Limit: 100})
	require.NoError(t, err)
	require.Len(t, updates, 1, "only the update that reopened a task is kept")
	require.Equal(t, &imported, updates[0].IssueUID)
	_, _, err = db.ValidateRemoteEventContentHash(db.RemoteEventFromStored(rows[0]))
	require.NoError(t, err)
	messages, err := source.EffectiveCloseMessages(ctx, project.ID, []string{stale.UID})
	require.NoError(t, err)
	require.Empty(t, messages[stale.UID])
	messages, err = source.EffectiveCloseMessages(ctx, project.ID, []string{imported})
	require.NoError(t, err)
	require.Empty(t, messages[imported])
	restatedFrom, restated := restatedMove(t, source, h, project)
	_, err = source.AdoptProjectIntoFederation(ctx, db.AdoptProjectIntoFederationParams{ProjectID: restatedFrom.ID, HubURL: "https://daemon.example", HubProjectID: 43, HubProjectUID: "01HZZZZZZZZZZZZZZZZZZZZZ02", Actor: "operator"})
	require.NoError(t, err)
	messages, err = source.EffectiveCloseMessages(ctx, project.ID, []string{restated})
	require.NoError(t, err)
	require.Empty(t, messages[restated])
	restatements, err := source.EventsAfter(ctx, db.EventsAfterParams{Types: []string{db.RepeatedImportEventType}, Limit: 100})
	require.NoError(t, err)
	require.Len(t, restatements, 1)
	_, _, err = db.ValidateRemoteEventContentHash(db.RemoteEventFromStored(restatements[0]))
	require.NoError(t, err)
	rejoined := rejoinedMove(t, source, project)
	h.Push(t, source, project)
	messages, err = source.EffectiveCloseMessages(ctx, project.ID, []string{issue.UID, rejoined})
	require.NoError(t, err)
	require.Equal(t, "Fixed after move", messages[issue.UID])
	require.Equal(t, "Fixed before join", messages[rejoined])
	return nil
}

// rejoinedMove closes a task, joins and leaves its project, moves the task to
// destination, and joins the old project again.
func rejoinedMove(t *testing.T, source db.Storage, destination db.Project) string {
	t.Helper()
	ctx := t.Context()
	former, err := source.CreateProject(ctx, "rejoined")
	require.NoError(t, err)
	issue, _, err := source.CreateIssue(ctx, db.CreateIssueParams{ProjectID: former.ID, Title: "Closed before join", Author: "operator"})
	require.NoError(t, err)
	_, _, _, err = source.CloseIssue(ctx, issue.ID, "done", "operator", "Fixed before join", []db.Evidence{{Type: "commit", SHA: "abc1234"}})
	require.NoError(t, err)
	join := db.AdoptProjectIntoFederationParams{ProjectID: former.ID, HubURL: "https://daemon.example", HubProjectID: 44, HubProjectUID: "01HZZZZZZZZZZZZZZZZZZZZZ03", HubEventFeatures: db.SupportedEventFeatures, Actor: "operator"}
	_, err = source.AdoptProjectIntoFederation(ctx, join)
	require.NoError(t, err)
	_, err = source.LeaveFederationReplica(ctx, former.ID)
	require.NoError(t, err)
	current, err := source.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	_, err = source.MoveIssueProject(ctx, db.MoveIssueProjectIn{IssueID: issue.ID, FromProjectID: former.ID, ToProjectID: destination.ID, IfMatchRev: current.Revision, Actor: "operator"})
	require.NoError(t, err)
	messages, err := source.EffectiveCloseMessages(ctx, destination.ID, []string{issue.UID})
	require.NoError(t, err)
	require.Equal(t, "Fixed before join", messages[issue.UID], "before rejoin")
	_, err = source.AdoptProjectIntoFederation(ctx, join)
	require.NoError(t, err)
	messages, err = source.EffectiveCloseMessages(ctx, destination.ID, []string{issue.UID})
	require.NoError(t, err)
	require.Equal(t, "Fixed before join", messages[issue.UID], "after rejoin")
	return issue.UID
}

// restatedMove gives source a task that a hub closed and then reopened from a
// newer copy, moves it to destination, and returns the project it left.
func restatedMove(t *testing.T, source db.Storage, h Helpers, destination db.Project) (db.Project, string) {
	t.Helper()
	ctx := t.Context()
	hub, other := h.Open(t), h.Open(t)
	t.Cleanup(func() {
		require.NoError(t, hub.Close())
		require.NoError(t, other.Close())
	})
	target, err := hub.CreateProject(ctx, "old-hub")
	require.NoError(t, err)
	_, err = hub.EnableProjectFederation(ctx, target.ID, "operator")
	require.NoError(t, err)
	issue, _, err := hub.CreateIssue(ctx, db.CreateIssueParams{ProjectID: target.ID, Title: "Restated", Author: "operator"})
	require.NoError(t, err)
	former := joinReplica(t, hub, target, source, h.PortableEvent)
	copied := joinReplica(t, hub, target, other, h.PortableEvent)
	_, _, _, err = hub.CloseIssue(ctx, issue.ID, "done", "operator", "Closed too early", []db.Evidence{{Type: "commit", SHA: "abc1234"}})
	require.NoError(t, err)

	// The other computer's copy is still open and was edited after the close.
	_, err = other.LeaveFederationReplica(ctx, copied.ID)
	require.NoError(t, err)
	stale, err := other.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	time.Sleep(2 * time.Millisecond)
	_, _, _, err = other.EditIssue(ctx, db.EditIssueParams{IssueID: stale.ID, Title: new("Still broken"), Actor: "operator"})
	require.NoError(t, err)
	enrollment, err := hub.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{SpokeInstanceUID: other.InstanceUID(), ProjectID: &target.ID, Actor: "operator", Capabilities: "pull,push", AllowAdoptionSnapshotAuthors: true})
	require.NoError(t, err)
	adopted, err := other.AdoptProjectIntoFederation(ctx, db.AdoptProjectIntoFederationParams{ProjectID: copied.ID, HubURL: "https://daemon.example", HubProjectID: target.ID, HubProjectUID: target.UID, HubEventFeatures: db.SupportedEventFeatures, ReplayHorizonEventID: 1, Actor: "operator"})
	require.NoError(t, err)
	events, err := other.PendingFederationPushEvents(ctx, copied.ID, other.InstanceUID(), adopted.Binding.PushCursorEventID, 100)
	require.NoError(t, err)
	batch := make([]db.RemoteEvent, 0, len(events))
	for _, event := range events {
		batch = append(batch, h.PortableEvent(event))
	}
	_, err = h.PushBaseline(t, hub, target.ID, enrollment.Enrollment.ID, other.InstanceUID(), batch)
	require.NoError(t, err)

	downloadFeed(t, hub, target.ID, source, former.ID, h.PortableEvent)
	_, err = source.LeaveFederationReplica(ctx, former.ID)
	require.NoError(t, err)
	current, err := source.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, "open", current.Status)
	_, err = source.MoveIssueProject(ctx, db.MoveIssueProjectIn{IssueID: current.ID, FromProjectID: former.ID, ToProjectID: destination.ID, IfMatchRev: current.Revision, Actor: "operator"})
	require.NoError(t, err)
	return former, issue.UID
}

// SyncedClose checks that leaving and rejoining after a synced close keeps syncing.
func SyncedClose(t *testing.T, source db.Storage, push Push, portable func(db.Event) db.RemoteEvent) error {
	ctx := t.Context()
	project, err := source.CreateProject(ctx, "spoke-project")
	require.NoError(t, err)
	issue, _, err := source.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Synced", Author: "operator"})
	require.NoError(t, err)
	hub, target, enrollment, _ := push(t, source, project)
	_, closeEvent, _, err := source.CloseIssue(ctx, issue.ID, "done", "operator", "Fixed", []db.Evidence{{Type: "commit", SHA: "abc1234"}})
	require.NoError(t, err)
	_, err = hub.IngestFederationEvents(ctx, db.FederationIngestParams{
		ProjectID: target.ID, FederationEnrollmentID: enrollment, SpokeInstanceUID: source.InstanceUID(), BoundActor: "operator",
		Events: []db.FederationIngestEvent{{SourceEventID: closeEvent.ID, Event: portable(*closeEvent)}},
	})
	require.NoError(t, err)
	_, err = source.LeaveFederationReplica(ctx, project.ID)
	require.NoError(t, err)
	_, err = source.AdoptProjectIntoFederation(ctx, db.AdoptProjectIntoFederationParams{
		ProjectID: project.ID, HubURL: "https://daemon.example", HubProjectID: target.ID,
		HubProjectUID: target.UID, HubEventFeatures: db.SupportedEventFeatures, Actor: "operator",
	})
	require.NoError(t, err)
	later, _, err := hub.CreateIssue(ctx, db.CreateIssueParams{ProjectID: target.ID, Title: "After rejoin", Author: "operator"})
	require.NoError(t, err)
	feed, err := hub.EventsAfter(ctx, db.EventsAfterParams{ProjectID: target.ID, Types: []string{"issue.snapshot", "issue.closed", "issue.created"}, Limit: 100})
	require.NoError(t, err)
	var batch []db.RemoteEvent
	for _, event := range feed {
		remote := portable(event)
		// Sync checks this computer's own events before it inserts the rest.
		if remote.OriginInstanceUID == source.InstanceUID() {
			found, err := source.ReconcileLocalFederationEcho(ctx, project.ID, remote)
			require.NoError(t, err)
			if event.UID == closeEvent.UID {
				require.True(t, found)
			}
			if found {
				continue
			}
		}
		batch = append(batch, remote)
	}
	_, err = source.InsertRemoteEvents(ctx, project.ID, batch)
	require.NoError(t, err)
	stored, err := source.EventsByUIDs(ctx, project.ID, []string{closeEvent.UID})
	require.NoError(t, err)
	require.Len(t, stored, 1)
	require.Equal(t, closeEvent.HLCPhysicalMS, stored[0].HLCPhysicalMS)
	require.NoError(t, source.MaterializeFederatedProject(ctx, project.ID))
	got, err := source.IssueByUID(ctx, later.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, later.Title, got.Title)
	return nil
}

// HistoryPayload returns the payload of a closing record sent while joining.
func HistoryPayload(t *testing.T, author string, at int64, closed string) jsontext.Value {
	t.Helper()
	closeUID, err := uid.New()
	require.NoError(t, err)
	history := db.AdoptionClose{UID: closeUID, Author: author, CreatedAt: time.UnixMilli(at).UTC(), PhysicalMS: at, Payload: db.PayloadMap(jsontext.Value(closed))}
	payload, err := history.HistoryPayload()
	require.NoError(t, err)
	return jsontext.Value(payload)
}

// Rejoin checks status and the closing message on the hub, the rejoining
// laptop, and a teammate's laptop after a leave, local changes, and a rejoin.
func Rejoin(t *testing.T, laptop db.Storage, open func(*testing.T) db.Storage, portable func(db.Event) db.RemoteEvent, reopened bool) {
	t.Helper()
	ctx := t.Context()
	store := func() db.Storage {
		s := open(t)
		t.Cleanup(func() { require.NoError(t, s.Close()) })
		return s
	}
	hub, teammate := store(), store()
	target, err := hub.CreateProject(ctx, "hub-project")
	require.NoError(t, err)
	_, err = hub.EnableProjectFederation(ctx, target.ID, "operator")
	require.NoError(t, err)
	issue, _, err := hub.CreateIssue(ctx, db.CreateIssueParams{ProjectID: target.ID, Title: "Shared", Author: "operator"})
	require.NoError(t, err)
	evidence := []db.Evidence{{Type: "commit", SHA: "abc1234"}}
	if !reopened {
		_, _, _, err = hub.CloseIssue(ctx, issue.ID, "done", "operator", "Older", evidence)
		require.NoError(t, err)
	}
	ids := map[db.Storage]int64{hub: target.ID}
	for _, s := range []db.Storage{laptop, teammate} {
		ids[s] = joinReplica(t, hub, target, s, portable).ID
	}
	project := ids[laptop]
	_, err = laptop.LeaveFederationReplica(ctx, project)
	require.NoError(t, err)
	local, err := laptop.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	if reopened {
		_, _, _, err = laptop.CloseIssue(ctx, local.ID, "done", "operator", "Too early", evidence)
		require.NoError(t, err)
		_, _, _, err = laptop.ReopenIssue(ctx, local.ID, "operator")
		require.NoError(t, err)
		title := "Newer on the hub"
		_, _, _, err = hub.EditIssue(ctx, db.EditIssueParams{IssueID: issue.ID, Title: &title, Actor: "operator"})
		require.NoError(t, err)
	} else {
		_, _, _, err = laptop.ReopenIssue(ctx, local.ID, "operator")
		require.NoError(t, err)
		_, _, _, err = laptop.CloseIssue(ctx, local.ID, "done", "operator", "Newer", evidence)
		require.NoError(t, err)
	}
	enrollment, err := hub.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{SpokeInstanceUID: laptop.InstanceUID(), ProjectID: &target.ID, Actor: "operator", Capabilities: "pull,push", AllowAdoptionSnapshotAuthors: true})
	require.NoError(t, err)
	adopted, err := laptop.AdoptProjectIntoFederation(ctx, db.AdoptProjectIntoFederationParams{ProjectID: project, HubURL: "https://daemon.example", HubProjectID: target.ID, HubProjectUID: target.UID, HubEventFeatures: db.SupportedEventFeatures, ReplayHorizonEventID: 1, Actor: "operator"})
	require.NoError(t, err)
	events, err := laptop.PendingFederationPushEvents(ctx, project, laptop.InstanceUID(), adopted.Binding.PushCursorEventID, 100)
	require.NoError(t, err)
	end := events[len(events)-1].ID
	var upload []db.FederationIngestEvent
	for _, event := range events {
		upload = append(upload, db.FederationIngestEvent{SourceEventID: event.ID, Event: portable(event)})
	}
	result, err := hub.IngestFederationEvents(ctx, db.FederationIngestParams{EventFeatures: db.SupportedEventFeatures, ProjectID: target.ID, FederationEnrollmentID: enrollment.Enrollment.ID, SpokeInstanceUID: laptop.InstanceUID(), BoundActor: "operator", AllowSnapshotAuthorPreservation: true, AdoptionBaseline: db.FederationAdoptionBaselineComplete, AdoptionBaselineEndSourceEventID: end, Events: upload})
	require.NoError(t, err)
	downloadFeed(t, hub, target.ID, laptop, project, portable)
	require.NoError(t, laptop.AcknowledgeFederationPush(ctx, project, end, result.SupersededEventUIDs))
	downloadFeed(t, hub, target.ID, teammate, ids[teammate], portable)
	require.NoError(t, laptop.MaterializeFederatedProject(ctx, project))
	require.NoError(t, hub.MaterializeFederatedProject(ctx, target.ID))
	status, message := "closed", "Newer"
	if reopened {
		status, message = "open", ""
	}
	for name, s := range map[string]db.Storage{"hub": hub, "laptop": laptop, "teammate": teammate} {
		got, err := s.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
		require.NoError(t, err)
		assert.Equal(t, status, got.Status, name)
		messages, err := s.EffectiveCloseMessages(ctx, ids[s], []string{issue.UID})
		require.NoError(t, err)
		assert.Equal(t, message, messages[issue.UID], name)
	}
}

// joinReplica gives s a replica of the hub project and downloads it.
func joinReplica(t *testing.T, hub db.Storage, target db.Project, s db.Storage, portable func(db.Event) db.RemoteEvent) db.Project {
	t.Helper()
	ctx := t.Context()
	replica, err := s.CreateProjectWithUID(ctx, target.Name, target.UID)
	require.NoError(t, err)
	_, err = s.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: replica.ID, Role: db.FederationRoleSpoke, HubURL: "https://daemon.example", HubProjectID: target.ID, HubProjectUID: target.UID, ReplayHorizonEventID: 1, Enabled: true})
	require.NoError(t, err)
	downloadFeed(t, hub, target.ID, s, replica.ID, portable)
	return replica
}

// downloadFeed applies a hub project's events to s's replica of it.
func downloadFeed(t *testing.T, hub db.Storage, hubProjectID int64, s db.Storage, id int64, portable func(db.Event) db.RemoteEvent) {
	t.Helper()
	ctx := t.Context()
	feed, err := hub.EventsAfter(ctx, db.EventsAfterParams{ProjectID: hubProjectID, Limit: 1000})
	require.NoError(t, err)
	var batch []db.RemoteEvent
	for _, event := range feed {
		batch = append(batch, portable(event))
	}
	_, err = s.InsertRemoteEvents(ctx, id, batch)
	require.NoError(t, err)
	require.NoError(t, s.MaterializeFederatedProject(ctx, id))
}

// reopenedByImport moves a task whose close a later import reversed.
func reopenedByImport(t *testing.T, store db.Storage, from, to db.Project) string {
	t.Helper()
	ctx := t.Context()
	now := time.Now().UTC()
	batch := db.ImportBatchParams{ProjectID: from.ID, Source: "example", Actor: "operator", Items: []db.ImportItem{{ExternalID: "1", Title: "Reimported", Author: "operator", Status: "open", CreatedAt: now, UpdatedAt: now}}}
	result, _, err := store.ImportBatch(ctx, batch)
	require.NoError(t, err)
	issue, err := store.IssueByShortID(ctx, from.ID, result.Items[0].IssueShortID, db.IncludeDeletedNo)
	require.NoError(t, err)
	_, _, _, err = store.CloseIssue(ctx, issue.ID, "done", "operator", "Undone by import", []db.Evidence{{Type: "commit", SHA: "abc1234"}})
	require.NoError(t, err)
	batch.Items[0].UpdatedAt = now.Add(time.Hour)
	_, _, err = store.ImportBatch(ctx, batch)
	require.NoError(t, err)
	issue, err = store.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, "open", issue.Status)
	_, err = store.MoveIssueProject(ctx, db.MoveIssueProjectIn{IssueID: issue.ID, FromProjectID: from.ID, ToProjectID: to.ID, IfMatchRev: issue.Revision, Actor: "operator"})
	require.NoError(t, err)
	return issue.UID
}
