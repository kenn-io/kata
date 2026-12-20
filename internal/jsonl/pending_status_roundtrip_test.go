package jsonl_test

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
	"go.kenn.io/kata/internal/jsonl"
)

func claimedLinearMapping(t *testing.T, store *sqlitestore.Store, projectID, issueID int64) db.IssueSyncImportGuard {
	t.Helper()
	ctx := t.Context()
	binding, err := store.UpsertIssueSyncBinding(ctx, db.UpsertIssueSyncBindingParams{ProjectID: projectID, Provider: "linear", SourceKey: "linear:00000000-0000-0000-0000-000000000001/00000000-0000-0000-0000-000000000002", RemoteID: "00000000-0000-0000-0000-000000000001/00000000-0000-0000-0000-000000000002", DisplayName: "Example", Config: []byte(`{"status_sync":"one-way"}`), IntervalSeconds: 60})
	require.NoError(t, err)
	_, err = store.UpsertImportMapping(ctx, db.ImportMappingParams{ProjectID: projectID, Source: binding.SourceKey, ExternalID: "item", ObjectType: "issue", IssueID: &issueID})
	require.NoError(t, err)
	now := time.Now().UTC()
	_, claimed, err := store.ClaimIssueSyncBinding(ctx, binding.ID, binding.Provider, now, now.Add(-time.Hour))
	require.NoError(t, err)
	require.True(t, claimed)
	return db.IssueSyncImportGuard{BindingID: binding.ID, Provider: binding.Provider, StartedAt: now}
}

func TestPendingInboundStatusTrustedCutover(t *testing.T) {
	ctx := t.Context()
	src := openImportTargetDB(t)
	p, err := src.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	issue, _, err := src.CreateIssue(ctx, db.CreateIssueParams{ProjectID: p.ID, Title: "task", Author: "worker"})
	require.NoError(t, err)
	binding, err := src.UpsertIssueSyncBinding(ctx, db.UpsertIssueSyncBindingParams{ProjectID: p.ID, Provider: "github", SourceKey: "github:example", RemoteID: "example", DisplayName: "Example", Config: []byte(`{"status_sync":"two-way"}`), IntervalSeconds: 60})
	require.NoError(t, err)
	mapping, err := src.UpsertImportMapping(ctx, db.ImportMappingParams{ProjectID: p.ID, Source: binding.SourceKey, ExternalID: "item", ObjectType: "issue", IssueID: &issue.ID})
	require.NoError(t, err)
	guard := claimedLinearMapping(t, src, p.ID, issue.ID)
	at := issue.UpdatedAt.Add(time.Minute)
	_, events, err := src.ImportBatch(ctx, db.ImportBatchParams{ProjectID: p.ID, Source: "linear:00000000-0000-0000-0000-000000000001/00000000-0000-0000-0000-000000000002", Actor: "linear-sync", IssueSyncGuard: &guard, Items: []db.ImportItem{{ExternalID: "item", Title: issue.Title, Author: "linear-sync", CreatedAt: issue.CreatedAt, UpdatedAt: at, Status: "closed", ClosedAt: &at}}})
	require.NoError(t, err)
	require.Len(t, events, 1)
	current, err := src.IssueByID(ctx, issue.ID)
	require.NoError(t, err)
	require.Equal(t, "closed", current.Status)
	var out bytes.Buffer
	require.NoError(t, jsonl.Export(ctx, src, &out, jsonl.ExportOptions{IncludeDeleted: true}))
	target := openImportTargetDB(t)
	require.NoError(t, jsonl.ImportWithOptions(ctx, bytes.NewReader(out.Bytes()), target, jsonl.ImportOptions{PreserveIssueSyncBindingEnabled: true}))
	now := time.Now().UTC()
	_, claimed, err := target.ClaimIssueSyncBinding(ctx, binding.ID, binding.Provider, now, now.Add(-time.Hour))
	require.NoError(t, err)
	require.True(t, claimed)
	state, err := target.IssueStatusMappingByID(ctx, db.IssueSyncImportGuard{BindingID: binding.ID, Provider: binding.Provider, StartedAt: now}, mapping.ID)
	require.NoError(t, err)
	require.Equal(t, events[0].UID, state.State.PendingEventUID)
	desired, ok := db.IssueStatusEventDesiredForSource(state.PendingEvent.Type, []byte(state.PendingEvent.Payload), binding.SourceKey)
	require.True(t, ok)
	require.Equal(t, "closed", desired)
	bad := strings.Replace(out.String(), `"status_sync_version":1`, `"status_sync_version":2`, 1)
	require.NotEqual(t, out.String(), bad)
	require.Error(t, jsonl.ImportWithOptions(ctx, strings.NewReader(bad), openImportTargetDB(t), jsonl.ImportOptions{PreserveIssueSyncBindingEnabled: true}))
}

