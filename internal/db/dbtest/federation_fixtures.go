package dbtest

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/feddb"
	"go.kenn.io/kata/internal/uid"
)

// RemoteMoveEvent returns a stored move as another instance sends it.
func RemoteMoveEvent(e db.Event) db.RemoteEvent {
	return db.RemoteEvent{EventUID: e.UID, OriginInstanceUID: e.OriginInstanceUID, ProjectUID: e.ProjectUID, ProjectName: e.ProjectName, IssueUID: e.IssueUID, RelatedIssueUID: e.RelatedIssueUID, Type: e.Type, Actor: e.Actor, Payload: jsontext.Value(e.Payload), HLCPhysicalMS: e.HLCPhysicalMS, HLCCounter: e.HLCCounter, ContentHash: e.ContentHash, CreatedAt: e.CreatedAt}
}

// FederatedRehomeFixture creates two shared projects and an issue in the first. It
// returns both projects, the issue and an event that moves the issue to the second.
func FederatedRehomeFixture(t *testing.T, store db.Storage, suffix string) (db.Project, db.Project, db.Issue, db.RemoteEvent) {
	t.Helper()
	ctx := t.Context()
	source, err := store.CreateProject(ctx, "rehome-source-"+suffix)
	require.NoError(t, err)
	target, err := store.CreateProject(ctx, "rehome-target-"+suffix)
	require.NoError(t, err)
	issue, created, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: source.ID, Title: "Original vectors", Body: "move without regeneration", Author: "worker"})
	require.NoError(t, err)
	for _, project := range []db.Project{source, target} {
		_, err = store.EnableProjectFederation(ctx, project.ID, "worker")
		require.NoError(t, err)
	}
	origin, err := uid.New()
	require.NoError(t, err)
	at := time.UnixMilli(max(time.Now().UTC().UnixMilli(), created.HLCPhysicalMS) + 1000).UTC()
	raw, err := json.Marshal(map[string]any{"issue_uid": issue.UID, "from_project_uid": source.UID, "from_short_id": issue.ShortID, "to_project_uid": target.UID, "to_short_id": issue.ShortID, "updated_at": at.Format(time.RFC3339Nano), "snapshot": map[string]string{"uid": issue.UID, "short_id": issue.ShortID, "title": issue.Title, "body": issue.Body, "author": issue.Author, "status": "open"}})
	require.NoError(t, err)
	event := NewRemoteEvent(t, target, &issue.UID, "issue.moved", "worker", origin, at.UnixMilli(), jsontext.Value(raw))
	return source, target, issue, event
}

// PrepareRehomePull joins both projects to a hub when mode is "pull".
func PrepareRehomePull(t *testing.T, store db.Storage, source, target db.Project, mode string) {
	t.Helper()
	if mode != "pull" {
		return
	}
	for _, project := range []db.Project{source, target} {
		_, err := store.UpsertFederationBinding(t.Context(), db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example", HubProjectID: project.ID, HubProjectUID: project.UID, Actor: "worker", Enabled: true, PushEnabled: true})
		require.NoError(t, err)
	}
}

// ReplayFederatedRehome sends the move to the target project. In mode "push" a spoke
// pushes it, and in any other mode the target pulls it.
func ReplayFederatedRehome(t *testing.T, store db.Storage, target db.Project, event db.RemoteEvent, mode string) {
	t.Helper()
	if mode == "push" {
		_, err := store.IngestFederationEvents(t.Context(), db.FederationIngestParams{ProjectID: target.ID, SpokeInstanceUID: event.OriginInstanceUID, BoundActor: "worker", EventFeatures: feddb.SupportedEventFeatures, Events: []db.FederationIngestEvent{{SourceEventID: 1, Event: event}}})
		require.NoError(t, err)
	} else {
		_, err := store.InsertRemoteEvents(t.Context(), target.ID, []db.RemoteEvent{event})
		require.NoError(t, err)
		require.NoError(t, store.MaterializeFederatedProject(t.Context(), target.ID))
	}
}

// SeedFederatedReadBulkHistory puts long source histories behind the cursor,
// then moves every subject into the destination through the public store API.
func SeedFederatedReadBulkHistory(t *testing.T, store db.Storage, interleaved bool) (db.Project, int64) {
	t.Helper()
	ctx := t.Context()
	source, err := store.CreateProject(ctx, "source-project")
	require.NoError(t, err)
	target, err := store.CreateProject(ctx, "target-project")
	require.NoError(t, err)
	other, err := store.CreateProject(ctx, "other-project")
	require.NoError(t, err)
	for _, p := range []db.Project{source, target} {
		_, err = store.EnableProjectFederation(ctx, p.ID, "tester")
		require.NoError(t, err)
	}
	issues := make([]db.Issue, 50)
	for i := range issues {
		issues[i], _, err = store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: source.ID, Title: "Incoming", Author: "tester"})
		require.NoError(t, err)
	}
	after, err := store.MaxEventID(ctx)
	require.NoError(t, err)
	stride := 1
	if interleaved {
		stride = 2
	}
	executor := store.(interface {
		ExecContext(context.Context, string, ...any) (sql.Result, error)
	})
	_, err = executor.ExecContext(ctx, `WITH RECURSIVE n(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM n WHERE x<40*$4)
 INSERT INTO events(uid,origin_instance_uid,project_id,project_name,issue_id,issue_uid,type,actor,payload,hlc_physical_ms,hlc_counter,content_hash)
 SELECT '00000000000000000000'||CAST(100000+$5+(i.id-$6)*40*$4+x AS TEXT),$1,CASE WHEN x%$4=0 THEN CAST($2 AS BIGINT) ELSE CAST($3 AS BIGINT) END,CASE WHEN x%$4=0 THEN 'source-project' ELSE 'other-project' END,
 CASE WHEN x%$4=0 THEN i.id ELSE NULL END,CASE WHEN x%$4=0 THEN i.uid ELSE NULL END,'issue.updated','tester','{}',1,0,$7
 FROM issues i CROSS JOIN n WHERE i.project_id=$2 ORDER BY i.id,x`, store.InstanceUID(), source.ID, other.ID, stride, after, issues[0].ID, strings.Repeat("a", 64))
	require.NoError(t, err)
	for _, issue := range issues {
		_, err = store.MoveIssueProject(ctx, db.MoveIssueProjectIn{IssueID: issue.ID, FromProjectID: source.ID, ToProjectID: target.ID, IfMatchRev: issue.Revision, Actor: "tester"})
		require.NoError(t, err)
	}
	return target, after
}

