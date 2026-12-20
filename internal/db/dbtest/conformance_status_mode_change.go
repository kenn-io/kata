package dbtest

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

func checkDirectTwoWayReconciles(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	p, err := store.CreateProject(ctx, "example-direct-two-way")
	require.NoError(t, err)
	at := time.Date(2020, 9, 1, 10, 0, 0, 0, time.UTC)
	item := db.ImportItem{ExternalID: "item", Title: "Task", Author: "github-sync", Status: "open", CreatedAt: at, UpdatedAt: at}
	_, _, err = store.ImportBatch(ctx, db.ImportBatchParams{ProjectID: p.ID, Source: "github:example", Actor: "github-sync", Items: []db.ImportItem{item}})
	require.NoError(t, err)
	m, err := store.ImportMappingBySource(ctx, p.ID, "github:example", "issue", "item")
	require.NoError(t, err)
	_, _, _, err = store.CloseIssue(ctx, *m.IssueID, "wontfix", "worker", "", nil)
	require.NoError(t, err)
	b, err := store.UpsertIssueSyncBinding(ctx, db.UpsertIssueSyncBindingParams{ProjectID: p.ID, Provider: "github", SourceKey: "github:example", RemoteID: "example", DisplayName: "Example", Config: jsontext.Value(`{"status_sync":"two-way"}`), IntervalSeconds: 60})
	require.NoError(t, err)
	_, claimed, err := store.ClaimIssueSyncBinding(ctx, b.ID, b.Provider, at.Add(time.Hour), at)
	require.NoError(t, err)
	require.True(t, claimed)
	issue, err := store.IssueByID(ctx, *m.IssueID)
	require.NoError(t, err)
	raw := "open"
	changed, _, err := store.(db.IssueStatusWriter).ObserveIssueStatus(ctx, db.IssueStatusObservationParams{Guard: db.IssueSyncImportGuard{BindingID: b.ID, Provider: b.Provider, StartedAt: at.Add(time.Hour)}, MappingID: m.ID, ExternalID: m.ExternalID, IssueUID: issue.UID, Observation: db.IssueStatusObservation{Raw: &raw, Version: at.Add(time.Minute)}, Status: "open"})
	require.NoError(t, err)
	require.True(t, changed)
	return nil
}

func checkStatusOptInReconcilesInward(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "example-status-opt-in")
	require.NoError(t, err)
	base := time.Date(2020, 9, 1, 10, 0, 0, 0, time.UTC)
	params := db.UpsertIssueSyncBindingParams{ProjectID: project.ID, Provider: "notion", SourceKey: "notion:example", RemoteID: "example", DisplayName: "Example", Config: jsontext.Value(`{"status_sync":"one-way"}`), IntervalSeconds: 60}
	origin, err := store.UpsertIssueSyncBinding(ctx, params)
	require.NoError(t, err)
	_, claimed, err := store.ClaimIssueSyncBinding(ctx, origin.ID, origin.Provider, base.Add(time.Hour), base)
	require.NoError(t, err)
	require.True(t, claimed)
	guard := db.IssueSyncImportGuard{BindingID: origin.ID, Provider: origin.Provider, StartedAt: base.Add(time.Hour)}
	item := db.ImportItem{ExternalID: "item", Title: "Example task", Author: "notion-sync", Status: "open", CreatedAt: base, UpdatedAt: base}
	_, _, err = store.ImportBatch(ctx, db.ImportBatchParams{ProjectID: project.ID, Source: origin.SourceKey, Actor: "notion-sync", IssueSyncGuard: &guard, Items: []db.ImportItem{item}})
	require.NoError(t, err)
	mapping, err := store.ImportMappingBySource(ctx, project.ID, origin.SourceKey, "issue", item.ExternalID)
	require.NoError(t, err)
	_, _, _, err = store.CloseIssue(ctx, *mapping.IssueID, "wontfix", "worker", "", nil)
	require.NoError(t, err)
	params.Config = jsontext.Value(`{"status_sync":"two-way"}`)
	_, err = store.UpsertIssueSyncBinding(ctx, params)
	require.NoError(t, err)
	issue, err := store.IssueByID(ctx, *mapping.IssueID)
	require.NoError(t, err)
	raw := "open-option"
	observation := db.IssueStatusObservationParams{Guard: guard, MappingID: mapping.ID, ExternalID: mapping.ExternalID, IssueUID: issue.UID, Observation: db.IssueStatusObservation{Raw: &raw, Version: base.Add(time.Minute)}, Status: "open"}
	changed, _, err := store.(db.IssueStatusWriter).ObserveIssueStatus(ctx, observation)
	require.NoError(t, err)
	require.True(t, changed, "initial two-way reconciliation applies the upstream status")
	issue, err = store.IssueByID(ctx, issue.ID)
	require.NoError(t, err)
	require.Equal(t, "open", issue.Status)
	changed, events, err := store.(db.IssueStatusWriter).ObserveIssueStatus(ctx, observation)
	require.NoError(t, err)
	require.False(t, changed)
	require.Empty(t, events)
	return nil
}

