package dbtest

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/uid"
)

func checkIssueStatusFederationIntent(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	fixture, err := createIssueFixture(ctx, store, "example-hub", "Mapped task", "worker", nil)
	require.NoError(t, err)
	_, err = store.EnableProjectFederation(ctx, fixture.Project.ID, "worker")
	require.NoError(t, err)
	binding, err := store.UpsertIssueSyncBinding(ctx, db.UpsertIssueSyncBindingParams{ProjectID: fixture.Project.ID, Provider: "notion", SourceKey: "notion:example-source", RemoteID: "example-source", DisplayName: "Example tasks", Config: jsontext.Value(`{"status_sync":"two-way"}`), IntervalSeconds: 60})
	require.NoError(t, err)
	other, err := store.UpsertIssueSyncBinding(ctx, db.UpsertIssueSyncBindingParams{ProjectID: fixture.Project.ID, Provider: "gitlab", SourceKey: "gitlab:example", RemoteID: "example", DisplayName: "Example", Config: jsontext.Value(`{"status_sync":"two-way"}`), IntervalSeconds: 60})
	require.NoError(t, err)
	oneWay, err := store.UpsertIssueSyncBinding(ctx, db.UpsertIssueSyncBindingParams{ProjectID: fixture.Project.ID, Provider: "github", SourceKey: "github:example", RemoteID: "example", DisplayName: "Example", Config: jsontext.Value(`{"status_sync":"one-way"}`), IntervalSeconds: 60})
	require.NoError(t, err)
	oneWayMapping, err := store.UpsertImportMapping(ctx, db.ImportMappingParams{ProjectID: fixture.Project.ID, Source: oneWay.SourceKey, ExternalID: "issue-2", ObjectType: "issue", IssueID: &fixture.Issue.ID})
	require.NoError(t, err)
	otherMapping, err := store.UpsertImportMapping(ctx, db.ImportMappingParams{ProjectID: fixture.Project.ID, Source: other.SourceKey, ExternalID: "issue-1", ObjectType: "issue", IssueID: &fixture.Issue.ID})
	require.NoError(t, err)
	mapping, err := store.UpsertImportMapping(ctx, db.ImportMappingParams{ProjectID: fixture.Project.ID, Source: binding.SourceKey, ExternalID: "page-1", ObjectType: "issue", IssueID: &fixture.Issue.ID})
	require.NoError(t, err)
	sqlStore := store.(interface {
		ExecContext(context.Context, string, ...any) (sql.Result, error)
		QueryRowContext(context.Context, string, ...any) *sql.Row
	})
	_, err = sqlStore.ExecContext(ctx, `UPDATE import_mappings SET observed_status=$1, observed_status_at=$2, remote_locator=$3 WHERE id=$4`, "status-option", "2026-09-29T12:00:00Z", "remote-17", mapping.ID)
	require.NoError(t, err)
	now := time.Now().UTC()
	_, ok, err := store.ClaimIssueSyncBinding(ctx, binding.ID, "notion", now, now.Add(-time.Hour))
	require.NoError(t, err)
	require.True(t, ok)
	guard := db.IssueSyncImportGuard{BindingID: binding.ID, Provider: "notion", StartedAt: now}
	reader := store.(db.IssueStatusReader)
	read := func() db.IssueStatusMapping {
		m, err := reader.IssueStatusMappingByID(ctx, guard, mapping.ID)
		require.NoError(t, err)
		var raw, observedAt, locator *string
		require.NoError(t, sqlStore.QueryRowContext(ctx, `SELECT observed_status, CAST(observed_status_at AS TEXT), remote_locator FROM import_mappings WHERE id=$1`, mapping.ID).Scan(&raw, &observedAt, &locator))
		require.NotNil(t, raw)
		require.Equal(t, "status-option", *raw)
		require.NotNil(t, observedAt)
		require.Equal(t, "2026-09-29T12:00:00Z", *observedAt)
		require.NotNil(t, locator)
		require.Equal(t, "remote-17", *locator, "federation only updates the pending event")
		return m
	}
	// An actual inbound tracker change queues an issue.updated on its sibling.
	// A later, winning federated opposite update cancels it without echoing.
	_, claimed, err := store.ClaimIssueSyncBinding(ctx, other.ID, other.Provider, now, now.Add(-time.Hour))
	require.NoError(t, err)
	require.True(t, claimed)
	otherGuard := db.IssueSyncImportGuard{BindingID: other.ID, Provider: other.Provider, StartedAt: now}
	raw := "closed"
	changed, inbound, err := store.(db.IssueStatusWriter).ObserveIssueStatus(ctx, db.IssueStatusObservationParams{Guard: otherGuard, MappingID: otherMapping.ID, ExternalID: otherMapping.ExternalID, IssueUID: fixture.Issue.UID, Observation: db.IssueStatusObservation{Raw: &raw, Version: now}, Status: "closed"})
	require.NoError(t, err)
	require.True(t, changed)
	require.Len(t, inbound, 1)
	require.Equal(t, "issue.updated", inbound[0].Type)
	require.Equal(t, inbound[0].UID, read().State.PendingEventUID)
	originState, err := reader.IssueStatusMappingByID(ctx, otherGuard, otherMapping.ID)
	require.NoError(t, err)
	require.Empty(t, originState.State.PendingEventUID)
	events, err := store.EventsAfter(ctx, db.EventsAfterParams{ProjectID: fixture.Project.ID, Limit: 100})
	require.NoError(t, err)
	var base int64
	for _, event := range events {
		if event.HLCPhysicalMS > base {
			base = event.HLCPhysicalMS
		}
	}
	spoke, err := uid.New()
	require.NoError(t, err)
	event := func(kind, status string, offset int64) db.RemoteEvent {
		body := jsontext.Value(`{"status":"closed","closed_reason":"done","closed_at":"2026-09-29T12:00:00Z"}`)
		if status == "open" {
			body = jsontext.Value(`{"status":"open","closed_reason":null,"closed_at":null}`)
		}
		if kind == "issue.closed" {
			body = jsontext.Value(`{"reason":"done","closed_at":"2026-09-29T12:00:00Z"}`)
		}
		if kind == "issue.reopened" {
			body = jsontext.Value(`{"reopened_at":"2026-09-29T12:00:00Z"}`)
		}
		return newRemoteEvent(t, fixture.Project, &fixture.Issue.UID, kind, "worker", spoke, base+offset, body)
	}
	var sourceID int64
	ingest := func(batch ...db.RemoteEvent) db.FederationIngestResult {
		p := db.FederationIngestParams{ProjectID: fixture.Project.ID, SpokeInstanceUID: spoke, BoundActor: "worker"}
		for _, e := range batch {
			sourceID++
			p.Events = append(p.Events, db.FederationIngestEvent{SourceEventID: sourceID, Event: e})
		}
		result, err := store.IngestFederationEvents(ctx, p)
		require.NoError(t, err)
		return result
	}
	opposite := event("issue.updated", "open", 10)
	require.Equal(t, 1, ingest(opposite).Accepted)
	require.Empty(t, read().State.PendingEventUID, "winning opposite federation update cancels inbound intent")
	originState, err = reader.IssueStatusMappingByID(ctx, otherGuard, otherMapping.ID)
	require.NoError(t, err)
	require.Empty(t, originState.State.PendingEventUID, "federated updates do not echo to the origin")
	current, err := store.IssueByID(ctx, fixture.Issue.ID)
	require.NoError(t, err)
	require.Equal(t, "open", current.Status)
	base += 10
	closed := event("issue.closed", "closed", 10)
	ingest(closed)
	require.Equal(t, closed.EventUID, read().State.PendingEventUID)
	var otherPending sql.NullString
	require.NoError(t, sqlStore.QueryRowContext(ctx, `SELECT pending_event_uid FROM import_mappings WHERE id=$1`, otherMapping.ID).Scan(&otherPending))
	require.Equal(t, closed.EventUID, otherPending.String)
	var oneWayPending sql.NullString
	require.NoError(t, sqlStore.QueryRowContext(ctx, `SELECT pending_event_uid FROM import_mappings WHERE id=$1`, oneWayMapping.ID).Scan(&oneWayPending))
	require.False(t, oneWayPending.Valid)

	require.Zero(t, ingest(closed).Accepted)
	require.Equal(t, closed.EventUID, read().State.PendingEventUID)
	ingest(event("issue.updated", "closed", 20))
	require.Equal(t, closed.EventUID, read().State.PendingEventUID)
	// Historical opposite intent loses to the previously effective restatement.
	ingest(event("issue.reopened", "open", 15))
	require.Equal(t, closed.EventUID, read().State.PendingEventUID)
	reopened := newRemoteEvent(t, fixture.Project, &fixture.Issue.UID, "issue.reopened", "worker", spoke,
		base+30, nil)
	ingest(reopened)
	require.Equal(t, reopened.EventUID, read().State.PendingEventUID)
	ingest(event("issue.updated", "open", 40))
	require.Equal(t, reopened.EventUID, read().State.PendingEventUID)
	ingest(event("issue.updated", "open", 60), event("issue.updated", "closed", 50))
	require.Empty(t, read().State.PendingEventUID)
	ingest(event("issue.closed", "closed", 45))
	require.Empty(t, read().State.PendingEventUID, "late historical close must never manufacture a new delivery")
	latest := event("issue.closed", "closed", 80)
	ingest(latest, event("issue.reopened", "open", 70))
	require.Equal(t, latest.EventUID, read().State.PendingEventUID)
	if err := store.MaterializeFederatedProject(ctx, fixture.Project.ID); err != nil {
		require.NoError(t, err)
	}
	require.Equal(t, latest.EventUID, read().State.PendingEventUID, "manual rebuild cannot manufacture or replace intent")

	records, err := CollectImportRecords(ctx, store, db.ExportFilter{IncludeDeleted: true})
	require.NoError(t, err)
	for _, restore := range []struct {
		name     string
		preserve bool
	}{
		{"trusted restore retains pending intent", true},
		{"ordinary restore clears pending intent", false},
	} {
		t.Run(restore.name, func(t *testing.T) {
			require.NoError(t, store.ImportReplay(ctx, records, db.ImportOptions{PreserveIssueSyncBindingEnabled: restore.preserve}))
			restoredIssue, err := store.IssueByID(ctx, fixture.Issue.ID)
			require.NoError(t, err)
			require.Equal(t, "closed", restoredIssue.Status)
			var pending sql.NullString
			require.NoError(t, sqlStore.QueryRowContext(ctx, `SELECT pending_event_uid FROM import_mappings WHERE id=$1`, mapping.ID).Scan(&pending))
			if restore.preserve {
				require.Equal(t, latest.EventUID, pending.String)
			} else {
				require.False(t, pending.Valid)
			}
		})
	}
	return nil
}
