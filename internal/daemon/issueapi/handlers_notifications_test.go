package issueapi_test

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/notification"
	"go.kenn.io/kata/internal/testenv"
	"go.kenn.io/kata/internal/uid"
)

func TestNotifyCommentAndBroadcastWritePath(t *testing.T) {
	h, ts, pid, id := daemontest.BootstrapProjectWithIssue(t)
	c, _, e := h.DB().CreateComment(t.Context(), db.CreateCommentParams{IssueID: id, Author: "reader", Teammate: "review", Body: "Finding"})
	require.NoError(t, e)
	_, _, _, e = h.DB().UpdateOwner(t.Context(), id, new("owner"), "worker")
	require.NoError(t, e)
	path := daemontest.IssueURL(pid, id, "notifications")
	resp, body := daemontest.PostJSON(t, ts, path, map[string]any{"actor": "worker", "to": "reader", "broadcast": true, "message": "inspect"})
	require.Equal(t, http.StatusBadRequest, resp.StatusCode, string(body))
	require.Contains(t, string(body), "mutually exclusive")
	resp, body = daemontest.PostJSON(t, ts, path, map[string]any{"actor": "worker", "to": "reader", "message": ""})
	require.Equal(t, http.StatusBadRequest, resp.StatusCode, string(body))
	require.Contains(t, string(body), "message must be nonblank")
	resp, body = daemontest.PostJSON(t, ts, path, map[string]any{"actor": "worker", "to": "reader/review", "re": c.UID, "message": "inspect finding"})
	require.Equal(t, 200, resp.StatusCode, string(body))
	require.Contains(t, string(body), c.UID)
	// Explicit broadcast overwrites a prior no-re human request.
	_, e = h.DB().PatchIssueMetadata(t.Context(), db.PatchIssueMetadataIn{IssueID: id, Actor: "lead", Patch: map[string]jsontext.Value{
		notification.MetadataKey("owner"): jsontext.Value(`{"from":"lead","message":"human request"}`),
	}})
	require.NoError(t, e)
	resp, body = daemontest.PostJSON(t, ts, path, map[string]any{"actor": "worker", "broadcast": true, "teammates": true, "message": "all inspect"})
	require.Equal(t, 200, resp.StatusCode, string(body))
	var result struct {
		Recipients []string `json:"recipients"`
	}
	require.NoError(t, json.Unmarshal(body, &result))
	require.Equal(t, []string{"owner", "reader", "reader/review"}, result.Recipients)
	current, e := h.DB().IssueByID(t.Context(), id)
	require.NoError(t, e)
	var slots map[string]notification.Value
	require.NoError(t, json.Unmarshal([]byte(current.Metadata), &slots))
	require.Equal(t, notification.Value{From: "worker", Message: "all inspect", Broadcast: true}, slots[notification.MetadataKey("owner")])
	before, e := h.DB().MaxEventID(t.Context())
	require.NoError(t, e)
	resp, body = daemontest.PostJSON(t, ts, path, map[string]any{"actor": "worker", "broadcast": true, "message": "second"})
	require.Equal(t, http.StatusTooManyRequests, resp.StatusCode, string(body))
	for _, field := range []string{"broadcast_rate_limited", "retry_after_seconds", "window", "last_broadcast_at", "last_broadcast_by", "last_message_prefix", "--to", "--re"} {
		require.Contains(t, string(body), field)
	}
	after, e := h.DB().MaxEventID(t.Context())
	require.NoError(t, e)
	require.Equal(t, before, after)
}

func TestNotificationRejectsHostDependentTimezone(t *testing.T) {
	_, ts, pid, id := daemontest.BootstrapProjectWithIssue(t)
	resp, body := daemontest.PostJSON(t, ts, daemontest.IssueURL(pid, id, "notifications"), map[string]any{"actor": "worker", "to": "reader", "message": "inspect", "scheduled_on": "2026-08-20T09:30[EST]"})
	require.Equal(t, http.StatusBadRequest, resp.StatusCode, string(body))
}