func checkLegacySameRawPreservesWorkflow(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "example-legacy-status")
	require.NoError(t, err)
	base := time.Date(2020, 9, 1, 10, 0, 0, 0, time.UTC)
	binding, err := store.UpsertIssueSyncBinding(ctx, db.UpsertIssueSyncBindingParams{ProjectID: project.ID, Provider: "ticktick", SourceKey: "ticktick:example", RemoteID: "example", DisplayName: "Example", Config: jsontext.Value(`{"status_sync":"one-way"}`), IntervalSeconds: 60})
	require.NoError(t, err)
	_, claimed, err := store.ClaimIssueSyncBinding(ctx, binding.ID, binding.Provider, base.Add(time.Hour), base)
	require.NoError(t, err)
	require.True(t, claimed)
	guard := db.IssueSyncImportGuard{BindingID: binding.ID, Provider: binding.Provider, StartedAt: base.Add(time.Hour)}
	raw := "0"
	item := db.ImportItem{ExternalID: "item", Title: "Original", Author: "ticktick-sync", Status: "open", CreatedAt: base, UpdatedAt: base}
	batch := db.ImportBatchParams{ProjectID: project.ID, Source: binding.SourceKey, Actor: "ticktick-sync", IssueSyncGuard: &guard, Items: []db.ImportItem{item}, ImportStatusObservations: map[string]db.IssueStatusObservation{"item": {Raw: &raw, Version: base}}}
	_, _, err = store.ImportBatch(ctx, batch)
	require.NoError(t, err)
	mapping, err := store.ImportMappingBySource(ctx, project.ID, binding.SourceKey, "issue", item.ExternalID)
	require.NoError(t, err)
	_, _, _, err = store.CloseIssue(ctx, *mapping.IssueID, "wontfix", "worker", "", nil)
	require.NoError(t, err)
	sqlStore := store.(interface {
		ExecContext(context.Context, string, ...any) (sql.Result, error)
	})
	_, err = sqlStore.ExecContext(ctx, `UPDATE import_mappings SET observed_effective_status=NULL WHERE id=$1`, mapping.ID)
	require.NoError(t, err)
	newer := time.Now().UTC().Add(time.Hour)
	batch.Items[0].Title, batch.Items[0].UpdatedAt = "Updated", newer
	batch.ImportStatusObservations["item"] = db.IssueStatusObservation{Raw: &raw, Version: base.Add(time.Minute)}
	_, _, err = store.ImportBatch(ctx, batch)
	require.NoError(t, err)
	issue, err := store.IssueByID(ctx, *mapping.IssueID)
	require.NoError(t, err)
	require.Equal(t, "Updated", issue.Title)
	require.Equal(t, "closed", issue.Status)
	require.Equal(t, new("wontfix"), issue.ClosedReason)
	return nil
}

