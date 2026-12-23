package issueapi_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/hooks"
)

var _ hooks.Sink = (*daemontest.RecordingSink)(nil)

// TestHooks_ProjectAndIssueCreateEnqueueCommittedEvents exercises both create
// handlers and verifies hook delivery carries their persisted events.
func TestHooks_ProjectAndIssueCreateEnqueueCommittedEvents(t *testing.T) {
	sink := &daemontest.RecordingSink{}
	h := daemontest.NewServerWithGitWorkspace(t, "", daemontest.WithHooksSink(sink))
	ts := h.Ts.(*httptest.Server)

	resp, body := daemontest.PostJSON(t, ts, "/api/v1/projects", map[string]any{
		"name": "example-project", "actor": "user-a",
	})
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	var initialized struct {
		Project db.Project `json:"project"`
	}
	require.NoError(t, json.Unmarshal(body, &initialized))
	captured := sink.Snapshot()
	require.Len(t, captured, 1, "project creation should enqueue its committed event")
	assert.Equal(t, "project.created", captured[0].Type)
	assert.Equal(t, "user-a", captured[0].Actor)
	assert.Equal(t, initialized.Project.ID, captured[0].ProjectID)
	assert.NotZero(t, captured[0].ID)

	resp, body = daemontest.PostJSON(t, ts, daemontest.IssuesURL(initialized.Project.ID),
		map[string]any{"actor": "agent-1", "title": "first", "body": "details"})
	require.Equal(t, 200, resp.StatusCode, string(body))

	captured = sink.Snapshot()
	require.Len(t, captured, 2, "project and issue events should both be enqueued")
	assert.Equal(t, "issue.created", captured[1].Type)
	assert.Equal(t, "agent-1", captured[1].Actor)
	assert.NotZero(t, captured[1].ID, "captured event should carry the persisted row id")
}

func TestInitProjectDeliversCommittedEventWhenConfigWriteFails(t *testing.T) {
	sink := &daemontest.RecordingSink{}
	broadcaster := httpd.NewEventBroadcaster()
	subscription := broadcaster.Subscribe(httpd.SubFilter{})
	defer subscription.Unsub()
	h := daemontest.NewServerWithGitWorkspace(t, "", daemontest.WithHooksSink(sink), daemontest.WithBroadcaster(broadcaster))
	require.NoError(t, os.Mkdir(filepath.Join(h.Dir, ".kata.toml"), 0o700))

	response, body := daemontest.PostJSON(t, h.Ts.(*httptest.Server), "/api/v1/projects", map[string]any{
		"name": "example-project", "start_path": h.Dir, "actor": "user-a",
	})
	require.Equal(t, http.StatusInternalServerError, response.StatusCode, string(body))

	msg := daemontest.ReceiveMsg(t, subscription.Ch, time.Second, "project create before config failure")
	require.Equal(t, httpd.StreamKindEvent, msg.Kind)
	require.NotNil(t, msg.Event)
	assert.Equal(t, "project.created", msg.Event.Type)
	assert.Equal(t, "user-a", msg.Event.Actor)
	captured := sink.Snapshot()
	require.Len(t, captured, 1)
	assert.Equal(t, *msg.Event, captured[0])

	project, err := h.DB().ProjectByName(t.Context(), "example-project")
	require.NoError(t, err)
	persisted, err := h.DB().EventsAfter(t.Context(), db.EventsAfterParams{
		ProjectID: project.ID, Limit: 10,
	})
	require.NoError(t, err)
	require.Len(t, persisted, 1)
	assert.Equal(t, *msg.Event, persisted[0])
}

