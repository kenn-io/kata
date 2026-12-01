package dbtest

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/uid"
)

// Metadata reads serve only enabled hubs. A spoke binding is a caller error
// that daemons report as federation_not_enabled, not an internal failure.
func checkFederationMetadataRequiresEnabledHub(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "spoke-project")
	require.NoError(t, err)
	hubUID, err := uid.New()
	require.NoError(t, err)
	_, err = store.AdoptProjectIntoFederation(ctx, db.AdoptProjectIntoFederationParams{ProjectID: project.ID, HubURL: "https://daemon.example", HubProjectID: 1, HubProjectUID: hubUID, Actor: "worker"})
	require.NoError(t, err)
	_, err = store.ReadFederation(ctx, db.FederationReadParams{ProjectID: project.ID, Metadata: true, Features: db.CronEventFeature})
	require.ErrorIs(t, err, db.ErrFederationNotEnabled)
	return nil
}

func checkFederationMetadataZonedDateAfterPurge(t *testing.T, store db.Storage, backend Backend) error {
	ctx := t.Context()
	for _, tc := range []struct{ name, key, value, features, missing string }{
		{"zone", "scheduled_on", `"2026-09-02[Europe/Paris]"`, db.CronEventFeature + "," + db.IssueMoveEventFeature, db.IssueDateZoneEventFeature},
		{"attachment", "attachment.file", `{"name":"file.pdf","media_type":"application/pdf","size":7,"docbank_version":"6f1c2e8a-2222-4222-8222-222222222222","origin":"01ARZ3NDEKTSV4RRFFQ69G5FAV"}`, db.CronEventFeature + "," + db.IssueMoveEventFeature + "," + db.RepeatedAdoptionEventFeature + "," + db.IssueDateZoneEventFeature + "," + db.RelayCrossLinksEventFeature, db.DocbankOriginEventFeature},
	} {
		t.Run(tc.name, func(t *testing.T) {
			project, err := store.CreateProject(ctx, "hub-"+tc.name)
			require.NoError(t, err)
			_, _, err = store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "retained", Author: "worker", Metadata: map[string]jsontext.Value{tc.key: jsontext.Value(tc.value)}})
			require.NoError(t, err)
			purged, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "purged", Author: "worker"})
			require.NoError(t, err)
			binding, err := store.EnableProjectFederation(ctx, project.ID, "worker")
			require.NoError(t, err)
			_, err = store.PurgeIssue(ctx, purged.ID, "worker", nil)
			require.NoError(t, err)
			params := db.FederationReadParams{ProjectID: project.ID, Metadata: true, Features: tc.features}
			_, err = store.ReadFederation(ctx, params)
			require.ErrorIs(t, err, db.ErrUnsupportedEventFeatures)
			require.ErrorContains(t, err, tc.missing)
			after, err := store.FederationBindingByProject(ctx, project.ID)
			require.NoError(t, err)
			require.Equal(t, binding.ReplayHorizonEventID, after.ReplayHorizonEventID)
			params.Features = db.SupportedEventFeatures
			result, err := store.ReadFederation(ctx, params)
			require.NoError(t, err)
			require.Greater(t, result.Binding.ReplayHorizonEventID, binding.ReplayHorizonEventID)
		})
	}
	t.Run("workflow", func(t *testing.T) {
		project, err := store.CreateProject(ctx, "hub-workflow")
		require.NoError(t, err)
		_, err = store.EnableProjectFederation(ctx, project.ID, "worker")
		require.NoError(t, err)
		store, project = storeWithReservedWorkflow(t, store, backend, project)
		_, err = store.ReadFederation(ctx, db.FederationReadParams{ProjectID: project.ID, Metadata: true, Features: db.SupportedEventFeatures})
		require.ErrorIs(t, err, db.ErrUnsupportedEventFeatures)
		require.ErrorContains(t, err, db.CronWorkflowArgvEventFeature)
	})
	return nil
}

