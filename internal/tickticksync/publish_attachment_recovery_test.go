package tickticksync

import (
	"context"
	"encoding/json/v2"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/issuesync"
)

type failPublicationAttachStore struct {
	db.Storage
	db.IssuePublicationStore
}

func (s *failPublicationAttachStore) AttachIssuePublication(context.Context, db.IssuePublicationAttach) (db.ImportMapping, []db.Event, error) {
	return db.ImportMapping{}, nil, errors.New("injected attachment failure")
}

func TestPublishTickTickRemoteEditAfterFailedAttachment(t *testing.T) {
	store, binding := adapterDB(t)
	issue, _, err := store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: binding.ProjectID, Title: "Native", Body: "Original body", Author: "worker"})
	require.NoError(t, err)
	now := time.Now().UTC().Truncate(time.Millisecond)
	task := Task{ID: "task-1", ProjectID: "project-1", Title: issue.Title, Content: issue.Body, Status: new(0), Kind: "TEXT"}
	creates := 0
	client, clientNow := testClient(t, func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/open/v1/project/project-1":
			return reply(200, `{"id":"project-1","kind":"TASK","permission":"write"}`), nil
		case "/open/v1/task":
			creates++
			fallthrough
		case "/open/v1/project/project-1/task/task-1":
			raw, e := json.Marshal(task)
			require.NoError(t, e)
			return reply(200, string(raw)), nil
		default:
			return reply(404, `{}`), nil
		}
	})
	*clientNow = now
	adapter := NewAdapter(store, client)
	failingStore := &failPublicationAttachStore{Storage: store, IssuePublicationStore: store}
	publisher := issuesync.NewPublisher(issuesync.PublisherConfig{Store: failingStore, Adapter: adapter, Clock: func() time.Time { return now }})
	req := issuesync.PublishRequest{ProjectID: binding.ProjectID, IssueID: issue.ID, Provider: "ticktick", Actor: "worker"}
	_, err = publisher.Publish(t.Context(), req)
	require.ErrorContains(t, err, "publication_attachment_failed")
	pending, err := store.PendingIssuePublication(t.Context(), binding.ProjectID)
	require.NoError(t, err)
	require.NotNil(t, pending.Remote.ContentBaseline)
	task.Title, task.Content = "Remote title", "Remote body"
	now = now.Add(31 * time.Minute)
	*clientNow = now
	publisher = issuesync.NewPublisher(issuesync.PublisherConfig{Store: store, Adapter: adapter, Clock: func() time.Time { return now }})
	result, err := publisher.Publish(t.Context(), req)
	require.NoError(t, err)
	require.Equal(t, "recovered", result.Result)
	source := sourceData()
	source.data.Tasks = []Task{task}
	now = now.Add(time.Minute)
	runner := NewRunner(RunnerConfig{Store: store, Fetcher: source, Clock: func() time.Time { return now }})
	_, err = runner.RunOnce(t.Context(), binding.ID)
	require.NoError(t, err)
	after := mappedIssue(t, store, binding, task.ID)
	require.Equal(t, issue.UID, after.UID)
	require.Equal(t, task.Title, after.Title)
	require.Contains(t, after.Body, task.Content)
	require.Equal(t, 1, creates)
}