func TestInitProjectBroadcastsResetWhenAliasFailureCleansUpCreatedProject(t *testing.T) {
	database := daemontest.OpenTestDB(t)
	store := &attachAliasFailureStore{Storage: database.Db}
	sink := &daemontest.RecordingSink{}
	broadcaster := httpd.NewEventBroadcaster()
	subscription := broadcaster.Subscribe(httpd.SubFilter{})
	defer subscription.Unsub()
	server := daemontest.StartTestServer(t, httpd.Config{
		DB: store, StartedAt: database.Now, Hooks: sink, Broadcaster: broadcaster,
	})

	response, body := daemontest.PostJSON(t, server, "/api/v1/projects", map[string]any{
		"name": "example-project", "actor": "user-a",
		"alias": map[string]any{"identity": "example-project", "kind": "git"},
	})
	require.Equal(t, http.StatusInternalServerError, response.StatusCode, string(body))

	msg := daemontest.ReceiveMsg(t, subscription.Ch, time.Second, "project cleanup reset")
	assert.Equal(t, httpd.StreamKindReset, msg.Kind)
	assert.Positive(t, msg.ResetID)
	assert.Empty(t, sink.Snapshot())
	_, err := database.Db.ProjectByName(t.Context(), "example-project")
	assert.ErrorIs(t, err, db.ErrNotFound)
	resetID, err := database.Db.PurgeResetCheck(t.Context(), 0, 0)
	require.NoError(t, err)
	assert.Equal(t, resetID, msg.ResetID)
}

func TestRenameProjectDeliversCommittedEventWhenAliasReadFails(t *testing.T) {
	database := daemontest.OpenTestDB(t)
	project, err := database.Db.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	store := &projectAliasesFailureStore{Storage: database.Db}
	sink := &daemontest.RecordingSink{}
	broadcaster := httpd.NewEventBroadcaster()
	subscription := broadcaster.Subscribe(httpd.SubFilter{})
	defer subscription.Unsub()
	server := daemontest.StartTestServer(t, httpd.Config{
		DB: store, StartedAt: database.Now, Hooks: sink, Broadcaster: broadcaster,
	})

	response, body := daemontest.PatchJSON(t, server, fmt.Sprintf("/api/v1/projects/%d", project.ID), map[string]any{
		"name": "renamed-project", "actor": "user-a",
	})
	require.Equal(t, http.StatusInternalServerError, response.StatusCode, string(body))

	msg := daemontest.ReceiveMsg(t, subscription.Ch, time.Second, "project rename before alias read failure")
	require.Equal(t, httpd.StreamKindEvent, msg.Kind)
	require.NotNil(t, msg.Event)
	assert.Equal(t, "project.renamed", msg.Event.Type)
	assert.Equal(t, "user-a", msg.Event.Actor)
	captured := sink.Snapshot()
	require.Len(t, captured, 1)
	assert.Equal(t, *msg.Event, captured[0])

	persisted, err := database.Db.EventsAfter(t.Context(), db.EventsAfterParams{
		ProjectID: project.ID, Limit: 10,
	})
	require.NoError(t, err)
	require.Len(t, persisted, 2)
	assert.Equal(t, *msg.Event, persisted[1])
}

func TestFederationReplicaDeliversCreatedEventWhenCredentialWriteFails(t *testing.T) {
	database := daemontest.OpenTestDB(t)
	credentials := daemontest.NewReplicaCredentialStore()
	credentials.StoreErr = errors.New("forced credential write failure")
	sink := &daemontest.RecordingSink{}
	broadcaster := httpd.NewEventBroadcaster()
	subscription := broadcaster.Subscribe(httpd.SubFilter{})
	defer subscription.Unsub()
	server := daemontest.StartTestServer(t, httpd.Config{
		DB: database.Db, StartedAt: database.Now, FederationCredentials: credentials,
		Hooks: sink, Broadcaster: broadcaster,
	})

	response, body := daemontest.PostJSON(t, server, "/api/v1/federation/replicas", map[string]any{
		"hub_url": "https://hub.example", "hub_project_id": 42,
		"hub_project_uid": daemontest.ReplicaHubProjectUID, "project_name": "example-project",
		"replay_horizon_event_id": 9, "actor": "user-a", "token": "example-token",
		"capabilities": "pull", "push_enabled": false,
	})
	require.Equal(t, http.StatusInternalServerError, response.StatusCode, string(body))

	msg := daemontest.ReceiveMsg(t, subscription.Ch, time.Second, "replica create before credential failure")
	require.Equal(t, httpd.StreamKindEvent, msg.Kind)
	require.NotNil(t, msg.Event)
	assert.Equal(t, "project.created", msg.Event.Type)
	assert.Equal(t, "user-a", msg.Event.Actor)
	captured := sink.Snapshot()
	require.Len(t, captured, 1)
	assert.Equal(t, *msg.Event, captured[0])

	project, err := database.Db.ProjectByUID(t.Context(), daemontest.ReplicaHubProjectUID)
	require.NoError(t, err)
	persisted, err := database.Db.EventsAfter(t.Context(), db.EventsAfterParams{
		ProjectID: project.ID, Limit: 10,
	})
	require.NoError(t, err)
	require.Len(t, persisted, 1)
	assert.Equal(t, *msg.Event, persisted[0])
}