func checkFederationMetadataMovedZonedDateHistory(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	t.Run("rewrite", func(t *testing.T) {
		destination, err := store.CreateProject(ctx, "destination-rewrite")
		require.NoError(t, err)
		source, err := store.CreateProject(ctx, "source-rewrite")
		require.NoError(t, err)
		_, err = store.EnableProjectFederation(ctx, source.ID, "worker")
		require.NoError(t, err)
		issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: source.ID, Title: "schedule", Author: "worker", Metadata: map[string]jsontext.Value{"scheduled_on": jsontext.Value(`"2026-09-02[Europe/Paris]"`)}})
		require.NoError(t, err)
		patched, err := store.PatchIssueMetadata(ctx, db.PatchIssueMetadataIn{IssueID: issue.ID, Actor: "worker", Patch: map[string]jsontext.Value{"scheduled_on": jsontext.Value(`"2026-09-02"`)}})
		require.NoError(t, err)
		_, err = store.EnableProjectFederation(ctx, destination.ID, "worker")
		require.NoError(t, err)
		_, err = store.MoveIssueProject(ctx, db.MoveIssueProjectIn{IssueID: issue.ID, FromProjectID: source.ID, ToProjectID: destination.ID, IfMatchRev: patched.Issue.Revision, Actor: "worker"})
		require.NoError(t, err)
		features := db.CronEventFeature + "," + db.IssueMoveEventFeature
		_, err = store.ReadFederation(ctx, db.FederationReadParams{ProjectID: destination.ID, Metadata: true, Features: features})
		require.ErrorIs(t, err, db.ErrUnsupportedEventFeatures)
		require.Contains(t, err.Error(), db.IssueDateZoneEventFeature)
		_, err = store.ReadFederation(ctx, db.FederationReadParams{ProjectID: destination.ID, Metadata: true, Features: features + "," + db.IssueDateZoneEventFeature})
		require.NoError(t, err)
	})
	t.Run("cleared before enrollment", func(t *testing.T) {
		project, err := store.CreateProject(ctx, "cleared-before-enrollment")
		require.NoError(t, err)
		issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "schedule", Author: "worker", Metadata: map[string]jsontext.Value{"scheduled_on": jsontext.Value(`"2026-09-02[Europe/Paris]"`)}})
		require.NoError(t, err)
		_, err = store.PatchIssueMetadata(ctx, db.PatchIssueMetadataIn{IssueID: issue.ID, Actor: "worker", Patch: map[string]jsontext.Value{"scheduled_on": jsontext.Value(`null`)}})
		require.NoError(t, err)
		_, err = store.EnableProjectFederation(ctx, project.ID, "worker")
		require.NoError(t, err)
		_, err = store.ReadFederation(ctx, db.FederationReadParams{ProjectID: project.ID, Metadata: true, Features: db.CronEventFeature + "," + db.IssueMoveEventFeature})
		require.NoError(t, err)
	})
	return nil
}

func checkFederationReadStopsBeforeUnsupportedEvent(t *testing.T, store db.Storage, backend Backend) error {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "hub-prefix")
	require.NoError(t, err)
	_, err = store.EnableProjectFederation(ctx, project.ID, "worker")
	require.NoError(t, err)
	_, before, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "before", Author: "worker"})
	require.NoError(t, err)
	_, _, err = store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "zoned", Author: "worker", Metadata: map[string]jsontext.Value{"scheduled_on": jsontext.Value(`"2026-09-02[Europe/Paris]"`)}})
	require.NoError(t, err)
	_, _, err = store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "after", Author: "worker"})
	require.NoError(t, err)
	store, project = storeWithReservedWorkflow(t, store, backend, project)
	older := db.CronEventFeature + "," + db.IssueMoveEventFeature
	params := db.FederationReadParams{ProjectID: project.ID, Features: older, Limit: 1000}
	prefix, err := store.ReadFederation(ctx, params)
	require.NoError(t, err)
	require.NotEmpty(t, prefix.Events)
	require.Equal(t, before.ID, prefix.Events[len(prefix.Events)-1].ID)
	require.Equal(t, before.ID, prefix.NextAfterID)
	require.NotContains(t, prefix.RequiredFeatures, db.IssueDateZoneEventFeature)
	params.AfterID = prefix.NextAfterID
	_, err = store.ReadFederation(ctx, params)
	require.ErrorIs(t, err, db.ErrUnsupportedEventFeatures)
	require.ErrorContains(t, err, db.IssueDateZoneEventFeature)
	return nil
}