func TestDeliveryOnlyStatusTrustedCutover(t *testing.T) {
	ctx := t.Context()
	src := openImportTargetDB(t)
	project, err := src.CreateProject(ctx, "example-delivery")
	require.NoError(t, err)
	issue, _, err := src.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "task", Author: "worker"})
	require.NoError(t, err)
	sibling, err := src.UpsertIssueSyncBinding(ctx, db.UpsertIssueSyncBindingParams{ProjectID: project.ID, Provider: "github", SourceKey: "github:example", RemoteID: "example", DisplayName: "Example", Config: []byte(`{"status_sync":"two-way"}`), IntervalSeconds: 60})
	require.NoError(t, err)
	mapping, err := src.UpsertImportMapping(ctx, db.ImportMappingParams{ProjectID: project.ID, Source: sibling.SourceKey, ExternalID: "issue", ObjectType: "issue", IssueID: &issue.ID})
	require.NoError(t, err)
	_, _, _, err = src.CloseIssue(ctx, issue.ID, "wontfix", "worker", "Completed task", nil)
	require.NoError(t, err)
	origin, err := src.UpsertIssueSyncBinding(ctx, db.UpsertIssueSyncBindingParams{ProjectID: project.ID, Provider: "notion", SourceKey: "notion:example", RemoteID: "example", DisplayName: "Example", Config: []byte(`{"status_sync":"two-way"}`), IntervalSeconds: 60})
	require.NoError(t, err)
	originMapping, err := src.UpsertImportMapping(ctx, db.ImportMappingParams{ProjectID: project.ID, Source: origin.SourceKey, ExternalID: "page", ObjectType: "issue", IssueID: &issue.ID})
	require.NoError(t, err)
	now := time.Now().UTC().Truncate(time.Millisecond)
	_, err = src.ExecContext(ctx, `UPDATE import_mappings SET observed_status='option',observed_status_at=?,observed_effective_status='open' WHERE id=?`, now.Format(time.RFC3339Nano), originMapping.ID)
	require.NoError(t, err)
	_, claimed, err := src.ClaimIssueSyncBinding(ctx, origin.ID, origin.Provider, now, now.Add(-time.Hour))
	require.NoError(t, err)
	require.True(t, claimed)
	changed, events, err := src.ObserveIssueStatus(ctx, db.IssueStatusObservationParams{Guard: db.IssueSyncImportGuard{BindingID: origin.ID, Provider: origin.Provider, StartedAt: now}, MappingID: originMapping.ID, ExternalID: originMapping.ExternalID, IssueUID: issue.UID, Observation: db.IssueStatusObservation{Raw: new("option"), Version: now}, Status: "closed"})
	require.NoError(t, err)
	require.False(t, changed)
	require.Len(t, events, 1)
	current, err := src.IssueByID(ctx, issue.ID)
	require.NoError(t, err)
	require.Equal(t, "closed", current.Status)
	var out bytes.Buffer
	require.NoError(t, jsonl.Export(ctx, src, &out, jsonl.ExportOptions{IncludeDeleted: true}))
	target := openImportTargetDB(t)
	require.NoError(t, jsonl.ImportWithOptions(ctx, bytes.NewReader(out.Bytes()), target, jsonl.ImportOptions{PreserveIssueSyncBindingEnabled: true}))
	_, claimed, err = target.ClaimIssueSyncBinding(ctx, sibling.ID, sibling.Provider, now, now.Add(-time.Hour))
	require.NoError(t, err)
	require.True(t, claimed)
	state, err := target.IssueStatusMappingByID(ctx, db.IssueSyncImportGuard{BindingID: sibling.ID, Provider: sibling.Provider, StartedAt: now}, mapping.ID)
	require.NoError(t, err)
	require.Equal(t, events[0].UID, state.State.PendingEventUID)
	desired, ok := db.IssueStatusEventDesiredForSource(state.PendingEvent.Type, []byte(state.PendingEvent.Payload), sibling.SourceKey)
	require.True(t, ok)
	require.Equal(t, "closed", desired)
	bad := strings.Replace(out.String(), `"observed_effective_status":"closed"`, `"observed_effective_status":"invalid"`, 1)
	require.NotEqual(t, out.String(), bad)
	require.Error(t, jsonl.ImportWithOptions(ctx, strings.NewReader(bad), openImportTargetDB(t), jsonl.ImportOptions{PreserveIssueSyncBindingEnabled: true}))
}