func TestNotificationPreservesLegacySchedule(t *testing.T) {
	for _, tc := range []struct {
		schedule string
		status   int
	}{{"2026-08-20[EST]", http.StatusOK}, {"2026-08-27[EST]", http.StatusBadRequest}} {
		t.Run(tc.schedule, func(t *testing.T) {
			h, ts, pid, id := daemontest.BootstrapProjectWithIssue(t)
			_, err := h.DB().PatchIssueMetadata(t.Context(), db.PatchIssueMetadataIn{IssueID: id, Actor: "worker", Patch: map[string]jsontext.Value{"scheduled_on": jsontext.Value(`"2026-08-20[EST]"`)}})
			require.NoError(t, err)
			resp, body := daemontest.PostJSON(t, ts, daemontest.IssueURL(pid, id, "notifications"), map[string]any{"actor": "worker", "to": "reader", "message": "follow up", "scheduled_on": tc.schedule})
			require.Equal(t, tc.status, resp.StatusCode, string(body))
			issue, err := h.DB().IssueByID(t.Context(), id)
			require.NoError(t, err)
			var metadata map[string]jsontext.Value
			require.NoError(t, json.Unmarshal([]byte(issue.Metadata), &metadata))
			require.JSONEq(t, `"2026-08-20[EST]"`, string(metadata["scheduled_on"]))
		})
	}
}

func TestNotifyPushSpokeUsesBoundMutationActor(t *testing.T) {
	checkNotifyPushSpokeUsesBoundMutationActor(t, "request-agent")
}

func TestNotifyPushSpokeRateLimitUsesBoundMutationActor(t *testing.T) {
	env, project, issue := pushSpokeNotificationFixture(t)
	prior, err := json.Marshal(notification.Value{
		From: "bound-agent", Message: "repeat this request", Broadcast: true,
	})
	require.NoError(t, err)
	_, err = env.DB.PatchIssueMetadata(t.Context(), db.PatchIssueMetadataIn{
		IssueID: issue.ID,
		Actor:   "bound-agent",
		Patch: map[string]jsontext.Value{
			notification.MetadataKey("reader"): jsontext.Value(prior),
		},
	})
	require.NoError(t, err)

	response, body := daemontest.EnvDoRaw(t, env, http.MethodPost,
		fmt.Sprintf("/api/v1/projects/%d/issues/%s/notifications", project.ID, issue.ShortID),
		map[string]any{"actor": "request-agent", "broadcast": true, "message": "repeat this request"}, nil)
	require.Equal(t, http.StatusTooManyRequests, response.StatusCode, string(body))
	require.Contains(t, string(body), "broadcast_rate_limited")
}

func checkNotifyPushSpokeUsesBoundMutationActor(t *testing.T, requestActor string) {
	t.Helper()
	env, project, issue := pushSpokeNotificationFixture(t)
	before, err := env.DB.MaxEventID(t.Context())
	require.NoError(t, err)
	response, body := daemontest.EnvDoRaw(t, env, http.MethodPost,
		fmt.Sprintf("/api/v1/projects/%d/issues/%s/notifications", project.ID, issue.ShortID),
		map[string]any{"actor": requestActor, "broadcast": true, "message": "Inspect the finding"}, nil)
	require.Equal(t, http.StatusOK, response.StatusCode, string(body))
	var result struct {
		Recipients []string `json:"recipients"`
	}
	require.NoError(t, json.Unmarshal(body, &result))
	require.Equal(t, []string{"reader"}, result.Recipients,
		"broadcast fan-out must exclude the push-enabled spoke's bound actor")

	current, err := env.DB.IssueByID(t.Context(), issue.ID)
	require.NoError(t, err)
	var slots map[string]jsontext.Value
	require.NoError(t, json.Unmarshal([]byte(current.Metadata), &slots))
	var value notification.Value
	require.NoError(t, json.Unmarshal([]byte(slots[notification.MetadataKey("reader")]), &value))
	require.Equal(t, "bound-agent", value.From,
		"the notification sender must match the push-enabled spoke's bound mutation actor")

	events, err := env.DB.EventsAfter(t.Context(), db.EventsAfterParams{
		AfterID: before, ProjectID: project.ID, IssueUID: issue.UID,
		Types: []string{"issue.metadata_updated"}, Limit: 10,
	})
	require.NoError(t, err)
	require.Len(t, events, 1)
	require.Equal(t, "bound-agent", events[0].Actor,
		"the metadata event must use the same effective mutation actor")
}

