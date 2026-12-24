package dbtest

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/githubsync"
)

func checkAdoptionMappings(t *testing.T, source db.Storage, backend Backend) error {
	ctx := t.Context()
	project, err := source.CreateProject(ctx, "laptop")
	require.NoError(t, err)
	bind := func(store db.Storage, id int64) db.IssueSyncBinding {
		b, err := store.UpsertIssueSyncBinding(ctx, db.UpsertIssueSyncBindingParams{ProjectID: id, Provider: "github", SourceKey: "github:R", RemoteID: "R", DisplayName: "o/r", Config: []byte(`{"status_sync":"two-way"}`), IntervalSeconds: 60})
		require.NoError(t, err)
		return b
	}
	b := bind(source, project.ID)
	at := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	batch := db.ImportBatchParams{ProjectID: project.ID, Actor: "operator", Source: b.SourceKey, SourceOwnsContent: true, Items: []db.ImportItem{{
		ExternalID: "I1", Title: "First", Body: "original", Author: "alice", Status: "open", CreatedAt: at, UpdatedAt: at,
		Labels: []string{"managed"}, Comments: []db.ImportComment{{ExternalID: "C1", Author: "alice", Body: "comment", CreatedAt: at}},
	}}}
	batch.ImportStatusObservations = map[string]db.IssueStatusObservation{"I1": {Raw: new("open"), Version: at}}
	result, _, err := source.ImportBatch(ctx, batch)
	require.NoError(t, err)
	require.Equal(t, 1, result.Created)
	m, err := source.ImportMappingBySource(ctx, project.ID, b.SourceKey, "issue", "I1")
	require.NoError(t, err)
	issue, _, _, err := source.EditIssue(ctx, db.EditIssueParams{IssueID: *m.IssueID, Actor: "operator", Body: new("local notes")})
	require.NoError(t, err)
	_, err = source.UpsertImportMapping(ctx, db.ImportMappingParams{ProjectID: project.ID, IssueID: &issue.ID, Source: "csv", ExternalID: "other", ObjectType: "issue"})
	require.NoError(t, err)
	_, err = source.DisableIssueSyncBindingByID(ctx, b.ID)
	require.NoError(t, err)

	hub := backend.Open(t)
	t.Cleanup(func() { require.NoError(t, hub.Close()) })
	target, err := hub.CreateProject(ctx, "server")
	require.NoError(t, err)
	_, err = hub.EnableProjectFederation(ctx, target.ID, "operator")
	require.NoError(t, err)
	enrollment, err := hub.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{SpokeInstanceUID: source.InstanceUID(), ProjectID: &target.ID, Actor: "operator", Capabilities: "pull,push", AllowAdoptionSnapshotAuthors: true})
	require.NoError(t, err)

	adopted, err := source.AdoptProjectIntoFederation(ctx, db.AdoptProjectIntoFederationParams{ProjectID: project.ID, HubURL: "https://daemon.example", HubProjectID: target.ID, HubProjectUID: target.UID, Actor: "operator", HubEventFeatures: db.SupportedEventFeatures})
	require.NoError(t, err)
	events, err := source.PendingFederationPushEvents(ctx, project.ID, source.InstanceUID(), adopted.Binding.PushCursorEventID, 100)
	require.NoError(t, err)
	var inputs []db.RemoteEvent
	for _, event := range events {
		inputs = append(inputs, portableNativeEvent(event))
		require.NotContains(t, string(event.Payload), "csv")
	}
	push := func() error {
		_, err := pushRepeatedImportBaseline(t, hub, target.ID, enrollment.Enrollment.ID, source.InstanceUID(), inputs)
		return err
	}
	require.NoError(t, push())
	require.NoError(t, push())

	mapped, err := hub.ImportMappingBySource(ctx, target.ID, b.SourceKey, "issue", "I1")
	require.NoError(t, err)
	require.Equal(t, m.SourceSnapshot, mapped.SourceSnapshot)
	require.True(t, mapped.SourceUpdatedAt.Equal(at))
	batch.ImportStatusObservations = nil
	batch.ProjectID = target.ID
	result, _, err = hub.ImportBatch(ctx, batch)
	require.NoError(t, err)
	require.Empty(t, result.Errors)
	require.Zero(t, result.Created)
	require.Zero(t, result.Comments)
	issues, err := hub.ListIssues(ctx, db.ListIssuesParams{ProjectID: target.ID})
	require.NoError(t, err)
	require.Len(t, issues, 1)
	require.Equal(t, "local notes", issues[0].Body)
	comments, err := hub.CommentsByIssue(ctx, issues[0].ID)
	require.NoError(t, err)
	require.Len(t, comments, 1)

	labels, err := hub.LabelsByIssue(ctx, issues[0].ID)
	require.NoError(t, err)
	require.Contains(t, importLabelNames(labels), "managed")
	batch.Items[0].Labels = nil
	batch.Items[0].UpdatedAt = at.Add(time.Minute)
	result, _, err = hub.ImportBatch(ctx, batch)
	require.NoError(t, err)
	require.Empty(t, result.Errors)
	labels, err = hub.LabelsByIssue(ctx, issues[0].ID)
	require.NoError(t, err)
	require.Empty(t, labels)

	binding := bind(hub, target.ID)
	_, closed, _, err := source.CloseIssue(ctx, issue.ID, "done", "operator", "Fixed", nil)
	require.NoError(t, err)
	_, err = hub.IngestFederationEvents(ctx, db.FederationIngestParams{ProjectID: target.ID, SpokeInstanceUID: source.InstanceUID(), BoundActor: "operator", FederationEnrollmentID: enrollment.Enrollment.ID, Events: []db.FederationIngestEvent{{SourceEventID: closed.ID, Event: portableNativeEvent(*closed)}}})
	require.NoError(t, err)
	now := time.Now().UTC()
	_, ok, err := hub.ClaimIssueSyncBinding(ctx, binding.ID, "github", now, now.Add(-time.Hour))
	require.NoError(t, err)
	require.True(t, ok)
	state, err := hub.(db.IssueStatusReader).IssueStatusMappingByID(ctx, db.IssueSyncImportGuard{BindingID: binding.ID, Provider: "github", StartedAt: now}, mapped.ID)
	require.NoError(t, err)
	require.Equal(t, &db.IssueStatusObservation{Raw: new("open"), Version: at}, state.State.Observed)
	require.Equal(t, closed.UID, state.State.PendingEventUID)
	return nil
}