func checkStatusOptInPreservesKnownTransition(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "example-opt-in-transition")
	require.NoError(t, err)
	base := time.Date(2020, 9, 1, 10, 0, 0, 0, time.UTC)
	originParams := db.UpsertIssueSyncBindingParams{ProjectID: project.ID, Provider: "notion", SourceKey: "notion:example", RemoteID: "example", DisplayName: "Example", Config: jsontext.Value(`{"status_sync":"one-way"}`), IntervalSeconds: 60}
	origin, err := store.UpsertIssueSyncBinding(ctx, originParams)
	require.NoError(t, err)
	siblingParams := db.UpsertIssueSyncBindingParams{ProjectID: project.ID, Provider: "github", SourceKey: "github:example", RemoteID: "example", DisplayName: "Example", Config: jsontext.Value(`{"status_sync":"two-way"}`), IntervalSeconds: 60}
	sibling, err := store.UpsertIssueSyncBinding(ctx, siblingParams)
	require.NoError(t, err)
	_, claimed, err := store.ClaimIssueSyncBinding(ctx, origin.ID, origin.Provider, base.Add(time.Hour), base)
	require.NoError(t, err)
	require.True(t, claimed)
	guard := db.IssueSyncImportGuard{BindingID: origin.ID, Provider: origin.Provider, StartedAt: base.Add(time.Hour)}
	item := db.ImportItem{ExternalID: "item", Title: "Example task", Author: "notion-sync", Status: "open", CreatedAt: base, UpdatedAt: base}
	_, _, err = store.ImportBatch(ctx, db.ImportBatchParams{ProjectID: project.ID, Source: origin.SourceKey, Actor: "notion-sync", IssueSyncGuard: &guard, Items: []db.ImportItem{item}})
	require.NoError(t, err)
	mapping, err := store.ImportMappingBySource(ctx, project.ID, origin.SourceKey, "issue", item.ExternalID)
	require.NoError(t, err)
	_, _, _, err = store.CloseIssue(ctx, *mapping.IssueID, "wontfix", "worker", "", nil)
	require.NoError(t, err)
	linked, err := store.UpsertImportMapping(ctx, db.ImportMappingParams{ProjectID: project.ID, Source: sibling.SourceKey, ExternalID: "item", ObjectType: "issue", IssueID: mapping.IssueID})
	require.NoError(t, err)
	originParams.Config = jsontext.Value(`{"status_sync":"two-way"}`)
	_, err = store.UpsertIssueSyncBinding(ctx, originParams)
	require.NoError(t, err)
	issue, err := store.IssueByID(ctx, *mapping.IssueID)
	require.NoError(t, err)
	raw := "closed-option"
	changed, events, err := store.(db.IssueStatusWriter).ObserveIssueStatus(ctx, db.IssueStatusObservationParams{Guard: guard, MappingID: mapping.ID, ExternalID: mapping.ExternalID, IssueUID: issue.UID, Observation: db.IssueStatusObservation{Raw: &raw, Version: base.Add(time.Minute)}, Status: "closed"})
	require.NoError(t, err)
	require.False(t, changed)
	require.Len(t, events, 1, "known source transition reaches a sibling despite matching native status")
	require.Equal(t, events[0].UID, issueStatusPendingUID(t, store, linked.ID))
	return nil
}

