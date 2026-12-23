package sweep_test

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

func TestDueNotificationSweeperPublishesOrdinaryMetadataEvent(t *testing.T) {
	ctx := t.Context()
	env := testenv.New(t)
	project, err := env.DB.CreateProject(ctx, "scheduled-project")
	require.NoError(t, err)
	issue, _, err := env.DB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID, Title: "Scheduled work", Author: "coordinator",
		Metadata: map[string]json.RawMessage{
			"scheduled_on": json.RawMessage(`"2026-09-16T09:00"`),
		},
	})
	require.NoError(t, err)

	broadcaster := httpd.NewEventBroadcaster()
	sub := broadcaster.Subscribe(httpd.SubFilter{ProjectID: project.ID})
	defer sub.Unsub()
	hookSink := &daemontest.CaptureHookSink{}
	sweeper := sweep.NewDueNotificationSweeper(
		env.DB, httpd.NewEventPublisher(broadcaster, hookSink), "UTC",
	)

	require.NoError(t, sweeper.RunOnce(ctx,
		time.Date(2026, 9, 16, 10, 0, 0, 0, time.UTC)))
	reached := daemontest.ReceiveMsg(t, sub.Ch, time.Second, "scheduled reached broadcast")
	require.NotNil(t, reached.Event)
	assert.Equal(t, "issue.scheduled_reached", reached.Event.Type)
	assert.Equal(t, "system", reached.Event.Actor)
	msg := daemontest.ReceiveMsg(t, sub.Ch, time.Second, "due notification broadcast")
	require.NotNil(t, msg.Event)
	assert.Equal(t, "issue.metadata_updated", msg.Event.Type)
	assert.Equal(t, "system", msg.Event.Actor)
	require.Len(t, hookSink.Events, 2)
	assert.Equal(t, reached.Event.ID, hookSink.Events[0].ID)
	assert.Equal(t, msg.Event.ID, hookSink.Events[1].ID)

	got, err := env.DB.IssueByID(ctx, issue.ID)
	require.NoError(t, err)
	var values map[string]json.RawMessage
	require.NoError(t, json.Unmarshal([]byte(got.Metadata), &values))
	assert.JSONEq(t,
		`{"from":"system","message":"Scheduled date reached: 2026-09-16T09:00"}`,
		string(values[notification.MetadataKey("coordinator")]),
	)

	require.NoError(t, sweeper.RunOnce(ctx,
		time.Date(2026, 9, 16, 10, 1, 0, 0, time.UTC)))
	daemontest.AssertNoReceive(t, sub.Ch, 100*time.Millisecond, "delivered date must not repeat") //nolint:kennlint // deadlinetest: bounded absence checks that delivered date must not repeat
	require.Len(t, hookSink.Events, 2)
}

// The first sweep after an upgrade delivers an overdue schedule's inbox
// request without replaying it as issue.scheduled_reached.
func TestDueNotificationSweeperSkipsSchedulesOverdueBeforeFirstSweep(t *testing.T) {
	ctx := t.Context()
	env := testenv.New(t)
	project, err := env.DB.CreateProject(ctx, "upgrade-project")
	require.NoError(t, err)
	_, _, err = env.DB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID, Title: "Overdue before upgrade", Author: "coordinator",
		Metadata: map[string]json.RawMessage{"scheduled_on": json.RawMessage(`"2020-01-01"`)},
	})
	require.NoError(t, err)

	hookSink := &daemontest.CaptureHookSink{}
	sweeper := sweep.NewDueNotificationSweeper(
		env.DB, httpd.NewEventPublisher(httpd.NewEventBroadcaster(), hookSink), "UTC",
	)
	require.NoError(t, sweeper.RunOnce(ctx, time.Now().Add(time.Second)))
	require.Len(t, hookSink.Events, 1)
	assert.Equal(t, "issue.metadata_updated", hookSink.Events[0].Type)
}

func TestDueNotificationSweeperPublishesReachedScheduleForInvalidRecipient(t *testing.T) {
	ctx := t.Context()
	env := testenv.New(t)
	project, err := env.DB.CreateProject(ctx, "recipient-project")
	require.NoError(t, err)
	issue, _, err := env.DB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID, Title: "Invalid recipient", Author: "bad\nactor",
		Metadata: map[string]json.RawMessage{"scheduled_on": json.RawMessage(`"2026-09-16"`)},
	})
	require.NoError(t, err)

	hookSink := &daemontest.CaptureHookSink{}
	sweeper := sweep.NewDueNotificationSweeper(
		env.DB, httpd.NewEventPublisher(httpd.NewEventBroadcaster(), hookSink), "UTC",
	)
	err = sweeper.RunOnce(ctx, time.Date(2026, 9, 16, 10, 0, 0, 0, time.UTC))
	require.ErrorContains(t, err, "notification recipient")
	require.Len(t, hookSink.Events, 1)
	assert.Equal(t, "issue.scheduled_reached", hookSink.Events[0].Type)
	require.NotNil(t, hookSink.Events[0].IssueID)
	assert.Equal(t, issue.ID, *hookSink.Events[0].IssueID)
}

func TestDueNotificationSweeperContinuesAfterInvalidRecipient(t *testing.T) {
	ctx := t.Context()
	env := testenv.New(t)
	project, err := env.DB.CreateProject(ctx, "recipient-project")
	require.NoError(t, err)
	due := map[string]json.RawMessage{"deadline_on": json.RawMessage(`"2026-09-16"`)}
	_, _, err = env.DB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID, Title: "Invalid recipient", Author: "bad\nactor", Metadata: due,
	})
	require.NoError(t, err)
	valid, _, err := env.DB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID, Title: "Valid recipient", Author: "coordinator", Metadata: due,
	})
	require.NoError(t, err)

	broadcaster := httpd.NewEventBroadcaster()
	hookSink := &daemontest.CaptureHookSink{}
	sweeper := sweep.NewDueNotificationSweeper(
		env.DB, httpd.NewEventPublisher(broadcaster, hookSink), "UTC",
	)
	err = sweeper.RunOnce(ctx, time.Date(2026, 9, 16, 10, 0, 0, 0, time.UTC))
	require.Error(t, err)
	require.Len(t, hookSink.Events, 1)
	require.NotNil(t, hookSink.Events[0].IssueID)
	assert.Equal(t, valid.ID, *hookSink.Events[0].IssueID)
}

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
