package dbtest

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"testing"

	"github.com/stretchr/testify/require"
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

func checkFederationMetadataZonedDateAfterPurge(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "hub-project")
	require.NoError(t, err)
	_, _, err = store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "retained", Author: "worker", Metadata: map[string]jsontext.Value{"scheduled_on": jsontext.Value(`"2026-09-02[Europe/Paris]"`)}})
	require.NoError(t, err)
	purged, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "purged", Author: "worker"})
	require.NoError(t, err)
	binding, err := store.EnableProjectFederation(ctx, project.ID, "worker")
	require.NoError(t, err)
	_, err = store.PurgeIssue(ctx, purged.ID, "worker", nil)
	require.NoError(t, err)
	_, err = store.ReadFederation(ctx, db.FederationReadParams{ProjectID: project.ID, Metadata: true, Features: db.CronEventFeature})
	require.ErrorIs(t, err, db.ErrUnsupportedEventFeatures)
	after, err := store.FederationBindingByProject(ctx, project.ID)
	require.NoError(t, err)
	require.Equal(t, binding.ReplayHorizonEventID, after.ReplayHorizonEventID)
	result, err := store.ReadFederation(ctx, db.FederationReadParams{ProjectID: project.ID, Metadata: true, Features: db.CronEventFeature + "," + db.IssueDateZoneEventFeature})
	require.NoError(t, err)
	require.Greater(t, result.Binding.ReplayHorizonEventID, binding.ReplayHorizonEventID)
	return nil
}

func checkFederationMetadataAttachmentAfterPurge(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "hub-attachment")
	require.NoError(t, err)
	_, _, err = store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "retained", Author: "worker", Metadata: map[string]jsontext.Value{"attachment.file": jsontext.Value(`{"name":"file.pdf","media_type":"application/pdf","size":7,"docbank_version":"6f1c2e8a-2222-4222-8222-222222222222","origin":"01ARZ3NDEKTSV4RRFFQ69G5FAV"}`)}})
	require.NoError(t, err)
	purged, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "purged", Author: "worker"})
	require.NoError(t, err)
	binding, err := store.EnableProjectFederation(ctx, project.ID, "worker")
	require.NoError(t, err)
	_, err = store.PurgeIssue(ctx, purged.ID, "worker", nil)
	require.NoError(t, err)
	params := db.FederationReadParams{ProjectID: project.ID, Metadata: true, Features: db.CronEventFeature + "," + db.IssueMoveEventFeature + "," + db.IssueDateZoneEventFeature}
	_, err = store.ReadFederation(ctx, params)
	require.ErrorIs(t, err, db.ErrUnsupportedEventFeatures)
	require.ErrorContains(t, err, db.DocbankOriginEventFeature)
	after, err := store.FederationBindingByProject(ctx, project.ID)
	require.NoError(t, err)
	require.Equal(t, binding.ReplayHorizonEventID, after.ReplayHorizonEventID)
	params.Features = db.SupportedEventFeatures
	result, err := store.ReadFederation(ctx, params)
	require.NoError(t, err)
	require.Greater(t, result.Binding.ReplayHorizonEventID, binding.ReplayHorizonEventID)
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

func checkFederationReadStopsBeforeUnsupportedEvent(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "hub-prefix")
	require.NoError(t, err)
	_, err = store.EnableProjectFederation(ctx, project.ID, "worker")
	require.NoError(t, err)
	_, before, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "before", Author: "worker"})
	require.NoError(t, err)
	zoned, zonedEvent, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "zoned", Author: "worker", Metadata: map[string]jsontext.Value{"scheduled_on": jsontext.Value(`"2026-09-02[Europe/Paris]"`)}})
	require.NoError(t, err)
	_, _, err = store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "after", Author: "worker"})
	require.NoError(t, err)
	older := db.CronEventFeature + "," + db.IssueMoveEventFeature
	params := db.FederationReadParams{ProjectID: project.ID, Features: older, Limit: 1000}
	prefix, err := store.ReadFederation(ctx, params)
	require.NoError(t, err)
	require.NotEmpty(t, prefix.Events)
	var prefixIDs []int64
	for _, event := range prefix.Events {
		prefixIDs = append(prefixIDs, event.ID)
	}
	require.Contains(t, prefixIDs, before.ID)
	require.Less(t, prefix.Events[len(prefix.Events)-1].ID, zonedEvent.ID)
	require.Equal(t, prefix.Events[len(prefix.Events)-1].ID, prefix.NextAfterID)
	require.NotContains(t, prefix.RequiredFeatures, db.IssueDateZoneEventFeature)
	params.AfterID = prefix.NextAfterID
	_, err = store.ReadFederation(ctx, params)
	require.ErrorIs(t, err, db.ErrUnsupportedEventFeatures)
	require.ErrorContains(t, err, db.IssueDateZoneEventFeature)
	params.Features = db.SupportedEventFeatures
	rest, err := store.ReadFederation(ctx, params)
	require.NoError(t, err)
	require.Len(t, rest.Events, 2)
	require.Equal(t, zonedEvent.ID, rest.Events[0].ID)
	params.Features = older
	params.AfterID = 0
	params.IssueUID = zoned.UID
	_, err = store.ReadFederation(ctx, params)
	require.ErrorIs(t, err, db.ErrUnsupportedEventFeatures)
	return nil
}

