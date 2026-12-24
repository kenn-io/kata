package issueapi_test

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/daemon/sweep"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/notification"
	"go.kenn.io/kata/internal/testenv"
)

func TestDueNotificationSweeperNotifiesOwnerWhenLastBlockerClosesOverHTTP(t *testing.T) {
	ctx := t.Context()
	env := testenv.New(t)
	project, err := env.DB.CreateProject(ctx, "unblock-sweep-project")
	require.NoError(t, err)
	owner := "worker"
	blocked, _, err := env.DB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID, Title: "Waiting work", Author: "coordinator", Owner: &owner,
		Metadata: map[string]json.RawMessage{"notify_on_unblock": json.RawMessage(`true`)},
	})
	require.NoError(t, err)
	blocker, _, err := env.DB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID, Title: "Prerequisite", Author: "coordinator",
	})
	require.NoError(t, err)
	_, err = env.DB.CreateLink(ctx, db.CreateLinkParams{
		FromIssueID: blocker.ID, ToIssueID: blocked.ID, Type: "blocks", Author: "coordinator",
	})
	require.NoError(t, err)

	broadcaster := httpd.NewEventBroadcaster()
	sub := broadcaster.Subscribe(httpd.SubFilter{ProjectID: project.ID})
	defer sub.Unsub()
	hookSink := &daemontest.CaptureHookSink{}
	sweeper := sweep.NewDueNotificationSweeper(
		env.DB, httpd.NewEventPublisher(broadcaster, hookSink), "UTC",
	)
	now := time.Date(2026, 9, 16, 10, 0, 0, 0, time.UTC)

	require.NoError(t, sweeper.RunOnce(ctx, now))
	require.Empty(t, hookSink.Events, "an open blocker keeps the issue quiet")

	body := map[string]any{
		"actor": "coordinator", "reason": "done",
		"message":  "Closed after verifying the prerequisite is complete and tested.",
		"evidence": []map[string]any{{"type": "commit", "sha": "abc1234"}},
	}
	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, daemontest.IssuePathRef(project.ID, blocker.ShortID, "actions/close"), body, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))

	require.NoError(t, sweeper.RunOnce(ctx, now))
	require.Len(t, hookSink.Events, 1, "the sweep publishes the inbox request as one metadata event")
	update := hookSink.Events[0]
	assert.Equal(t, "issue.metadata_updated", update.Type)
	assert.Equal(t, "system", update.Actor)
	require.NotNil(t, update.IssueID)
	assert.Equal(t, blocked.ID, *update.IssueID)

	got, err := env.DB.IssueByID(ctx, blocked.ID)
	require.NoError(t, err)
	var values map[string]json.RawMessage
	require.NoError(t, json.Unmarshal([]byte(got.Metadata), &values))
	assert.JSONEq(t,
		`{"from":"system","message":"No open blockers remain.","blockers":["`+blocker.UID+`"]}`,
		string(values[notification.MetadataKey("worker")]),
	)
}