func pushSpokeNotificationFixture(t *testing.T) (*testenv.Env, db.Project, db.Issue) {
	t.Helper()
	env := testenv.New(t)
	ctx := t.Context()
	project, err := env.DB.CreateProject(ctx, "notification-spoke")
	require.NoError(t, err)
	owner := "bound-agent"
	issue, _, err := env.DB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID, Title: "Notify", Author: "creator", Owner: &owner,
	})
	require.NoError(t, err)
	_, _, err = env.DB.CreateComment(ctx, db.CreateCommentParams{
		IssueID: issue.ID, Author: "reader", Body: "Existing review comment",
	})
	require.NoError(t, err)
	_, err = env.DB.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID: project.ID, Role: db.FederationRoleSpoke,
		HubURL: "http://127.0.0.1:1", HubProjectID: 42, HubProjectUID: project.UID,
		ReplayHorizonEventID: 1, PullCursorEventID: 1,
		PushEnabled: true, Actor: "bound-agent", Enabled: true,
	})
	require.NoError(t, err)
	require.NoError(t, config.WriteFederationCredential(project.UID, config.FederationCredential{
		HubURL: "http://127.0.0.1:1", HubProjectID: 42, Token: "spoke-token", Actor: "bound-agent",
	}))
	claimUID, err := uid.New()
	require.NoError(t, err)
	now := time.Now().UTC()
	require.NoError(t, env.DB.ApplyClaimStatus(ctx, project.ID, issue.UID, db.ClaimStatus{
		Held: true,
		Holder: db.ClaimPrincipal{
			HolderInstanceUID: env.DB.InstanceUID(), Holder: "bound-agent",
		},
		Claim: &db.IssueClaim{
			ClaimUID: claimUID, ProjectID: project.ID, IssueID: issue.ID, IssueUID: issue.UID,
			Holder: "bound-agent", HolderInstanceUID: env.DB.InstanceUID(), ClaimKind: "hard",
			AcquiredAt: now.Add(-time.Minute), Revision: 1, UpdatedAt: now,
		},
		HubNow: now,
	}))
	return env, project, issue
}

func TestNotifyScopedCommentResolution(t *testing.T) {
	env, p, source, hidden, visible := daemontest.ScopedReplyFixture(t, true)
	path := fmt.Sprintf("/api/v1/projects/%d/issues/%s/notifications", p.ID, source.ShortID)
	headers := map[string]string{"Authorization": "Bearer worker-token"}
	resp, body := daemontest.EnvDoRaw(t, env, http.MethodPost, path, map[string]any{"to": "reader", "re": hidden.UID, "message": "inspect"}, headers)
	require.Equal(t, 404, resp.StatusCode, string(body))
	resp, body = daemontest.EnvDoRaw(t, env, http.MethodPost, path, map[string]any{"to": "reader", "re": visible.UID, "message": "inspect"}, headers)
	require.Equal(t, 200, resp.StatusCode, string(body))
}

type notificationMoveBeforeWriteStore struct {
	db.Storage
	toProjectID int64
	moved       bool
}

func withNotificationMoveBeforeWriteStore(target **notificationMoveBeforeWriteStore) daemontest.ServerOption {
	return func(cfg *httpd.Config) {
		wrapped := &notificationMoveBeforeWriteStore{Storage: cfg.DB}
		*target = wrapped
		cfg.DB = wrapped
	}
}

