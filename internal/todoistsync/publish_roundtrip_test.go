package todoistsync

import (
	"encoding/json/v2"
	"net/http"
	"strings"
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

	store, b, f := newRunnerFixture(t, "one-way")
	f.row.Priority = 1
	f.server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/sync" {
			creates++
			command := readItemAdd(t, r)
			f.row.Content = command.Args["content"].(string)
			// Todoist moves "@name" from the content to the labels unless told not to.
			if command.Args["auto_parse_labels"] != false {
				f.row.Content = strings.ReplaceAll(f.row.Content, "@maria ", "")
			}
			require.NoError(t, json.MarshalWrite(w, command.created(f.row.ID)))
			return
		}
		f.serve(w, r)
	})
	adapter := NewAdapter(store, f.client())

	native, _, err := store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: b.ProjectID, Title: "Ask @maria about invoices", Body: "Body", Author: "worker", Priority: new(int64(1)), Owner: new("alice")})
	require.NoError(t, err)
	now := time.Now().UTC()
	publisher := issuesync.NewPublisher(issuesync.PublisherConfig{Store: store, Adapter: adapter, Clock: func() time.Time { return now }})
	request := issuesync.PublishRequest{ProjectID: b.ProjectID, IssueID: native.ID, Provider: "todoist", Actor: "worker"}
	_, err = publisher.Publish(t.Context(), request)
	require.NoError(t, err)
	require.Equal(t, 1, creates)
	saved, err := store.IssueSyncBindingByID(t.Context(), b.ID)
	require.NoError(t, err)
	require.JSONEq(t, string(b.Config), string(saved.Config))

	runner := f.runner(store)
	f.mu.Lock()
	f.now = now.Add(time.Minute)
	f.row.Description = "Body with an upstream edit"
	f.row.UpdatedAt = now.Add(30 * time.Second)
	f.mu.Unlock()
	_, err = runner.RunOnce(t.Context(), b.ID)
	require.NoError(t, err)
	imported, err := store.IssueByID(t.Context(), native.ID)
	require.NoError(t, err)
	require.Contains(t, imported.Title, "Ask @maria about invoices", "publishing must not lose words of the title")

	f.mu.Lock()
	f.now = now.Add(2 * time.Minute)
	f.row.Content = "Upstream edit"
	f.row.UpdatedAt = now.Add(time.Minute)
	f.mu.Unlock()

	result, err := runner.RunOnce(t.Context(), b.ID)
	require.NoError(t, err)
	require.Zero(t, result.Import.Created)
	mapping, err := store.ImportMappingBySource(t.Context(), b.ProjectID, b.SourceKey, "issue", "task:"+f.row.ID)
	require.NoError(t, err)
	require.Equal(t, native.ID, *mapping.IssueID)
	updated, err := store.IssueByID(t.Context(), native.ID)
	require.NoError(t, err)
	require.Equal(t, native.UID, updated.UID)
	require.Contains(t, updated.Title, "Upstream edit")
	require.Equal(t, native.Priority, updated.Priority)
	require.Equal(t, native.Owner, updated.Owner)
}

// Contract: a title or body edited in Kata while the create is in flight stays
// until Todoist changes the task. Todoist can report no update time for a new
// task, so the task's fallback time must not carry it past that edit.
func TestPublishKeepsInFlightEditWhenTodoistReportsNoUpdateTime(t *testing.T) {
	ctx := t.Context()
	store, b, f := newRunnerFixture(t, "one-way")
	f.nullFields = []string{"updated_at"}
	native, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: b.ProjectID, Title: "Native", Body: "Body", Author: "worker"})
	require.NoError(t, err)
	f.server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/sync" {
			f.serve(w, r)
			return
		}
		command := readItemAdd(t, r)
		// The edit lands after the request left and before Todoist created the task.
		_, _, _, err := store.EditIssue(ctx, db.EditIssueParams{IssueID: native.ID, Title: new("Edited in Kata"), Actor: "worker"})
		require.NoError(t, err)
		f.mu.Lock()
		f.row.AddedAt = time.Now().UTC().Add(time.Second)
		f.row.UpdatedAt = f.row.AddedAt
		f.mu.Unlock()
		require.NoError(t, json.MarshalWrite(w, command.created(f.row.ID)))
	})
	publisher := issuesync.NewPublisher(issuesync.PublisherConfig{Store: store, Adapter: NewAdapter(store, f.client())})
	_, err = publisher.Publish(ctx, issuesync.PublishRequest{ProjectID: b.ProjectID, IssueID: native.ID, Provider: "todoist", Actor: "worker"})
	require.NoError(t, err)

	sync := func() db.Issue {
		f.mu.Lock()
		f.now = f.row.AddedAt.Add(2 * time.Minute)
		f.mu.Unlock()
		result, err := f.runner(store).RunOnce(ctx, b.ID)
		require.NoError(t, err)
		require.Zero(t, result.Import.Created)
		issue, err := store.IssueByID(ctx, native.ID)
		require.NoError(t, err)
		return issue
	}
	require.Equal(t, "Edited in Kata", sync().Title, "the unchanged task must not replace the newer Kata title")

	f.mu.Lock()
	f.nullFields = nil
	f.row.Content = "Upstream edit"
	f.row.UpdatedAt = f.row.AddedAt.Add(time.Minute)
	f.mu.Unlock()
	require.Contains(t, sync().Title, "Upstream edit", "a later Todoist edit takes the title back")
}
