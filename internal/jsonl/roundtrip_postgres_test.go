package jsonl_test

import (
	"bufio"
	"bytes"
	"encoding/json"
	"testing"

	"go.kenn.io/kata/internal/db/pgstore/pgstoretest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/pgstore"
	"go.kenn.io/kata/internal/jsonl"
)

func TestRoundtripRichDatabaseAcrossPostgres(t *testing.T) {
	if testing.Short() {
		t.Skip("requires postgres testcontainer")
	}
	ctx := t.Context()
	fixture := buildRichJSONLFixture(t)
	sourceJSONL := exportToBuffer(ctx, t, fixture.DB)

	dsn, cleanup := pgstoretest.NewDatabase(t, ctx)
	t.Cleanup(cleanup)
	postgresStore, err := pgstore.Open(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, postgresStore.Close()) })
	require.NoError(t, jsonl.Import(ctx, bytes.NewReader(sourceJSONL.Bytes()), postgresStore))
	assertRichTeammateValues(t, postgresStore, fixture.TeammateIssueUID)

	var postgresJSONL bytes.Buffer
	require.NoError(t, jsonl.Export(ctx, postgresStore, &postgresJSONL,
		jsonl.ExportOptions{IncludeDeleted: true}))
	assert.Equal(t, replayWireRecordsWithoutSequences(t, sourceJSONL.Bytes()),
		replayWireRecordsWithoutSequences(t, postgresJSONL.Bytes()))

	roundTripped := openImportTargetDB(t)
	require.NoError(t, jsonl.Import(ctx, bytes.NewReader(postgresJSONL.Bytes()), roundTripped))
	assertRichTeammateValues(t, roundTripped, fixture.TeammateIssueUID)
	assertRoundtripTableCounts(t, fixture.DB, roundTripped)
	assertSearchResultsMatch(t, fixture.DB, roundTripped, fixture.Project.ID, "orchid")
	assertSearchResultsMatch(t, fixture.DB, roundTripped, fixture.Project.ID, "watermelon")
	assertSearchResultsMatch(t, fixture.DB, roundTripped, fixture.Project.ID, "soft")
}

func assertRichTeammateValues(t *testing.T, store db.Storage, issueUID string) {
	t.Helper()
	issue, err := store.IssueByUID(t.Context(), issueUID, db.IncludeDeletedNo)
	require.NoError(t, err)
	assert.JSONEq(t, `{"teammate":"teammate-1"}`, string(issue.Metadata))
	comments, err := store.CommentsByIssue(t.Context(), issue.ID)
	require.NoError(t, err)
	require.Len(t, comments, 1)
	assert.Equal(t, "reviewer-7", comments[0].Teammate)
}

func replayWireRecordsWithoutSequences(t *testing.T, data []byte) []string {
	t.Helper()
	scanner := bufio.NewScanner(bytes.NewReader(data))
	scanner.Buffer(make([]byte, 64*1024), 16*1024*1024)
	var records []string
	for scanner.Scan() {
		line := append([]byte(nil), scanner.Bytes()...)
		var envelope struct {
			Kind string `json:"kind"`
		}
		require.NoError(t, json.Unmarshal(line, &envelope))
		if envelope.Kind != db.ImportKindSQLiteSequence {
			records = append(records, string(line))
		}
	}
	require.NoError(t, scanner.Err())
	return records
}

// Two sources of one provider keep their IDs and status rows through export
// and restore on both stores.
func TestIssueSyncSameProviderSourcesRoundTripAcrossPostgres(t *testing.T) {
	if testing.Short() {
		t.Skip("requires postgres testcontainer")
	}
	ctx := t.Context()
	source := openExportTestDB(t)
	project, err := source.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	var bindings []db.IssueSyncBinding
	for i, name := range []string{"api", "web"} {
		binding, err := source.UpsertIssueSyncBinding(ctx, db.UpsertIssueSyncBindingParams{
			ProjectID: project.ID, Provider: "github", SourceKey: "github:R_" + name, RemoteID: "R_" + name,
			DisplayName: "example-org/" + name, Config: []byte(`{"host":"github.com","owner":"example-org","repo":"` + name + `"}`),
			IntervalSeconds: 300 * (i + 1), AddSource: i > 0,
		})
		require.NoError(t, err)
		_, err = source.ExecContext(ctx, `UPDATE issue_sync_status SET last_created=? WHERE binding_id=?`, i+2, binding.ID)
		require.NoError(t, err)
		bindings = append(bindings, binding)
	}
	assertSources := func(t *testing.T, store db.Storage) {
		t.Helper()
		got, err := store.IssueSyncBindingsByProjectProvider(ctx, project.ID, "github")
		require.NoError(t, err)
		require.Len(t, got, 2)
		for i, binding := range bindings {
			assert.Equal(t, binding.ID, got[i].ID)
			assert.Equal(t, binding.SourceKey, got[i].SourceKey)
			assert.Equal(t, binding.IntervalSeconds, got[i].IntervalSeconds)
			status, err := store.IssueSyncStatusByBinding(ctx, binding.ID)
			require.NoError(t, err)
			assert.Equal(t, i+2, status.LastCreated)
		}
	}

	exported := exportToBuffer(ctx, t, source)
	dsn, cleanup := pgstoretest.NewDatabase(t, ctx)
	t.Cleanup(cleanup)
	postgresStore, err := pgstore.Open(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, postgresStore.Close()) })
	require.NoError(t, jsonl.Import(ctx, bytes.NewReader(exported.Bytes()), postgresStore))
	assertSources(t, postgresStore)

	var postgresJSONL bytes.Buffer
	require.NoError(t, jsonl.Export(ctx, postgresStore, &postgresJSONL, jsonl.ExportOptions{}))
	restored := openImportTargetDB(t)
	require.NoError(t, jsonl.Import(ctx, bytes.NewReader(postgresJSONL.Bytes()), restored))
	assertSources(t, restored)
}