// Retained event history can require features that the current project does not.
func checkFederationReadRefusesNonDateFeatures(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	q := store.(interface {
		ExecContext(context.Context, string, ...any) (sql.Result, error)
	})
	for _, tc := range []struct{ name, eventType, payload, supported, feature string }{
		{"cron", "cron.job.created", `{}`, db.IssueDateZoneEventFeature, db.CronEventFeature},
		{"move", "issue.moved", `{}`, db.IssueDateZoneEventFeature, db.IssueMoveEventFeature},
		{"cron and zone", "issue.created", `{"metadata":{"cron.occurrence":{},"scheduled_on":"2026-09-02[Europe/Paris]"}}`, "", db.CronEventFeature},
	} {
		t.Run(tc.name, func(t *testing.T) {
			project, err := store.CreateProject(ctx, "hub-"+tc.name)
			require.NoError(t, err)
			_, err = store.EnableProjectFederation(ctx, project.ID, "worker")
			require.NoError(t, err)
			_, _, err = store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "before", Author: "worker"})
			require.NoError(t, err)
			_, event, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "boundary", Author: "worker"})
			require.NoError(t, err)
			other, err := store.CreateProject(ctx, "history-"+tc.name)
			require.NoError(t, err)
			_, err = q.ExecContext(ctx, `UPDATE events SET project_id=$1, type=$2, payload=$3 WHERE id=$4`, other.ID, tc.eventType, tc.payload, event.ID)
			require.NoError(t, err)
			_, err = store.ReadFederation(ctx, db.FederationReadParams{ProjectID: project.ID, Features: tc.supported, Limit: 100})
			require.ErrorIs(t, err, db.ErrUnsupportedEventFeatures)
			require.ErrorContains(t, err, tc.feature)
		})
	}
	return nil
}

func checkFederationOutgoingMoveRequiresFeature(t *testing.T, store db.Storage) error {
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
	remaining, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: source.ID, Title: "zoned", Author: "worker", Metadata: map[string]jsontext.Value{"scheduled_on": jsontext.Value(`"2026-09-02[Europe/Paris]"`)}})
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

func checkFederationCronAfterFeatureBoundary(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "hub-cron-history")
	require.NoError(t, err)
	_, err = store.EnableProjectFederation(ctx, project.ID, "worker")
	require.NoError(t, err)
	_, _, err = store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "before", Author: "worker"})
	require.NoError(t, err)
	_, _, err = store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "zoned", Author: "worker", Metadata: map[string]jsontext.Value{"scheduled_on": jsontext.Value(`"2026-09-02[Europe/Paris]"`)}})
	require.NoError(t, err)
	_, event, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "cron", Author: "worker"})
	require.NoError(t, err)
	q := store.(interface {
		ExecContext(context.Context, string, ...any) (sql.Result, error)
	})
	_, err = q.ExecContext(ctx, `UPDATE events SET payload=$1 WHERE id=$2`, `{"metadata":{"cron.occurrence":{}}}`, event.ID)
	require.NoError(t, err)
	page, err := store.ReadFederation(ctx, db.FederationReadParams{ProjectID: project.ID, Limit: 100})
	require.NoError(t, err)
	require.NotEmpty(t, page.Events)
	_, err = store.ReadFederation(ctx, db.FederationReadParams{ProjectID: project.ID, AfterID: page.NextAfterID, Limit: 100})
	require.ErrorIs(t, err, db.ErrUnsupportedEventFeatures)
	require.ErrorContains(t, err, db.IssueDateZoneEventFeature)
	return nil
}

func checkFederationArgvWorkflowBoundary(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "hub-argv")
	require.NoError(t, err)
	binding, err := store.EnableProjectFederation(ctx, project.ID, "worker")
	require.NoError(t, err)
	_, _, err = store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "before", Author: "worker"})
	require.NoError(t, err)
	_, _, err = store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "zoned", Author: "worker", Metadata: map[string]jsontext.Value{"scheduled_on": jsontext.Value(`"2026-09-02[Europe/Paris]"`)}})
	require.NoError(t, err)
	issue, event, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "workflow", Author: "worker"})
	require.NoError(t, err)
	q := store.(interface {
		ExecContext(context.Context, string, ...any) (sql.Result, error)
	})
	_, err = q.ExecContext(ctx, `UPDATE events SET type=$1, payload=$2 WHERE id=$3`, "cron.workflow.created", `{"definition":{"steps":[{"kind":"argv"}]}}`, event.ID)
	require.NoError(t, err)
	page, err := store.ReadFederation(ctx, db.FederationReadParams{ProjectID: project.ID, Features: db.CronEventFeature + "," + db.IssueMoveEventFeature, Limit: 100})
	require.NoError(t, err)
	require.NotEmpty(t, page.Events)
	_, err = store.ReadFederation(ctx, db.FederationReadParams{ProjectID: project.ID, AfterID: page.NextAfterID, Features: db.CronEventFeature + "," + db.IssueMoveEventFeature, Limit: 100})
	require.ErrorIs(t, err, db.ErrUnsupportedEventFeatures)
	require.ErrorContains(t, err, db.IssueDateZoneEventFeature)
	_, err = store.ReadFederation(ctx, db.FederationReadParams{ProjectID: project.ID, Metadata: true, Features: db.SupportedEventFeatures})
	require.ErrorIs(t, err, db.ErrUnsupportedEventFeatures)
	require.ErrorContains(t, err, db.CronWorkflowArgvEventFeature)
	after, err := store.FederationBindingByProject(ctx, project.ID)
	require.NoError(t, err)
	require.Equal(t, binding.ReplayHorizonEventID, after.ReplayHorizonEventID)
	projection, err := store.IssueByID(ctx, issue.ID)
	require.NoError(t, err)
	require.Equal(t, issue, projection)
	return nil
}
