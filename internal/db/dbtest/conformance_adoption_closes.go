package dbtest

import (
	"encoding/json/jsontext"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/uid"
)

func checkAdoptionCloseOrder(t *testing.T, source db.Storage, backend Backend, rejoin bool) error {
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
	if rejoin {
		_, err = source.AdoptProjectIntoFederation(ctx, db.AdoptProjectIntoFederationParams{ProjectID: project.ID, HubURL: "https://first.example", HubProjectID: 42, HubProjectUID: "01HZZZZZZZZZZZZZZZZZZZZZ01", HubEventFeatures: db.SupportedEventFeatures, Actor: "operator"})
		require.NoError(t, err)
		_, err = source.LeaveFederationReplica(ctx, project.ID)
		require.NoError(t, err)
	}
	hub, _, _, _ := adoptAndPush(t, source, backend, project)
	for _, store := range []db.Storage{hub, source} {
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

func checkAdoptionCloses(t *testing.T, source db.Storage, backend Backend) error {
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
	hub, target, _, snapshots := adoptAndPush(t, source, backend, project)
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
			require.Equal(t, row.ContentHash, remoteEventHash(t, portableNativeEvent(row)))
			assert.Equal(t, original.HLCPhysicalMS/1000, row.HLCPhysicalMS)
			require.Equal(t, original.HLCCounter, row.HLCCounter)
			require.JSONEq(t, original.Payload, row.Payload)
			batch = append(batch, portableNativeEvent(row))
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
	h := repeatedImportHub{hub: hub, target: target, first: snapshots}
	origin, enrollment, older := h.repeatedImportCopy(t, target, func(_ string, fields map[string]any) {
		repeatedImportShiftUpdatedAt(t, fields, -time.Hour)
		fields["title"] = "Older title"
		fields["status"] = "closed"
	})
	var item db.RemoteEvent
	for _, event := range snapshots {
		if event.Type == "issue.close_history" && *event.IssueUID == reopened.UID {
			item = portableNativeEvent(event)
		}
	}
	require.NotEmpty(t, item.EventUID)
	item.OriginInstanceUID = origin
	item.HLCPhysicalMS = older[0].HLCPhysicalMS
	item.EventUID, err = uid.New()
	require.NoError(t, err)
	extra, err := uid.New()
	require.NoError(t, err)
	fields := db.PayloadMap(item.Payload)
	fields["close_uid"] = mustNativeJSON(t, extra)
	item.Payload = mustNativeJSON(t, fields)
	resignNativeEvent(t, &item)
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
	fields["close_uid"] = mustNativeJSON(t, fresh)
	retry := &params.Events[0].Event
	retry.Payload = mustNativeJSON(t, fields)
	resignNativeEvent(t, retry)
	_, err = hub.IngestFederationEvents(ctx, params)
	require.ErrorIs(t, err, db.ErrFederationIngestValidation)
	require.ErrorContains(t, err, "retry contains fresh event")
	records, err := hub.EventsByUIDs(ctx, target.ID, []string{extra})
	require.NoError(t, err)
	require.Len(t, records, 1)
	require.Equal(t, "issue.closed", records[0].Type)
	third := backend.Open(t)
	t.Cleanup(func() { require.NoError(t, third.Close()) })
	replica, err := third.CreateProjectWithUID(ctx, target.Name, target.UID)
	require.NoError(t, err)
	_, err = third.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: replica.ID, Role: db.FederationRoleSpoke, HubURL: "https://daemon.example", HubProjectID: target.ID, HubProjectUID: target.UID, ReplayHorizonEventID: 1, Enabled: true})
	require.NoError(t, err)
	feed, err := hub.EventsAfter(ctx, db.EventsAfterParams{ProjectID: target.ID, Types: []string{"issue.snapshot", "issue.closed"}, Limit: 100})
	require.NoError(t, err)
	var downloaded []db.RemoteEvent
	for _, event := range feed {
		downloaded = append(downloaded, portableNativeEvent(event))
	}
	_, err = third.InsertRemoteEvents(ctx, replica.ID, downloaded)
	require.NoError(t, err)
	require.NoError(t, third.MaterializeFederatedProject(ctx, replica.ID))
	for _, store := range []db.Storage{hub, third} {
		current, err := store.IssueByUID(ctx, reopened.UID, db.IncludeDeletedNo)
		require.NoError(t, err)
		require.Equal(t, "Reopened", current.Title)
		require.Equal(t, "open", current.Status)
	}
	canonical, err := db.CanonicalizeFederationSnapshotAuthors(item, "operator")
	require.NoError(t, err)
	close, err := db.AdoptionCloseEvent(canonical)
	require.NoError(t, err)
	require.Equal(t, "operator", close.Actor)
	return nil
}

func closeHistoryEvent(t *testing.T, store db.Storage, project db.Project, issue db.Issue, payload string) db.RemoteEvent {
	t.Helper()
	return newRemoteEvent(t, project, &issue.UID, "issue.close_history", "member", store.InstanceUID(), 699, jsontext.Value(payload))
}
