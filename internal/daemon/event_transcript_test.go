package daemon_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/db"
)

func TestEventTranscriptReplay(t *testing.T) {
	h, ts, pid, iid := bootstrapProjectWithIssue(t)
	for _, tc := range []struct {
		path, kind, field string
	}{
		{issuesURL(pid), "issue.created", "title"},
		{issueURL(pid, iid, "comments"), "issue.commented", "body"},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			headers := map[string]string{"Idempotency-Key": tc.kind}
			session := map[string]string{"agent": "codex", "session_id": "00000000-0000-4000-8000-000000000001"}
			body := map[string]any{"actor": "writer", tc.field: "Example finding", "transcript": session}
			first := postWithHeader(t, ts, tc.path, headers, body)
			requireOK(t, first)
			var out struct{ Event db.Event }
			require.NoError(t, json.Unmarshal(first.body, &out))
			require.NotEmpty(t, out.Event.IssueShortID)
			var payload struct{ Transcript map[string]string }
			require.NoError(t, json.Unmarshal([]byte(out.Event.Payload), &payload))
			require.Equal(t, session, payload.Transcript)

			session["session_id"] = "invalid"
			for _, key := range []map[string]string{nil, headers} {
				bad := postWithHeader(t, ts, tc.path, key, body)
				assertAPIError(t, bad.status, bad.body, http.StatusBadRequest, "validation")
			}
			session["session_id"] = "00000000-0000-4000-8000-000000000002"
			for range 2 {
				retry := postWithHeader(t, ts, tc.path, headers, body)
				requireOK(t, retry)
				var replay struct {
					Original db.Event `json:"original_event"`
					Event    *db.Event
					Changed  bool
				}
				require.NoError(t, json.Unmarshal(retry.body, &replay))
				require.Equal(t, out.Event.UID, replay.Original.UID)
				require.Equal(t, out.Event.ContentHash, replay.Original.ContentHash)
				require.Equal(t, out.Event.Payload, replay.Original.Payload)
				require.Equal(t, out.Event.IssueShortID, replay.Original.IssueShortID)
				require.Nil(t, replay.Event)
				require.False(t, replay.Changed)
				delete(body, "transcript")
			}
			events, err := h.DB().EventsAfter(t.Context(), db.EventsAfterParams{ProjectID: pid, Limit: 100})
			require.NoError(t, err)
			var matches []string
			for _, e := range events {
				if e.Actor == "writer" && e.Type == tc.kind {
					matches = append(matches, e.Payload)
				}
			}
			require.Equal(t, []string{out.Event.Payload}, matches)
		})
	}
}

func TestEventTranscriptReplyReplay(t *testing.T) {
	h, ts, pid, iid := bootstrapProjectWithIssue(t)
	target, _, err := h.DB().CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: pid, Title: "Target", Author: "finder"})
	require.NoError(t, err)
	comment, _, err := h.DB().CreateComment(t.Context(), db.CreateCommentParams{IssueID: target.ID, Author: "finder", Body: "Finding"})
	require.NoError(t, err)
	path := issueURL(pid, iid, "comments")
	headers := map[string]string{"Idempotency-Key": "reply"}
	body := map[string]any{"actor": "writer", "body": "Response", "reply_to": comment.UID, "kind": "reply",
		"transcript": map[string]string{"agent": "example", "session_id": "one"}}
	first := postWithHeader(t, ts, path, headers, body)
	requireOK(t, first)
	var out struct{ Event db.Event }
	require.NoError(t, json.Unmarshal(first.body, &out))
	require.Equal(t, &target.ShortID, out.Event.RelatedIssueShortID)
	retry := postWithHeader(t, ts, path, headers, body)
	requireOK(t, retry)
	var replay struct {
		Original db.Event `json:"original_event"`
	}
	require.NoError(t, json.Unmarshal(retry.body, &replay))
	require.Equal(t, out.Event.RelatedIssueShortID, replay.Original.RelatedIssueShortID)
	require.Equal(t, out.Event.IssueShortID, replay.Original.IssueShortID)
}

