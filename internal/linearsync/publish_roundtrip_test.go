package linearsync

import (
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/issuesync"
)

// Contract: publication hands ownership to ordinary import
// without allocating another local issue or changing the configured status mode.
func TestPublishRoundTrip(t *testing.T) {
	creates := 0

	store := adapterStore(t)
	cfg := testConfig()
	b := adapterBinding(t, store, cfg)
	client := mockClient(t, publishLinearTransport(t, func(map[string]any) (*http.Response, error) {
		creates++
		return dataResponse(map[string]any{"issueCreate": map[string]any{"success": true, "issue": wireIssue()}}), nil
	}, wireIssue))
	adapter := NewAdapter(store, client)

	native, _, err := store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: b.ProjectID, Title: "Native", Body: "Body", Author: "worker", Priority: new(int64(1)), Owner: new("alice")})
	require.NoError(t, err)
	now := time.Now().UTC()
	publisher := issuesync.NewPublisher(issuesync.PublisherConfig{Store: store, Adapter: adapter, Clock: func() time.Time { return now }})
	request := issuesync.PublishRequest{ProjectID: b.ProjectID, IssueID: native.ID, Provider: "linear", Actor: "worker"}
	_, err = publisher.Publish(t.Context(), request)
	require.NoError(t, err)
	require.Equal(t, 1, creates)
	saved, err := store.IssueSyncBindingByProject(t.Context(), b.ProjectID)
	require.NoError(t, err)
	require.JSONEq(t, string(b.Config), string(saved.Config))

	source := newSource()
	source.items[0].Priority = 0
	source.items[0].Title = "Upstream edit"
	source.items[0].UpdatedAt = now.Add(time.Minute)
	runner := NewRunner(RunnerConfig{Store: store, Fetcher: source, Clock: func() time.Time { return now.Add(2 * time.Minute) }})

	result, err := runner.RunOnce(t.Context(), b.ID)
	require.NoError(t, err)
	require.Zero(t, result.Import.Created)
	mapping, err := store.ImportMappingBySource(t.Context(), b.ProjectID, b.SourceKey, "issue", "issue:"+issueID)
	require.NoError(t, err)
	require.Equal(t, native.ID, *mapping.IssueID)
	updated, err := store.IssueByID(t.Context(), native.ID)
	require.NoError(t, err)
	require.Equal(t, native.UID, updated.UID)
	require.Contains(t, updated.Title, "Upstream edit")
	require.Equal(t, native.Priority, updated.Priority)
	require.Equal(t, native.Owner, updated.Owner)
}