func checkStatusOptInReadPreservesSiblingIntent(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "example-opt-in-intent")
	require.NoError(t, err)
	base := time.Date(2020, 9, 1, 10, 0, 0, 0, time.UTC)
	originParams := db.UpsertIssueSyncBindingParams{ProjectID: project.ID, Provider: "notion", SourceKey: "notion:example", RemoteID: "example", DisplayName: "Example", Config: jsontext.Value(`{"status_sync":"one-way"}`), IntervalSeconds: 60}
	origin, err := store.UpsertIssueSyncBinding(ctx, originParams)
	require.NoError(t, err)
	sibling, err := store.UpsertIssueSyncBinding(ctx, db.UpsertIssueSyncBindingParams{ProjectID: project.ID, Provider: "github", SourceKey: "github:example", RemoteID: "example", DisplayName: "Example", Config: jsontext.Value(`{"status_sync":"two-way"}`), IntervalSeconds: 60})
	require.NoError(t, err)
	_, claimed, err := store.ClaimIssueSyncBinding(ctx, origin.ID, origin.Provider, base.Add(time.Hour), base)
	require.NoError(t, err)
	require.True(t, claimed)
	guard := db.IssueSyncImportGuard{BindingID: origin.ID, Provider: origin.Provider, StartedAt: base.Add(time.Hour)}
	item := db.ImportItem{ExternalID: "item", Title: "Example task", Author: "notion-sync", Status: "open", CreatedAt: base, UpdatedAt: base}
	raw := "open-option"
	_, _, err = store.ImportBatch(ctx, db.ImportBatchParams{ProjectID: project.ID, Source: origin.SourceKey, Actor: "notion-sync", IssueSyncGuard: &guard, Items: []db.ImportItem{item}, ImportStatusObservations: map[string]db.IssueStatusObservation{"item": {Raw: &raw, Version: base}}})
	require.NoError(t, err)
	mapping, err := store.ImportMappingBySource(ctx, project.ID, origin.SourceKey, "issue", item.ExternalID)
	require.NoError(t, err)
	linked, err := store.UpsertImportMapping(ctx, db.ImportMappingParams{ProjectID: project.ID, Source: sibling.SourceKey, ExternalID: "item", ObjectType: "issue", IssueID: mapping.IssueID})
	require.NoError(t, err)
	_, closed, changed, err := store.CloseIssueWithEvents(ctx, *mapping.IssueID, "wontfix", "worker", "", nil)
	require.NoError(t, err)
	require.True(t, changed)
	require.Len(t, closed, 1)
	require.Equal(t, closed[0].UID, issueStatusPendingUID(t, store, linked.ID))
	originParams.Config = jsontext.Value(`{"status_sync":"two-way"}`)
	_, err = store.UpsertIssueSyncBinding(ctx, originParams)
	require.NoError(t, err)
	issue, err := store.IssueByID(ctx, *mapping.IssueID)
	require.NoError(t, err)
	observation := db.IssueStatusObservationParams{Guard: guard, MappingID: mapping.ID, ExternalID: item.ExternalID, IssueUID: issue.UID, Observation: db.IssueStatusObservation{Raw: &raw, Version: base.Add(-time.Minute)}, Status: "open"}
	writer := store.(db.IssueStatusWriter)
	changed, events, err := writer.ObserveIssueStatus(ctx, observation)
	require.NoError(t, err)
	require.False(t, changed)
	require.Empty(t, events)
	observation.Observation.Version = base.Add(time.Minute)
	changed, events, err = writer.ObserveIssueStatus(ctx, observation)
	require.NoError(t, err)
	require.True(t, changed)
	require.Len(t, events, 1)
	require.Equal(t, closed[0].UID, issueStatusPendingUID(t, store, linked.ID))
	changed, events, err = writer.ObserveIssueStatus(ctx, observation)
	require.NoError(t, err)
	require.False(t, changed)
	require.Empty(t, events)
	return nil
}

func checkStatusOptInOppositeBaselinesSettle(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "example-opt-in-opposites")
	require.NoError(t, err)
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Example task", Author: "worker"})
	require.NoError(t, err)
	base := time.Date(2020, 9, 1, 10, 0, 0, 0, time.UTC)
	var observations []db.IssueStatusObservationParams
	for i, provider := range []string{"notion", "github"} {
		params := db.UpsertIssueSyncBindingParams{ProjectID: project.ID, Provider: provider, SourceKey: provider + ":example", RemoteID: "example", DisplayName: "Example", Config: jsontext.Value(`{"status_sync":"one-way"}`), IntervalSeconds: 60}
		binding, err := store.UpsertIssueSyncBinding(ctx, params)
		require.NoError(t, err)
		mapping, err := store.UpsertImportMapping(ctx, db.ImportMappingParams{ProjectID: project.ID, Source: binding.SourceKey, ExternalID: "item", ObjectType: "issue", IssueID: &issue.ID})
		require.NoError(t, err)
		status := []string{"open", "closed"}[i]
		sqlStore := store.(interface {
			ExecContext(context.Context, string, ...any) (sql.Result, error)
		})
		_, err = sqlStore.ExecContext(ctx, `UPDATE import_mappings SET observed_effective_status=$1 WHERE id=$2`, status, mapping.ID)
		require.NoError(t, err)
		params.Config = jsontext.Value(`{"status_sync":"two-way"}`)
		_, err = store.UpsertIssueSyncBinding(ctx, params)
		require.NoError(t, err)
		_, claimed, err := store.ClaimIssueSyncBinding(ctx, binding.ID, binding.Provider, base.Add(time.Hour), base)
		require.NoError(t, err)
		require.True(t, claimed)
		observations = append(observations, db.IssueStatusObservationParams{Guard: db.IssueSyncImportGuard{BindingID: binding.ID, Provider: binding.Provider, StartedAt: base.Add(time.Hour)}, MappingID: mapping.ID, ExternalID: mapping.ExternalID, IssueUID: issue.UID, Observation: db.IssueStatusObservation{Raw: &status, Version: base}, Status: status})
	}
	writer := store.(db.IssueStatusWriter)
	for _, observation := range observations {
		_, _, err := writer.ObserveIssueStatus(ctx, observation)
		require.NoError(t, err)
	}
	for _, observation := range observations {
		changed, events, err := writer.ObserveIssueStatus(ctx, observation)
		require.NoError(t, err)
		require.False(t, changed)
		require.Empty(t, events)
	}
	current, err := store.IssueByID(ctx, issue.ID)
	require.NoError(t, err)
	require.Equal(t, "closed", current.Status)
	return nil
}

