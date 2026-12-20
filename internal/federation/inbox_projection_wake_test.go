package federation

import (
	"bufio"
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	clientpkg "go.kenn.io/kata/internal/client"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/notification"
)

type failPullCursorStore struct{ db.Storage }

func (s failPullCursorStore) AdvanceFederationPullCursor(context.Context, int64, int64) error {
	return errors.New("injected cursor failure")
}

// A durable wake may be consumed before the pulled projection commits. The
// later private wake must still expose the changed authorized inbox.
func TestInboxProjectionWakeAfterDurableWakeDrained(t *testing.T) {
	hub, projects := newMoveDeliveryHub(t, "wake-race")
	spoke := newMoveDeliverySpoke(t, hub, projects)
	remote, _, err := hub.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: projects[0].ID, Title: "remote request", Author: "worker"})
	require.NoError(t, err)
	_, err = hub.DB.PatchIssueMetadata(t.Context(), db.PatchIssueMetadataIn{IssueID: remote.ID, Actor: "worker", Patch: map[string]jsontext.Value{notification.MetadataKey("reader"): jsontext.Value(`{"from":"worker","message":"remote"}`)}})
	require.NoError(t, err)
	barrier, _, err := spoke.env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: spoke.projects[0].ID, Title: "barrier", Author: "worker"})
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	t.Cleanup(cancel)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, spoke.env.URL+"/api/v1/events/stream?for=reader", nil)
	require.NoError(t, err)
	req.Header.Set("Accept", "text/event-stream")
	resp, err := spoke.env.HTTP.Do(req)
	require.NoError(t, err)
	t.Cleanup(func() { _ = resp.Body.Close() })
	require.Equal(t, http.StatusOK, resp.StatusCode)
	reader := bufio.NewReader(resp.Body)
	frame := func() string {
		t.Helper()
		var out strings.Builder
		for {
			line, readErr := reader.ReadString('\n')
			require.NoError(t, readErr)
			if line == "\n" {
				return out.String()
			}
			out.WriteString(line)
		}
	}
	require.Regexp(t, `^event: inbox.ready\ndata: {"snapshot":"v1:[0-9a-f]{64}"}\n$`, frame())
	binding, err := spoke.env.DB.FederationBindingByProject(ctx, spoke.projects[0].ID)
	require.NoError(t, err)
	store := &beforePullApplyStore{Storage: spoke.env.DB, before: func() {
		// Queue a durable wake while the just-inserted events have not yet
		// been applied, then force an observable local change as a barrier.
		events, eventErr := spoke.env.DB.EventsAfter(ctx, db.EventsAfterParams{IssueUID: remote.UID, Limit: 100})
		require.NoError(t, eventErr)
		require.NotEmpty(t, events)
		for _, event := range events {
			spoke.env.Broadcaster.Broadcast(daemon.NewEventMsg(event.ProjectID, event))
		}
		path := fmt.Sprintf("%s/api/v1/projects/%d/issues/%s/notifications", spoke.env.URL, binding.ProjectID, barrier.ShortID)
		post, postErr := http.NewRequestWithContext(ctx, http.MethodPost, path, strings.NewReader(`{"to":"reader","message":"barrier","actor":"worker"}`))
		require.NoError(t, postErr)
		post.Header.Set("Content-Type", "application/json")
		answer, postErr := spoke.env.HTTP.Do(post)
		require.NoError(t, postErr)
		require.Equal(t, http.StatusOK, answer.StatusCode)
		require.NoError(t, answer.Body.Close())
		require.Regexp(t, `^event: inbox.changed\ndata: {"snapshot":"v1:[0-9a-f]{64}"}\n$`, frame())
	}}
	ctx = db.WithFederationProjectionWake(ctx, spoke.env.Broadcaster.InvalidateInbox)
	require.NoError(t, SyncFederationOnceWithPulledEvents(ctx, store, binding, spoke.credentials[projects[0].UID], clientpkg.Opts{}, nil, spoke.credentials))
	require.Regexp(t, `^event: inbox.changed\ndata: {"snapshot":"v1:[0-9a-f]{64}"}\n$`, frame())
}

