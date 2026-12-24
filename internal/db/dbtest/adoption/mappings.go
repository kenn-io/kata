// Package adoption checks how federation adoption handles sync mappings.
package adoption

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

// Helpers supplies the shared conformance fixtures for two-store checks.
type Helpers struct {
	Open          func(*testing.T) db.Storage
	PortableEvent func(db.Event) db.RemoteEvent
	PushBaseline  func(*testing.T, db.Storage, int64, int64, string, []db.RemoteEvent) (db.FederationIngestResult, error)
	LabelNames    func([]db.IssueLabel) []string
}

// SyncMappings checks that importing again preserves local edits and sync state.
func SyncMappings(t *testing.T, source db.Storage, h Helpers) error {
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

	hub := h.Open(t)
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
		inputs = append(inputs, h.PortableEvent(event))
		require.NotContains(t, string(event.Payload), "csv")
	}
	_, err = h.PushBaseline(t, hub, target.ID, enrollment.Enrollment.ID, source.InstanceUID(), inputs)
	require.NoError(t, err)

	mapped, err := hub.ImportMappingBySource(ctx, target.ID, b.SourceKey, "issue", "I1")
	require.NoError(t, err)
	require.Equal(t, m.SourceSnapshot, mapped.SourceSnapshot)
	require.True(t, mapped.SourceUpdatedAt.Equal(at))
	binding := bind(hub, target.ID)
	batch.ImportStatusObservations = nil
	batch.ProjectID = target.ID
	result, _, err = hub.ImportBatch(ctx, batch)
	require.NoError(t, err)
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
	require.Contains(t, h.LabelNames(labels), "managed")
	batch.Items[0].Labels = nil
	batch.Items[0].UpdatedAt = at.Add(time.Minute)
	_, _, err = hub.ImportBatch(ctx, batch)
	require.NoError(t, err)
	labels, err = hub.LabelsByIssue(ctx, issues[0].ID)
	require.NoError(t, err)
	require.Empty(t, labels)

	now := time.Now().UTC()
	_, ok, err := hub.ClaimIssueSyncBinding(ctx, binding.ID, "github", now, now.Add(-time.Hour))
	require.NoError(t, err)
	require.True(t, ok)
	state, err := hub.(db.IssueStatusReader).IssueStatusMappingByID(ctx, db.IssueSyncImportGuard{BindingID: binding.ID, Provider: "github", StartedAt: now}, mapped.ID)
	require.NoError(t, err)
	require.Equal(t, &db.IssueStatusObservation{Raw: new("open"), Version: at}, state.State.Observed)
	return nil
}

// ConflictingMappings checks that an existing hub mapping survives adoption.
func ConflictingMappings(t *testing.T, source db.Storage, h Helpers) error {
	return conflict(t, source, h, true)
}

// PartialSync checks adoption after the hub imported an issue but didn't finish syncing.
func PartialSync(t *testing.T, source db.Storage, h Helpers) error {
	return conflict(t, source, h, false)
}

func conflict(t *testing.T, source db.Storage, h Helpers, completed bool) error {
	ctx := t.Context()
	project, err := source.CreateProject(ctx, "laptop")
	require.NoError(t, err)
	params := db.UpsertIssueSyncBindingParams{ProjectID: project.ID, Provider: "github", SourceKey: "github:R", RemoteID: "R", DisplayName: "o/r", Config: []byte("{}"), IntervalSeconds: 60}
	b, err := source.UpsertIssueSyncBinding(ctx, params)
	require.NoError(t, err)
	hub := h.Open(t)
	t.Cleanup(func() { require.NoError(t, hub.Close()) })
	target, err := hub.CreateProject(ctx, "server")
	require.NoError(t, err)
	at := time.Now().UTC().Add(-time.Hour)
	params.ProjectID = target.ID
	binding, err := hub.UpsertIssueSyncBinding(ctx, params)
	require.NoError(t, err)
	_, claimed, err := hub.ClaimIssueSyncBinding(ctx, binding.ID, "github", at, at.Add(-time.Hour))
	require.NoError(t, err)
	require.True(t, claimed)
	batch := db.ImportBatchParams{ProjectID: target.ID, Actor: "operator", Source: b.SourceKey, Items: []db.ImportItem{{
		ExternalID: "I1", Title: "First", Author: "alice", Status: "open", CreatedAt: at, UpdatedAt: at,
	}}}
	_, _, err = hub.ImportBatch(ctx, batch)
	require.NoError(t, err)
	if completed {
		_, err = hub.RecordIssueSyncSuccess(ctx, db.IssueSyncSuccessParams{BindingID: binding.ID, StartedAt: at, At: at, CursorAt: at})
		require.NoError(t, err)
	}
	batch.Items[0].Comments = []db.ImportComment{{ExternalID: "C1", Author: "alice", Body: "Later", CreatedAt: at}}
	original, err := hub.ImportMappingBySource(ctx, target.ID, b.SourceKey, "issue", "I1")
	require.NoError(t, err)
	batch.Items = append(batch.Items, db.ImportItem{
		ExternalID: "I2", Title: "Second", Author: "alice", Status: "open", CreatedAt: at, UpdatedAt: at,
		Comments: []db.ImportComment{{ExternalID: "C2", Author: "alice", Body: "New comment", CreatedAt: at}},
	})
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
		inputs = append(inputs, h.PortableEvent(event))
	}
	_, err = h.PushBaseline(t, hub, target.ID, enrollment.Enrollment.ID, source.InstanceUID(), inputs)
	require.NoError(t, err)
	current, err := hub.ImportMappingBySource(ctx, target.ID, b.SourceKey, "issue", "I1")
	require.NoError(t, err)
	require.Equal(t, original.IssueID, current.IssueID)
	batch.ProjectID = target.ID
	result, _, err := hub.ImportBatch(ctx, batch)
	require.NoError(t, err)
	require.Zero(t, result.Created)
	require.EqualValues(t, 1, result.Comments)
	comment, err := hub.ImportMappingBySource(ctx, target.ID, b.SourceKey, "comment", "C1")
	require.NoError(t, err)
	require.Equal(t, original.IssueID, comment.IssueID)
	return nil
}