func checkStatusOptInAckAndModeCycles(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "example-opt-in-ack")
	require.NoError(t, err)
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Example task", Author: "worker"})
	require.NoError(t, err)
	params := db.UpsertIssueSyncBindingParams{ProjectID: project.ID, Provider: "notion", SourceKey: "notion:example", RemoteID: "example", DisplayName: "Example", Config: jsontext.Value(`{"status_sync":"one-way"}`), IntervalSeconds: 60}
	binding, err := store.UpsertIssueSyncBinding(ctx, params)
	require.NoError(t, err)
	mapping, err := store.UpsertImportMapping(ctx, db.ImportMappingParams{ProjectID: project.ID, Source: binding.SourceKey, ExternalID: "item", ObjectType: "issue", IssueID: &issue.ID})
	require.NoError(t, err)
	sqlStore := store.(interface {
		ExecContext(context.Context, string, ...any) (sql.Result, error)
	})
	_, err = sqlStore.ExecContext(ctx, `UPDATE import_mappings SET observed_effective_status='open' WHERE id=$1`, mapping.ID)
	require.NoError(t, err)
	params.Config = jsontext.Value(`{"status_sync":"two-way"}`)
	_, err = store.UpsertIssueSyncBinding(ctx, params)
	require.NoError(t, err)
	_, closeEvents, changed, err := store.CloseIssueWithEvents(ctx, issue.ID, "done", "worker", "", nil)
	require.NoError(t, err)
	require.True(t, changed)
	require.Len(t, closeEvents, 1)
	base := time.Now().UTC()
	_, claimed, err := store.ClaimIssueSyncBinding(ctx, binding.ID, binding.Provider, base, base.Add(-time.Hour))
	require.NoError(t, err)
	require.True(t, claimed)
	guard := db.IssueSyncImportGuard{BindingID: binding.ID, Provider: binding.Provider, StartedAt: base}
	writer, reader := store.(db.IssueStatusWriter), store.(db.IssueStatusReader)
	observation := db.IssueStatusObservationParams{Guard: guard, MappingID: mapping.ID, ExternalID: mapping.ExternalID, IssueUID: issue.UID, Observation: db.IssueStatusObservation{Raw: new("closed"), Version: base}, Status: "closed", ServicedEventUID: closeEvents[0].UID}
	changed, events, err := writer.ObserveIssueStatus(ctx, observation)
	require.NoError(t, err)
	require.False(t, changed)
	require.Empty(t, events)
	state, err := reader.IssueStatusMappingByID(ctx, guard, mapping.ID)
	require.NoError(t, err)
	require.False(t, state.State.InitialTwoWayRead)
	require.Equal(t, "closed", state.State.ObservedEffectiveStatus)
	params.Config = jsontext.Value(`{"status_sync":"one-way"}`)
	_, err = store.UpsertIssueSyncBinding(ctx, params)
	require.NoError(t, err)
	params.Config = jsontext.Value(`{"status_sync":"two-way"}`)
	_, err = store.UpsertIssueSyncBinding(ctx, params)
	require.NoError(t, err)
	state, err = reader.IssueStatusMappingByID(ctx, guard, mapping.ID)
	require.NoError(t, err)
	require.True(t, state.State.InitialTwoWayRead)
	require.Equal(t, "closed", state.State.ObservedEffectiveStatus)
	return nil
}