// NativeFederationDefinitions is NativeFederationDefinitionsAs for the actor "worker".
func NativeFederationDefinitions(t *testing.T, store db.Storage, project db.Project) (db.CronJob, db.CronWorkflow) {
	return NativeFederationDefinitionsAs(t, store, project, "worker")
}

// NativeFederationDefinitionsAs creates a job and a workflow in the project.
func NativeFederationDefinitionsAs(t *testing.T, store db.Storage, project db.Project, actor string) (db.CronJob, db.CronWorkflow) {
	t.Helper()
	workflow, _, err := store.PutCronWorkflow(t.Context(), db.PutCronWorkflow{ProjectID: project.ID, Name: "Review workflow", Actor: actor, Definition: cron.WorkflowDefinition{Version: 1, Steps: []cron.WorkflowStep{{Key: "inspect", Kind: "command", Command: "git status"}}}})
	require.NoError(t, err)
	job, _, err := store.PutCronJob(t.Context(), db.PutCronJob{ProjectID: project.ID, Name: "Review job", Actor: actor, Definition: cron.JobDefinition{Version: 1, Kind: "job", Trigger: cron.Trigger{Kind: "manual"}, Action: cron.Action{Kind: "execute", WorkflowUID: workflow.UID}, Issue: &cron.IssuePolicy{Kind: "per-run", Title: "Review"}, Overlap: "forbid", Catchup: "skip"}})
	require.NoError(t, err)
	return job, workflow
}

// PortableNativeEvent returns a stored event as another instance sends it.
func PortableNativeEvent(event db.Event) db.RemoteEvent {
	return db.RemoteEvent{EventUID: event.UID, OriginInstanceUID: event.OriginInstanceUID, ProjectUID: event.ProjectUID, ProjectName: event.ProjectName, Type: event.Type, Actor: event.Actor, HLCPhysicalMS: event.HLCPhysicalMS, HLCCounter: event.HLCCounter, CreatedAt: event.CreatedAt, Payload: jsontext.Value(event.Payload), ContentHash: event.ContentHash, IssueUID: event.IssueUID, RelatedIssueUID: event.RelatedIssueUID}
}

// MustNativeJSON encodes value.
func MustNativeJSON(t *testing.T, value any) jsontext.Value {
	t.Helper()
	raw, err := json.Marshal(value)
	require.NoError(t, err)
	return raw
}

// ResignNativeEvent updates the content hash after a test changed the event.
func ResignNativeEvent(t *testing.T, event *db.RemoteEvent) {
	t.Helper()
	var err error
	event.ContentHash, err = db.EventContentHash(db.EventHashInput{UID: event.EventUID, OriginInstanceUID: event.OriginInstanceUID, ProjectUID: event.ProjectUID, ProjectName: event.ProjectName, Type: event.Type, Actor: event.Actor, HLCPhysicalMS: event.HLCPhysicalMS, HLCCounter: event.HLCCounter, CreatedAt: event.CreatedAt.UTC().Format(db.EventTimestampFormat), Payload: event.Payload, IssueUID: event.IssueUID, RelatedIssueUID: event.RelatedIssueUID})
	require.NoError(t, err)
}