func storeWithReservedWorkflow(t *testing.T, store db.Storage, backend Backend, project db.Project) (db.Storage, db.Project) {
	t.Helper()
	ctx := t.Context()
	_, workflowEvent, err := store.PutCronWorkflow(ctx, db.PutCronWorkflow{ProjectID: project.ID, Name: "workflow", Definition: cron.WorkflowDefinition{Version: 1, Steps: []cron.WorkflowStep{{Key: "inspect", Kind: "command", Command: "git status"}}}, Actor: "worker"})
	require.NoError(t, err)
	records, err := CollectImportRecords(ctx, store, db.ExportFilter{IncludeDeleted: true})
	require.NoError(t, err)
	for i, record := range records {
		if event, ok := record.(*db.EventExport); ok && event.UID == workflowEvent.UID {
			copyEvent := *event
			var body db.CronDefinitionEvent
			require.NoError(t, json.Unmarshal(event.Payload, &body))
			body.Definition = jsontext.Value(`{"version":1,"steps":[{"key":"reserved","kind":"argv"}]}`)
			copyEvent.Payload, err = json.Marshal(body)
			require.NoError(t, err)
			records[i] = &copyEvent
		}
	}
	restored := backend.Open(t)
	t.Cleanup(func() { require.NoError(t, restored.Close()) })
	require.NoError(t, restored.ImportReplay(ctx, records, db.ImportOptions{RecomputeEventContentHash: true}))
	project, err = restored.ProjectByUID(ctx, project.UID)
	require.NoError(t, err)
	return restored, project
}

func checkFederationOutgoingMoveReadAndIngest(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	source, err := store.CreateProject(ctx, "source-project")
	require.NoError(t, err)
	destination, err := store.CreateProject(ctx, "destination-project")
	require.NoError(t, err)
	_, err = store.EnableProjectFederation(ctx, source.ID, "worker")
	require.NoError(t, err)
	_, err = store.EnableProjectFederation(ctx, destination.ID, "worker")
	require.NoError(t, err)
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: source.ID, Title: "before", Author: "worker"})
	require.NoError(t, err)
	remaining, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: source.ID, Title: "remaining", Author: "worker"})
	require.NoError(t, err)
	_, err = store.MoveIssueProject(ctx, db.MoveIssueProjectIn{IssueID: issue.ID, FromProjectID: source.ID, ToProjectID: destination.ID, IfMatchRev: issue.Revision, Actor: "worker"})
	require.NoError(t, err)
	_, err = store.ReadFederation(ctx, db.FederationReadParams{ProjectID: source.ID, Features: db.CronEventFeature, Limit: 100})
	require.ErrorIs(t, err, db.ErrUnsupportedEventFeatures)
	require.ErrorContains(t, err, db.IssueMoveEventFeature)
	spokeUID, err := uid.New()
	require.NoError(t, err)
	edit := newRemoteEvent(t, source, &remaining.UID, "issue.updated", "worker", spokeUID, 4102444800000, jsontext.Value(`{"title":"remote edit","updated_at":"2026-12-01T12:00:00.000Z"}`))
	result, err := store.IngestFederationEvents(ctx, db.FederationIngestParams{ProjectID: source.ID, SpokeInstanceUID: spokeUID, BoundActor: "worker", EventFeatures: db.CronEventFeature, Events: []db.FederationIngestEvent{{SourceEventID: 1, Event: edit}}})
	require.NoError(t, err)
	require.Equal(t, 1, result.Accepted)
	updated, err := store.IssueByID(ctx, remaining.ID)
	require.NoError(t, err)
	require.Equal(t, "remote edit", updated.Title)
	return nil
}