func (s *notificationMoveBeforeWriteStore) moveIssue(ctx context.Context, issueID int64) error {
	if s.moved || s.toProjectID == 0 {
		return nil
	}
	issue, err := s.IssueByID(ctx, issueID)
	if err != nil {
		return err
	}
	_, err = s.MoveIssueProject(ctx, db.MoveIssueProjectIn{
		IssueID: issue.ID, FromProjectID: issue.ProjectID, ToProjectID: s.toProjectID,
		IfMatchRev: issue.Revision, Actor: "coordinator",
	})
	if err == nil {
		s.moved = true
	}
	return err
}

func (s *notificationMoveBeforeWriteStore) PatchIssueMetadata(
	ctx context.Context, in db.PatchIssueMetadataIn,
) (db.PatchIssueMetadataOut, error) {
	if err := s.moveIssue(ctx, in.IssueID); err != nil {
		return db.PatchIssueMetadataOut{}, err
	}
	return s.Storage.PatchIssueMetadata(ctx, in)
}

func (s *notificationMoveBeforeWriteStore) CreateComment(
	ctx context.Context, in db.CreateCommentParams,
) (db.Comment, db.Event, error) {
	if err := s.moveIssue(ctx, in.IssueID); err != nil {
		return db.Comment{}, db.Event{}, err
	}
	return s.Storage.CreateComment(ctx, in)
}

func TestNotifyPublishesCommittedProjectAfterConcurrentMove(t *testing.T) {
	const message = "Inspect the finding"
	broadcaster := httpd.NewEventBroadcaster()
	var wrapped *notificationMoveBeforeWriteStore
	h, projectAID := daemontest.BootstrapProject(t, daemontest.WithBroadcaster(broadcaster), withNotificationMoveBeforeWriteStore(&wrapped))
	source, _, err := h.DB().CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: projectAID, Title: "Movable issue", Author: "worker"})
	require.NoError(t, err)
	projectB, err := h.DB().CreateProject(t.Context(), "hub-project")
	require.NoError(t, err)
	wrapped.toProjectID = projectB.ID
	sub := broadcaster.Subscribe(httpd.SubFilter{ProjectID: projectB.ID})
	defer sub.Unsub()

	resp, body := daemontest.PostJSON(t, h.Ts.(*httptest.Server), daemontest.IssueURLRef(projectAID, source.ShortID, "notifications"),
		map[string]any{"actor": "worker", "to": "reader", "message": message})
	require.Equalf(t, http.StatusOK, resp.StatusCode, "notify: %s", body)
	require.True(t, wrapped.moved)
	select {
	case msg := <-sub.Ch:
		require.NotNil(t, msg.Event)
		require.Equal(t, projectB.ID, msg.ProjectID)
		require.Equal(t, projectB.ID, msg.Event.ProjectID)
		require.Equal(t, "issue.metadata_updated", msg.Event.Type)
	case <-time.After(time.Second):
		t.Fatal("project B did not receive the committed metadata event")
	}
}

