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
			if store == source {
				require.Equal(t, original.HLCPhysicalMS, row.HLCPhysicalMS)
				require.Equal(t, original.HLCCounter, row.HLCCounter)
			} else {
				require.Equal(t, original.HLCPhysicalMS/1000, row.HLCPhysicalMS)
				require.Equal(t, (original.HLCPhysicalMS%1000)<<32+original.HLCCounter, row.HLCCounter)
			}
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

// MovedClose checks that a task closed after a move keeps its closing message.
func MovedClose(t *testing.T, source db.Storage, push Push) error {
	ctx := t.Context()
	former, err := source.CreateProject(ctx, "former")
	require.NoError(t, err)
	project, err := source.CreateProject(ctx, "current")
	require.NoError(t, err)
	issue, _, err := source.CreateIssue(ctx, db.CreateIssueParams{ProjectID: former.ID, Title: "Moved", Author: "operator"})
	require.NoError(t, err)
	_, err = source.MoveIssueProject(ctx, db.MoveIssueProjectIn{IssueID: issue.ID, FromProjectID: former.ID, ToProjectID: project.ID, IfMatchRev: issue.Revision, Actor: "operator"})
	require.NoError(t, err)
	_, _, _, err = source.CloseIssue(ctx, issue.ID, "done", "operator", "Fixed after move", []db.Evidence{{Type: "commit", SHA: "abc1234"}})
	require.NoError(t, err)
	push(t, source, project)
	messages, err := source.EffectiveCloseMessages(ctx, project.ID, []string{issue.UID})
	require.NoError(t, err)
	require.Equal(t, "Fixed after move", messages[issue.UID])
	return nil
}

// SyncedClose checks that leaving and rejoining after a synced close keeps syncing.
func SyncedClose(t *testing.T, source db.Storage, open func(*testing.T) db.Storage, push Push, portable func(db.Event) db.RemoteEvent) error {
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
		batch = append(batch, portable(event))
	}
	_, err = source.InsertRemoteEvents(ctx, project.ID, batch)
	require.NoError(t, err)
	require.NoError(t, source.MaterializeFederatedProject(ctx, project.ID))
	got, err := source.IssueByUID(ctx, later.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, later.Title, got.Title)
	return rejoinWithNewClose(t, open, hub, target, batch, issue.UID)
}

// A second laptop can adopt its copy because it hasn't pushed to this hub before.
func rejoinWithNewClose(t *testing.T, open func(*testing.T) db.Storage, hub db.Storage, target db.Project, batch []db.RemoteEvent, issueUID string) error {
	t.Helper()
	ctx := t.Context()
	source := open(t)
	t.Cleanup(func() { require.NoError(t, source.Close()) })
	project, err := source.CreateProjectWithUID(ctx, target.Name, target.UID)
	require.NoError(t, err)
	_, err = source.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: "https://daemon.example", HubProjectID: target.ID, HubProjectUID: target.UID, ReplayHorizonEventID: 1, Enabled: true})
	require.NoError(t, err)
	_, err = source.InsertRemoteEvents(ctx, project.ID, batch)
	require.NoError(t, err)
	require.NoError(t, source.MaterializeFederatedProject(ctx, project.ID))
	_, err = source.LeaveFederationReplica(ctx, project.ID)
	require.NoError(t, err)
	issue, err := source.IssueByUID(ctx, issueUID, db.IncludeDeletedNo)
	require.NoError(t, err)
	_, _, _, err = source.ReopenIssue(ctx, issue.ID, "operator")
	require.NoError(t, err)
	_, _, _, err = source.CloseIssue(ctx, issue.ID, "done", "operator", "Newer evidence", []db.Evidence{{Type: "test", Command: "make test"}})
	require.NoError(t, err)
	next, err := hub.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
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
	require.NotEmpty(t, events)
	var upload []db.FederationIngestEvent
	for _, event := range events {
		upload = append(upload, db.FederationIngestEvent{SourceEventID: event.ID, Event: db.RemoteEventFromStored(event)})
	}
	_, err = hub.IngestFederationEvents(ctx, db.FederationIngestParams{
		EventFeatures: db.SupportedEventFeatures, ProjectID: target.ID, FederationEnrollmentID: next.Enrollment.ID,
		SpokeInstanceUID: source.InstanceUID(), BoundActor: "operator", AllowSnapshotAuthorPreservation: true,
		AdoptionBaseline: db.FederationAdoptionBaselineComplete, AdoptionBaselineEndSourceEventID: events[len(events)-1].ID, Events: upload,
	})
	require.NoError(t, err)
	messages, err := hub.EffectiveCloseMessages(ctx, target.ID, []string{issue.UID})
	require.NoError(t, err)
	require.Equal(t, "Newer evidence", messages[issue.UID])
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