func TestInboxProjectionWakeSurvivesCursorFailureAndRecovery(t *testing.T) {
	hub, projects := newMoveDeliveryHub(t, "wake-source")
	spoke := newMoveDeliverySpoke(t, hub, projects)
	issue, _, err := hub.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: projects[0].ID, Title: "committed projection", Author: "worker"})
	require.NoError(t, err)
	binding, err := spoke.env.DB.FederationBindingByProject(t.Context(), spoke.projects[0].ID)
	require.NoError(t, err)
	wakes := 0
	ctx := db.WithFederationProjectionWake(t.Context(), func() {
		wakes++
		got, lookupErr := spoke.env.DB.IssueByUID(t.Context(), issue.UID, db.IncludeDeletedNo)
		require.NoError(t, lookupErr, "wake must follow the projection commit")
		require.Equal(t, "committed projection", got.Title)
	})
	sync := func(store db.Storage) error {
		return SyncFederationOnceWithPulledEvents(ctx, store, binding, spoke.credentials[projects[0].UID], clientpkg.Opts{}, nil, spoke.credentials)
	}
	t.Setenv("KATA_TEST_FEDERATION_FAILPOINTS", "during_spoke_pull_apply_before_materialize=unexpected")
	require.Error(t, sync(spoke.env.DB))
	require.Zero(t, wakes, "a failed apply must not signal")
	t.Setenv("KATA_TEST_FEDERATION_FAILPOINTS", "")
	require.Error(t, sync(failPullCursorStore{spoke.env.DB}))
	require.Positive(t, wakes, "duplicate recovery must wake before cursor advancement")
	previous := wakes
	require.NoError(t, sync(spoke.env.DB))
	require.Greater(t, wakes, previous, "retry of an already inserted page must wake again")
}

func TestInboxProjectionWakeAcrossFederatedMoves(t *testing.T) {
	hub, projects := newMoveDeliveryHub(t, "move-from", "move-to")
	spoke := newMoveDeliverySpoke(t, hub, projects)
	issue, _, err := hub.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: projects[0].ID, Title: "moving request", Author: "worker"})
	require.NoError(t, err)
	_, err = hub.DB.PatchIssueMetadata(t.Context(), db.PatchIssueMetadataIn{IssueID: issue.ID, Actor: "worker", Patch: map[string]jsontext.Value{notification.MetadataKey("reader"): jsontext.Value(`{"from":"worker","message":"look"}`)}})
	require.NoError(t, err)
	require.NoError(t, spoke.sync(t, 0))
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	t.Cleanup(cancel)
	open := func(projectID int64) *bufio.Reader {
		t.Helper()
		request, requestErr := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("%s/api/v1/events/stream?for=reader&project_id=%d", spoke.env.URL, projectID), nil)
		require.NoError(t, requestErr)
		request.Header.Set("Accept", "text/event-stream")
		response, requestErr := spoke.env.HTTP.Do(request)
		require.NoError(t, requestErr)
		require.Equal(t, http.StatusOK, response.StatusCode)
		t.Cleanup(func() { _ = response.Body.Close() })
		reader := bufio.NewReader(response.Body)
		require.Regexp(t, `^event: inbox.ready\ndata: {"snapshot":"v1:[0-9a-f]{64}"}\n$`, readInboxWakeFrame(t, reader))
		return reader
	}
	source := open(spoke.projects[0].ID)
	destination := open(spoke.projects[1].ID)
	wakeCtx := db.WithFederationProjectionWake(ctx, spoke.env.Broadcaster.InvalidateInbox)
	moveAndPull := func(from, to int) {
		t.Helper()
		current, getErr := hub.DB.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
		require.NoError(t, getErr)
		_, moveErr := hub.DB.MoveIssueProject(ctx, db.MoveIssueProjectIn{IssueID: current.ID, FromProjectID: projects[from].ID, ToProjectID: projects[to].ID, IfMatchRev: current.Revision, Actor: "worker"})
		require.NoError(t, moveErr)
		binding, bindingErr := spoke.env.DB.FederationBindingByProject(ctx, spoke.projects[to].ID)
		require.NoError(t, bindingErr)
		require.NoError(t, SyncFederationOnceWithPulledEvents(wakeCtx, spoke.env.DB, binding, spoke.credentials[projects[to].UID], clientpkg.Opts{}, nil, spoke.credentials))
		require.Regexp(t, `^event: inbox.changed\ndata: {"snapshot":"v1:[0-9a-f]{64}"}\n$`, readInboxWakeFrame(t, source))
		require.Regexp(t, `^event: inbox.changed\ndata: {"snapshot":"v1:[0-9a-f]{64}"}\n$`, readInboxWakeFrame(t, destination))
		for index, project := range spoke.projects {
			request, requestErr := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("%s/api/v1/inbox?for=reader&project_id=%d", spoke.env.URL, project.ID), nil)
			require.NoError(t, requestErr)
			response, requestErr := spoke.env.HTTP.Do(request)
			require.NoError(t, requestErr)
			var page struct {
				Requests []json.RawMessage `json:"requests"`
			}
			require.NoError(t, json.NewDecoder(response.Body).Decode(&page))
			require.NoError(t, response.Body.Close())
			if index == to {
				require.Len(t, page.Requests, 1)
			} else {
				require.Empty(t, page.Requests)
			}
		}
	}
	moveAndPull(0, 1)
	moveAndPull(1, 0)
}

func readInboxWakeFrame(t *testing.T, reader *bufio.Reader) string {
	t.Helper()
	var out strings.Builder
	for {
		line, err := reader.ReadString('\n')
		require.NoError(t, err)
		if line == "\n" {
			return out.String()
		}
		out.WriteString(line)
	}
}