func checkSkippedMappings(t *testing.T, source db.Storage, backend Backend) error {
	h := newRepeatedImportHub(t, source, backend)
	copyWith := func(conflict bool) (string, int64, []db.RemoteEvent) {
		return h.repeatedImportCopy(t, h.target, func(id string, payload map[string]any) {
			external := "I1"
			if id == h.otherUID && !conflict {
				external = "I2"
			}
			payload["import_mappings"] = []any{map[string]any{"source": "github:R", "external_id": external}}
		})
	}
	origin, enrollment, events := copyWith(false)
	_, err := pushRepeatedImportBaseline(t, h.hub, h.target.ID, enrollment, origin, events)
	require.NoError(t, err)

	origin, enrollment, events = copyWith(true)
	result, err := pushRepeatedImportBaseline(t, h.hub, h.target.ID, enrollment, origin, events)
	require.NoError(t, err)
	require.Zero(t, result.Accepted)
	m, err := h.hub.ImportMappingBySource(t.Context(), h.target.ID, "github:R", "issue", "I1")
	require.NoError(t, err)
	issue, err := h.hub.IssueByID(t.Context(), *m.IssueID)
	require.NoError(t, err)
	require.Equal(t, h.issueUID, issue.UID)
	return nil
}

func checkPendingAdoption(t *testing.T, source db.Storage) error {
	ctx := t.Context()
	project, err := source.CreateProject(ctx, "laptop")
	require.NoError(t, err)
	b, err := source.UpsertIssueSyncBinding(ctx, db.UpsertIssueSyncBindingParams{ProjectID: project.ID, Provider: "github", SourceKey: "github:R", RemoteID: "R", DisplayName: "o/r", Config: []byte(`{"status_sync":"two-way"}`), IntervalSeconds: 60})
	require.NoError(t, err)
	at := time.Now().UTC()
	_, _, err = source.ImportBatch(ctx, db.ImportBatchParams{ProjectID: project.ID, Actor: "operator", Source: b.SourceKey, Items: []db.ImportItem{{ExternalID: "I1", Title: "First", Author: "alice", Status: "open", CreatedAt: at, UpdatedAt: at}}})
	require.NoError(t, err)
	m, err := source.ImportMappingBySource(ctx, project.ID, b.SourceKey, "issue", "I1")
	require.NoError(t, err)
	_, _, _, err = source.CloseIssue(ctx, *m.IssueID, "done", "operator", "Fixed", nil)
	require.NoError(t, err)
	_, err = source.DisableIssueSyncBindingByID(ctx, b.ID)
	require.NoError(t, err)
	return checkAdoptionAfterDelete(t, source, *m.IssueID, db.AdoptProjectIntoFederationParams{ProjectID: project.ID, HubURL: "https://daemon.example", HubProjectID: 42, HubProjectUID: "01HZNQ7VFPK1XGD8R5MABCD4EX", Actor: "operator", HubEventFeatures: db.SupportedEventFeatures})
}

