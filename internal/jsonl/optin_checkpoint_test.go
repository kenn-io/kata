package jsonl_test

import (
	"bytes"
	"database/sql"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/jsonl"
)

func TestOptInCheckpointTrustedCutover(t *testing.T) {
	ctx := t.Context()
	source := openImportTargetDB(t)
	project, err := source.CreateProject(ctx, "example-opt-in")
	require.NoError(t, err)
	issue, _, err := source.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Example task", Author: "worker"})
	require.NoError(t, err)
	params := db.UpsertIssueSyncBindingParams{ProjectID: project.ID, Provider: "notion", SourceKey: "notion:example", RemoteID: "example", DisplayName: "Example", Config: []byte(`{"status_sync":"one-way"}`), IntervalSeconds: 60}
	binding, err := source.UpsertIssueSyncBinding(ctx, params)
	require.NoError(t, err)
	mapping, err := source.UpsertImportMapping(ctx, db.ImportMappingParams{ProjectID: project.ID, Source: binding.SourceKey, ExternalID: "item", ObjectType: "issue", IssueID: &issue.ID})
	require.NoError(t, err)
	_, err = source.ExecContext(ctx, `UPDATE import_mappings SET observed_effective_status='open' WHERE id=?`, mapping.ID)
	require.NoError(t, err)
	_, _, _, err = source.CloseIssue(ctx, issue.ID, "wontfix", "worker", "", nil)
	require.NoError(t, err)
	params.Config = []byte(`{"status_sync":"two-way"}`)
	_, err = source.UpsertIssueSyncBinding(ctx, params)
	require.NoError(t, err)
	var exported bytes.Buffer
	require.NoError(t, jsonl.Export(ctx, source, &exported, jsonl.ExportOptions{IncludeDeleted: true}))
	for _, trusted := range []bool{false, true} {
		target := openImportTargetDB(t)
		require.NoError(t, jsonl.ImportWithOptions(ctx, bytes.NewReader(exported.Bytes()), target, jsonl.ImportOptions{PreserveIssueSyncBindingEnabled: trusted}))
		var effective sql.NullString
		require.NoError(t, target.QueryRowContext(ctx, `SELECT observed_effective_status FROM import_mappings WHERE id=?`, mapping.ID).Scan(&effective))
		if !trusted {
			require.False(t, effective.Valid)
			continue
		}
		require.Equal(t, sql.NullString{String: "opt-in-open", Valid: true}, effective)
		now := time.Now().UTC()
		_, claimed, err := target.ClaimIssueSyncBinding(ctx, binding.ID, binding.Provider, now, now.Add(-time.Hour))
		require.NoError(t, err)
		require.True(t, claimed)
		changed, _, err := target.ObserveIssueStatus(ctx, db.IssueStatusObservationParams{Guard: db.IssueSyncImportGuard{BindingID: binding.ID, Provider: binding.Provider, StartedAt: now}, MappingID: mapping.ID, ExternalID: mapping.ExternalID, IssueUID: issue.UID, Observation: db.IssueStatusObservation{Raw: new("open"), Version: now}, Status: "open"})
		require.NoError(t, err)
		require.True(t, changed)
		var after bytes.Buffer
		require.NoError(t, jsonl.Export(ctx, target, &after, jsonl.ExportOptions{IncludeDeleted: true}))
		replayed := openImportTargetDB(t)
		require.NoError(t, jsonl.ImportWithOptions(ctx, bytes.NewReader(after.Bytes()), replayed, jsonl.ImportOptions{PreserveIssueSyncBindingEnabled: true}))
		require.NoError(t, replayed.QueryRowContext(ctx, `SELECT observed_effective_status FROM import_mappings WHERE id=?`, mapping.ID).Scan(&effective))
		require.Equal(t, sql.NullString{String: "open", Valid: true}, effective)
	}
}