type attachAliasFailureStore struct {
	db.Storage
}

func (*attachAliasFailureStore) AttachAlias(
	context.Context, int64, string, string,
) (db.ProjectAlias, error) {
	return db.ProjectAlias{}, errors.New("forced alias attachment failure")
}

type projectAliasesFailureStore struct {
	db.Storage
}

func (*projectAliasesFailureStore) ProjectAliases(context.Context, int64) ([]db.ProjectAlias, error) {
	return nil, errors.New("forced alias read failure")
}

func TestRecurrenceMutationsBroadcastAndEnqueueCommittedEvents(t *testing.T) {
	sink := &daemontest.RecordingSink{}
	broadcaster := httpd.NewEventBroadcaster()
	h, projectID := daemontest.BootstrapProject(t, daemontest.WithHooksSink(sink), daemontest.WithBroadcaster(broadcaster))
	ts := h.Ts.(*httptest.Server)
	subscription := broadcaster.Subscribe(httpd.SubFilter{ProjectID: projectID})
	defer subscription.Unsub()
	path := fmt.Sprintf("/api/v1/projects/%d/recurrences", projectID)

	response, body := daemontest.PostJSON(t, ts, path, map[string]any{
		"actor": "user-a", "rrule": "FREQ=WEEKLY", "dtstart": "2026-08-03",
		"timezone": "UTC", "template": map[string]any{"title": "Weekly review"},
	})
	require.Equal(t, http.StatusCreated, response.StatusCode, string(body))
	var created struct {
		Recurrence db.Recurrence `json:"recurrence"`
	}
	require.NoError(t, json.Unmarshal(body, &created))
	createdMsg := daemontest.ReceiveMsg(t, subscription.Ch, time.Second, "recurrence create")
	require.NotNil(t, createdMsg.Event)
	assert.Equal(t, "recurrence.created", createdMsg.Event.Type)

	recurrencePath := path + "/" + created.Recurrence.UID
	response, body = daemontest.DoReq(t, ts, http.MethodPatch, recurrencePath,
		map[string]any{"actor": "user-a", "template": map[string]any{"title": "Updated review"}},
		map[string]string{"If-Match": `"rev-1"`})
	require.Equal(t, http.StatusOK, response.StatusCode, string(body))
	updatedMsg := daemontest.ReceiveMsg(t, subscription.Ch, time.Second, "recurrence update")
	require.NotNil(t, updatedMsg.Event)
	assert.Equal(t, "recurrence.updated", updatedMsg.Event.Type)

	response, body = daemontest.DoReq(t, ts, http.MethodDelete, recurrencePath+"?actor=user-a", nil,
		map[string]string{"If-Match": `"rev-2"`})
	require.Equal(t, http.StatusNoContent, response.StatusCode, string(body))
	deletedMsg := daemontest.ReceiveMsg(t, subscription.Ch, time.Second, "recurrence delete")
	require.NotNil(t, deletedMsg.Event)
	assert.Equal(t, "recurrence.deleted", deletedMsg.Event.Type)

	events := sink.Snapshot()
	require.Len(t, events, 3)
	assert.Equal(t, []string{"recurrence.created", "recurrence.updated", "recurrence.deleted"},
		[]string{events[0].Type, events[1].Type, events[2].Type})
	assert.Equal(t, []int64{createdMsg.Event.ID, updatedMsg.Event.ID, deletedMsg.Event.ID},
		[]int64{events[0].ID, events[1].ID, events[2].ID})
}