func TestEventTranscriptCommentMove(t *testing.T) {
	var wrapped *notificationMoveBeforeWriteStore
	h, pid := bootstrapProject(t, withNotificationMoveBeforeWriteStore(&wrapped))
	ts := h.ts.(*httptest.Server)
	issue, _, err := h.DB().CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: pid, Title: "Move", Author: "writer"})
	require.NoError(t, err)
	target, err := h.DB().CreateProject(t.Context(), "destination")
	require.NoError(t, err)
	path := issueURLRef(pid, issue.UID, "comments")
	body := map[string]any{"actor": "writer", "body": "note", "transcript_project_id": pid}
	bad := postWithHeader(t, ts, path, nil, body)
	assertAPIError(t, bad.status, bad.body, 400, "validation")
	body["transcript"] = map[string]string{"agent": "example", "session_id": "one"}
	wrapped.toProjectID = target.ID
	race := postWithHeader(t, ts, path, nil, body)
	require.True(t, wrapped.moved)
	assertAPIError(t, race.status, race.body, 409, "issue_moved")
	body["reply_to"], body["kind"] = "example#abcd:efgh", "reply"
	stale := postWithHeader(t, ts, issueURLRef(target.ID, issue.UID, "comments"), nil, body)
	assertAPIError(t, stale.status, stale.body, 409, "issue_moved")
	comments, err := h.DB().CommentsByIssue(t.Context(), issue.ID)
	require.NoError(t, err)
	require.Empty(t, comments)
}

func TestEventTranscriptReplayAfterMove(t *testing.T) {
	h, _ := bootstrapProject(t)
	f := newProjectAccessFixture(t, h.DB())
	ctx := t.Context()
	headers := map[string]string{"Idempotency-Key": "moved-comment"}
	body := map[string]any{"actor": "member", "body": "finding", "transcript_project_id": f.private.ID,
		"transcript": map[string]string{"agent": "example", "session_id": "private-session"}}
	status, _, raw := f.request(t, http.MethodPost, issueURLRef(f.private.ID, f.issue.UID, "comments"), "member", body, headers)
	require.Equal(t, 200, status, string(raw))
	require.Contains(t, string(raw), "private-session")
	current, err := f.store.IssueByID(ctx, f.issue.ID)
	require.NoError(t, err)
	_, err = f.store.MoveIssueProject(ctx, db.MoveIssueProjectIn{IssueID: current.ID, FromProjectID: f.private.ID, ToProjectID: f.public.ID, IfMatchRev: current.Revision, Actor: "member"})
	require.NoError(t, err)
	path := issueURLRef(f.public.ID, f.issue.UID, "comments")
	status, _, raw = f.request(t, http.MethodPost, path, "member", body, headers)
	require.Equal(t, 200, status, string(raw))
	require.Contains(t, string(raw), "original_event")
	require.Contains(t, string(raw), "private-session")

	_, err = f.store.SetTeamMembership(ctx, f.team.UID, "member", false, "admin")
	require.NoError(t, err)
	status, _, raw = f.request(t, http.MethodPost, path, "member", body, headers)
	require.Equal(t, 200, status, string(raw))
	require.NotContains(t, string(raw), "original_event")
	require.NotContains(t, string(raw), "private-session")

	server := daemon.NewServer(daemon.ServerConfig{DB: f.store, HostAccess: commentProjectHostAccess{deniedProjectUID: f.private.UID}})
	t.Cleanup(func() { require.NoError(t, server.Close()) })
	host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := daemon.WithPrincipal(r.Context(), daemon.Principal{Kind: daemon.PrincipalHost, Subject: "host-user", Actor: "member"})
		server.Handler().ServeHTTP(w, r.WithContext(ctx))
	}))
	t.Cleanup(host.Close)
	retry := postWithHeader(t, host, path, headers, body)
	requireOK(t, retry)
	require.NotContains(t, string(retry.body), "original_event")
	require.NotContains(t, string(retry.body), "private-session")
	comments, err := f.store.CommentsByIssue(ctx, current.ID)
	require.NoError(t, err)
	require.Len(t, comments, 1)
}