func TestCommentPublishesRetainedEventsByCommittedProjectAfterMove(t *testing.T) {
	broadcaster := httpd.NewEventBroadcaster()
	var wrapped *notificationMoveBeforeWriteStore
	h, projectAID := daemontest.BootstrapProject(t, daemontest.WithBroadcaster(broadcaster), withNotificationMoveBeforeWriteStore(&wrapped))
	source, _, err := h.DB().CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: projectAID, Title: "Movable issue", Author: "worker"})
	require.NoError(t, err)
	target, _, err := h.DB().CreateComment(t.Context(), db.CreateCommentParams{IssueID: source.ID, Author: "reviewer", Body: "Finding"})
	require.NoError(t, err)
	value, err := json.Marshal(notification.Value{From: "worker", Message: "Inspect the finding", Re: target.UID})
	require.NoError(t, err)
	_, err = h.DB().PatchIssueMetadata(t.Context(), db.PatchIssueMetadataIn{
		IssueID: source.ID, Actor: "worker",
		Patch: map[string]jsontext.Value{notification.MetadataKey("reader"): jsontext.Value(value)},
	})
	require.NoError(t, err)
	projectB, err := h.DB().CreateProject(t.Context(), "hub-project")
	require.NoError(t, err)
	wrapped.toProjectID = projectB.ID
	sub := broadcaster.Subscribe(httpd.SubFilter{ProjectID: projectB.ID})
	defer sub.Unsub()

	resp, body := daemontest.PostJSON(t, h.Ts.(*httptest.Server), daemontest.IssueURLRef(projectAID, source.ShortID, "comments"),
		map[string]any{"actor": "reader", "body": "Answer", "reply_to": target.UID, "kind": "reply"})
	require.Equalf(t, http.StatusOK, resp.StatusCode, "reply: %s", body)
	require.True(t, wrapped.moved)
	types := make(map[string]bool)
	for range 2 {
		select {
		case msg := <-sub.Ch:
			require.NotNil(t, msg.Event)
			require.Equal(t, projectB.ID, msg.ProjectID)
			require.Equal(t, projectB.ID, msg.Event.ProjectID)
			types[msg.Event.Type] = true
		case <-time.After(time.Second):
			t.Fatal("project B did not receive every committed comment event")
		}
	}
	require.True(t, types["issue.commented"], "the committed comment event must reach project B")
	require.True(t, types["issue.metadata_updated"], "the retained auto-clear event must reach project B")
}

// A subtree can change after route authorization; the writing transaction
// must reject a source that has left the authorized tree.
type notificationDetachStore struct {
	db.Storage
	detach func() error
}

func (s *notificationDetachStore) PatchIssueMetadata(ctx context.Context, in db.PatchIssueMetadataIn) (db.PatchIssueMetadataOut, error) {
	if err := s.detach(); err != nil {
		return db.PatchIssueMetadataOut{}, err
	}
	return s.Storage.PatchIssueMetadata(ctx, in)
}
func TestNotifyRejectsDetachedScopedSource(t *testing.T) {
	env, p, source, _, _ := daemontest.ScopedReplyFixture(t, true)
	parent, err := env.DB.ParentOf(t.Context(), source.ID)
	require.NoError(t, err)
	wrapped := &notificationDetachStore{Storage: env.DB, detach: func() error { return env.DB.DeleteLinkByID(t.Context(), parent.ID) }}
	cfg := httpd.Config{DB: wrapped, StartedAt: time.Now().UTC()}
	cfg.Auth.RequireTokenIdentity = true
	cfg.Auth.Token = "bootstrap-token"
	d := testenv.NewServer(cfg)
	t.Cleanup(func() { _ = d.Close() })
	server := httptest.NewServer(d.Handler())
	t.Cleanup(server.Close)
	raw := []byte(`{"to":"reader","message":"Inspect finding"}`)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, fmt.Sprintf("%s/api/v1/projects/%d/issues/%s/notifications", server.URL, p.ID, source.ShortID), bytes.NewReader(raw))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer worker-token")
	resp, err := server.Client().Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, 404, resp.StatusCode, string(body))
	current, err := env.DB.IssueByID(t.Context(), source.ID)
	require.NoError(t, err)
	require.NotContains(t, string(current.Metadata), "notify.")
}

func TestNotifyNoReplaceOnPushSpokePreservesTargetedSender(t *testing.T) {
	env, project, issue := pushSpokeNotificationFixture(t)
	path := fmt.Sprintf("/api/v1/projects/%d/issues/%s/notifications", project.ID, issue.ShortID)
	resp, body := daemontest.EnvDoRaw(t, env, http.MethodPost, path,
		map[string]any{"actor": "worker", "to": "ordinary", "message": "look"}, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	require.Equal(t, "bound-agent", daemontest.ReadNotifySlot(t, env.DB, issue.ID, notification.MetadataKey("ordinary")).From)
	resp, body = daemontest.EnvDoRaw(t, env, http.MethodPost, path,
		map[string]any{"actor": "worker", "to": "guarded", "message": "look", "replace": false}, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	require.Equal(t, "worker", daemontest.ReadNotifySlot(t, env.DB, issue.ID, notification.MetadataKey("guarded")).From)
}