func checkAdoptionAfterDelete(t *testing.T, source db.Storage, issueID int64, params db.AdoptProjectIntoFederationParams) error {
	ctx := t.Context()
	_, err := source.AdoptProjectIntoFederation(ctx, params)
	require.ErrorContains(t, err, "enable sync")
	_, _, _, err = source.SoftDeleteIssue(ctx, issueID, "operator", "withdrawn")
	require.NoError(t, err)
	_, err = source.AdoptProjectIntoFederation(ctx, params)
	return err
}

func checkConflictingMappings(t *testing.T, source db.Storage, backend Backend) error {
	ctx := t.Context()
	project, err := source.CreateProject(ctx, "laptop")
	require.NoError(t, err)
	b, err := source.UpsertIssueSyncBinding(ctx, db.UpsertIssueSyncBindingParams{ProjectID: project.ID, Provider: "github", SourceKey: "github:R", RemoteID: "R", DisplayName: "o/r", Config: []byte("{}"), IntervalSeconds: 60})
	require.NoError(t, err)
	hub := backend.Open(t)
	t.Cleanup(func() { require.NoError(t, hub.Close()) })
	target, err := hub.CreateProject(ctx, "server")
	require.NoError(t, err)
	at := time.Now().UTC().Add(-time.Hour)
	remote := []githubsync.Issue{{ID: 1, Number: 1, NodeID: "I1", Title: "First", State: "open"}, {Number: 2, NodeID: "I2", Title: "Second", State: "open"}}
	old := githubsync.BuildImportBatch(b.SourceKey, remote, nil, at)
	old.ProjectID = target.ID
	_, _, err = hub.ImportBatch(ctx, old)
	require.NoError(t, err)
	original, err := hub.ImportMappingBySource(ctx, target.ID, b.SourceKey, "issue", "issue:I2")
	require.NoError(t, err)
	remote[1].ID = 2
	batch := githubsync.BuildImportBatch(b.SourceKey, remote, map[int][]githubsync.Comment{1: {{ID: 3, Body: "New comment"}}}, at.Add(time.Minute))
	batch.ProjectID = project.ID
	_, _, err = source.ImportBatch(ctx, batch)
	require.NoError(t, err)
	_, err = source.DisableIssueSyncBindingByID(ctx, b.ID)
	require.NoError(t, err)
	_, err = hub.EnableProjectFederation(ctx, target.ID, "operator")
	require.NoError(t, err)
	enrollment, err := hub.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{SpokeInstanceUID: source.InstanceUID(), ProjectID: &target.ID, Actor: "operator", Capabilities: "pull,push", AllowAdoptionSnapshotAuthors: true})
	require.NoError(t, err)
	adopted, err := source.AdoptProjectIntoFederation(ctx, db.AdoptProjectIntoFederationParams{ProjectID: project.ID, HubURL: "https://daemon.example", HubProjectID: target.ID, HubProjectUID: target.UID, Actor: "operator", HubEventFeatures: db.SupportedEventFeatures})
	require.NoError(t, err)
	events, err := source.PendingFederationPushEvents(ctx, project.ID, source.InstanceUID(), adopted.Binding.PushCursorEventID, 100)
	require.NoError(t, err)
	var inputs []db.RemoteEvent
	for _, event := range events {
		inputs = append(inputs, portableNativeEvent(event))
	}
	_, err = pushRepeatedImportBaseline(t, hub, target.ID, enrollment.Enrollment.ID, source.InstanceUID(), inputs)
	require.NoError(t, err)
	batch.ProjectID = target.ID
	t.Run("new comment", func(t *testing.T) {
		next := batch
		next.Items = batch.Items[:1]
		_, _, err := hub.ImportBatch(ctx, next)
		require.NoError(t, err)
	})
	t.Run("legacy issue", func(t *testing.T) {
		next := batch
		next.Items = batch.Items[1:]
		_, _, err := hub.ImportBatch(ctx, next)
		require.NoError(t, err)
		current, err := hub.ImportMappingBySource(ctx, target.ID, b.SourceKey, "issue", "issue-id:2")
		require.NoError(t, err)
		require.Equal(t, *original.IssueID, *current.IssueID)
	})
	return nil
}
