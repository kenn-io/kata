package daemon_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/commentref"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

func TestCommentEndpoint_AppendsAndEmitsEvent(t *testing.T) {
	_, ts, pid, num := bootstrapProjectWithIssue(t)

	resp, bs := daemontest.PostJSON(t, ts, issueURL(pid, num, "comments"),
		map[string]any{"actor": "agent", "body": "first comment"})
	require.Equal(t, 200, resp.StatusCode, string(bs))
	assert.Contains(t, string(bs), `"body":"first comment"`)
	assert.Contains(t, string(bs), `"type":"issue.commented"`)
}

func TestCommentEndpoint_IdempotencyReusesCommittedComment(t *testing.T) {
	h, ts, pid, issueID := bootstrapProjectWithIssue(t)
	path := issueURL(pid, issueID, "comments")
	body := map[string]any{"actor": "agent", "body": "first comment"}
	headers := map[string]string{"Idempotency-Key": "comment-request-1"}

	first := postWithHeader(t, ts, path, headers, body)
	requireOK(t, first)
	var created struct {
		Comment struct {
			UID string `json:"uid"`
		} `json:"comment"`
	}
	require.NoError(t, json.Unmarshal(first.body, &created))
	require.NotEmpty(t, created.Comment.UID)

	second := postWithHeader(t, ts, path, headers, body)
	requireOK(t, second)
	var reused struct {
		Comment struct {
			UID string `json:"uid"`
		} `json:"comment"`
		Event   *struct{} `json:"event"`
		Changed bool      `json:"changed"`
	}
	require.NoError(t, json.Unmarshal(second.body, &reused))
	assert.Equal(t, created.Comment.UID, reused.Comment.UID)
	assert.Nil(t, reused.Event)
	assert.False(t, reused.Changed)

	comments, err := h.DB().CommentsByIssue(t.Context(), issueID)
	require.NoError(t, err)
	require.Len(t, comments, 1)
}

func TestCommentEndpoint_IdempotencyReplaysCommittedCommentAfterMove(t *testing.T) {
	h, ts, sourceProjectID, issueID := bootstrapProjectWithIssue(t)
	issue, err := h.DB().IssueByID(t.Context(), issueID)
	require.NoError(t, err)
	body := map[string]any{"actor": "agent", "body": "first comment", "teammate": "reviewer-7"}
	headers := map[string]string{"Idempotency-Key": "comment-request-then-move"}

	first := postWithHeader(t, ts, daemontest.IssueURLRef(sourceProjectID, issue.UID, "comments"), headers, body)
	requireOK(t, first)
	target, err := h.DB().CreateProject(t.Context(), "target-project")
	require.NoError(t, err)
	issue, err = h.DB().IssueByID(t.Context(), issueID)
	require.NoError(t, err)
	_, err = h.DB().MoveIssueProject(t.Context(), db.MoveIssueProjectIn{
		IssueID: issue.ID, FromProjectID: sourceProjectID, ToProjectID: target.ID,
		IfMatchRev: issue.Revision, Actor: "coordinator",
	})
	require.NoError(t, err)

	retry := postWithHeader(t, ts, daemontest.IssueURLRef(target.ID, issue.UID, "comments"), headers, body)
	requireOK(t, retry)
	assert.Contains(t, string(retry.body), `"teammate":"reviewer-7"`)
	changedBody := map[string]any{"actor": "agent", "body": "first comment", "teammate": "implementer-3"}
	mismatch := postWithHeader(t, ts, daemontest.IssueURLRef(target.ID, issue.UID, "comments"), headers, changedBody)
	assert.Equal(t, 409, mismatch.status, string(mismatch.body))
	var reused struct {
		Changed bool `json:"changed"`
	}
	require.NoError(t, json.Unmarshal(retry.body, &reused))
	assert.False(t, reused.Changed)
	comments, err := h.DB().CommentsByIssue(t.Context(), issueID)
	require.NoError(t, err)
	require.Len(t, comments, 1)
}

func TestCommentEndpoint_IdempotencyReauthorizesMovedIssue(t *testing.T) {
	dbh, initialServer, sourceProjectID, issueID := bootstrapProjectWithIssue(t)
	issue, err := dbh.DB().IssueByID(t.Context(), issueID)
	require.NoError(t, err)
	body := map[string]any{"actor": "agent", "body": "first comment", "teammate": "reviewer-7"}
	headers := map[string]string{"Idempotency-Key": "comment-request-before-move"}
	path := daemontest.IssueURLRef(sourceProjectID, issue.UID, "comments")
	requireOK(t, postWithHeader(t, initialServer, path, headers, body))

	target, err := dbh.DB().CreateProject(t.Context(), "denied-target")
	require.NoError(t, err)
	issue, err = dbh.DB().IssueByID(t.Context(), issueID)
	require.NoError(t, err)
	_, err = dbh.DB().MoveIssueProject(t.Context(), db.MoveIssueProjectIn{
		IssueID: issue.ID, FromProjectID: sourceProjectID, ToProjectID: target.ID,
		IfMatchRev: issue.Revision, Actor: "coordinator",
	})
	require.NoError(t, err)

	server := testenv.NewServer(httpd.Config{
		DB: dbh.DB(), StartedAt: time.Now(),
		HostAccess: daemontest.CommentProjectHostAccess{DeniedProjectID: target.ID},
	})
	hostServer := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		ctx := httpd.WithPrincipal(request.Context(), httpd.Principal{
			Kind: httpd.PrincipalHost, Subject: "host-user", Actor: "agent",
		})
		server.Handler().ServeHTTP(writer, request.WithContext(ctx))
	}))
	t.Cleanup(hostServer.Close)

	retry := postWithHeader(t, hostServer, path, headers, body)
	daemontest.AssertAPIError(t, retry.status, retry.body, http.StatusNotFound, "not_found")
}

func TestCommentMutationResponsesRedactHostDeniedMovedReplyTargets(t *testing.T) {
	for _, test := range []struct {
		name      string
		operation string
		deleted   bool
		allowed   bool
	}{
		{name: "live/edit", operation: "edit"},
		{name: "live/replay", operation: "idempotent replay"},
		{name: "deleted/edit", operation: "edit", deleted: true},
		{name: "deleted/replay", operation: "idempotent replay", deleted: true},
		{name: "allowed deleted/edit", operation: "edit", deleted: true, allowed: true},
		{name: "allowed deleted/replay", operation: "idempotent replay", deleted: true, allowed: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			h, initialServer, projectID, sourceIssueID := bootstrapProjectWithIssue(t)
			sourceIssue, err := h.DB().IssueByID(t.Context(), sourceIssueID)
			require.NoError(t, err)
			targetIssue, _, err := h.DB().CreateIssue(t.Context(), db.CreateIssueParams{
				ProjectID: projectID, Title: "Target issue", Author: "finder",
			})
			require.NoError(t, err)
			targetComment, _, err := h.DB().CreateComment(t.Context(), db.CreateCommentParams{
				IssueID: targetIssue.ID, Author: "finder", Body: "Finding",
			})
			require.NoError(t, err)

			writeBody := map[string]any{
				"actor": "agent", "body": "Response", "reply_to": targetComment.UID, "kind": "reply",
			}
			idempotencyKey := "host-reply-redaction"
			replyUID := ""
			if test.operation == "edit" {
				reply, _, err := h.DB().CreateComment(t.Context(), db.CreateCommentParams{
					IssueID: sourceIssue.ID, Author: "agent", Body: "Response",
					ReplyToUID: targetComment.UID, ReplyKind: "reply",
				})
				require.NoError(t, err)
				replyUID = reply.UID
			} else {
				created := postWithHeader(t, initialServer, issueURL(projectID, sourceIssueID, "comments"),
					map[string]string{"Idempotency-Key": idempotencyKey}, writeBody)
				requireOK(t, created)
				var result struct {
					Comment struct {
						UID string `json:"uid"`
					} `json:"comment"`
				}
				require.NoError(t, json.Unmarshal(created.body, &result))
				replyUID = result.Comment.UID
				require.NotEmpty(t, replyUID)
			}

			deniedProject, err := h.DB().CreateProject(t.Context(), "denied-project")
			require.NoError(t, err)
			_, err = h.DB().MoveIssueProject(t.Context(), db.MoveIssueProjectIn{
				IssueID: targetIssue.ID, FromProjectID: projectID, ToProjectID: deniedProject.ID,
				IfMatchRev: targetIssue.Revision, Actor: "coordinator",
			})
			require.NoError(t, err)

			if test.deleted {
				_, _, changed, err := h.DB().SoftDeleteIssue(t.Context(), targetIssue.ID, "coordinator", "")
				require.NoError(t, err)
				require.True(t, changed)
			}
			deniedProjectID := deniedProject.ID
			if test.allowed {
				deniedProjectID = 0
			}
			server := testenv.NewServer(httpd.Config{
				DB: h.DB(), StartedAt: time.Now(),
				HostAccess: daemontest.CommentProjectHostAccess{DeniedProjectID: deniedProjectID},
			})
			hostServer := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				ctx := httpd.WithPrincipal(request.Context(), httpd.Principal{
					Kind: httpd.PrincipalHost, Subject: "host-user", Actor: "agent",
				})
				server.Handler().ServeHTTP(writer, request.WithContext(ctx))
			}))
			t.Cleanup(hostServer.Close)

			show, showBody := daemontest.DoReq(t, hostServer, http.MethodGet,
				issueURL(projectID, sourceIssueID, ""), nil, nil)
			require.Equalf(t, http.StatusOK, show.StatusCode, "show response: %s", showBody)
			var shown struct {
				Comments []commentref.Record `json:"comments"`
			}
			require.NoError(t, json.Unmarshal(showBody, &shown))
			var projected *commentref.Record
			for i := range shown.Comments {
				if shown.Comments[i].UID == replyUID {
					projected = &shown.Comments[i]
					break
				}
			}
			require.NotNil(t, projected)
			if test.allowed {
				assert.Equal(t, targetComment.UID, projected.ReplyToUID)
				assert.Equal(t, "reply", projected.ReplyKind)
				require.NotNil(t, projected.Reply)
				assert.Equal(t, "removed", projected.Reply.Status)
			} else {
				assert.Empty(t, projected.ReplyToUID)
				assert.Empty(t, projected.ReplyKind)
				assert.Nil(t, projected.Reply)
			}

			var response *http.Response
			var responseBody []byte
			if test.operation == "edit" {
				response, responseBody = daemontest.DoReq(t, hostServer, http.MethodPatch,
					issueURL(projectID, sourceIssueID, "comments/"+replyUID),
					map[string]any{"actor": "agent", "body": "Edited response"}, nil)
			} else {
				response, responseBody = daemontest.DoReq(t, hostServer, http.MethodPost,
					issueURL(projectID, sourceIssueID, "comments"), writeBody,
					map[string]string{"Idempotency-Key": idempotencyKey})
			}
			require.Equalf(t, http.StatusOK, response.StatusCode, "mutation response: %s", responseBody)
			if test.allowed {
				assert.Contains(t, string(responseBody), targetComment.UID)
				assert.Contains(t, string(responseBody), `"reply_kind":"reply"`)
			} else {
				assert.NotContains(t, string(responseBody), targetComment.UID)
				assert.NotContains(t, string(responseBody), `"reply_to_uid"`)
				assert.NotContains(t, string(responseBody), `"reply_kind"`)
			}
		})
	}
}

func TestDeletedSourceShowRedactsHostDeniedMovedReplyTarget(t *testing.T) {
	h, _, projectID, sourceIssueID := bootstrapProjectWithIssue(t)
	sourceIssue, err := h.DB().IssueByID(t.Context(), sourceIssueID)
	require.NoError(t, err)
	targetIssue, _, err := h.DB().CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: projectID, Title: "Target issue", Author: "finder",
	})
	require.NoError(t, err)
	targetComment, _, err := h.DB().CreateComment(t.Context(), db.CreateCommentParams{
		IssueID: targetIssue.ID, Author: "finder", Body: "Finding",
	})
	require.NoError(t, err)
	reply, _, err := h.DB().CreateComment(t.Context(), db.CreateCommentParams{
		IssueID: sourceIssue.ID, Author: "agent", Body: "Verified finding",
		ReplyToUID: targetComment.UID, ReplyKind: "confirm",
	})
	require.NoError(t, err)

	deniedProject, err := h.DB().CreateProject(t.Context(), "denied-project")
	require.NoError(t, err)
	_, err = h.DB().MoveIssueProject(t.Context(), db.MoveIssueProjectIn{
		IssueID: targetIssue.ID, FromProjectID: projectID, ToProjectID: deniedProject.ID,
		IfMatchRev: targetIssue.Revision, Actor: "coordinator",
	})
	require.NoError(t, err)
	_, _, _, err = h.DB().SoftDeleteIssue(t.Context(), sourceIssue.ID, "coordinator", "")
	require.NoError(t, err)

	server := testenv.NewServer(httpd.Config{
		DB: h.DB(), StartedAt: time.Now(),
		HostAccess: daemontest.CommentProjectHostAccess{DeniedProjectID: deniedProject.ID},
	})
	hostServer := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		ctx := httpd.WithPrincipal(request.Context(), httpd.Principal{
			Kind: httpd.PrincipalHost, Subject: "host-user", Actor: "agent",
		})
		server.Handler().ServeHTTP(writer, request.WithContext(ctx))
	}))
	t.Cleanup(hostServer.Close)

	response, body := daemontest.DoReq(t, hostServer, http.MethodGet,
		issueURL(projectID, sourceIssueID, "")+"?include_deleted=true", nil, nil)
	require.Equalf(t, http.StatusOK, response.StatusCode, "show response: %s", body)
	var shown struct {
		Comments []commentref.Record `json:"comments"`
	}
	require.NoError(t, json.Unmarshal(body, &shown))
	var projected *commentref.Record
	for i := range shown.Comments {
		if shown.Comments[i].UID == reply.UID {
			projected = &shown.Comments[i]
			break
		}
	}
	require.NotNil(t, projected)
	assert.Empty(t, projected.ReplyToUID)
	assert.Empty(t, projected.ReplyKind)
	assert.Nil(t, projected.Reply)
	assert.NotContains(t, string(body), targetComment.UID)
}

func TestCommentEndpoint_IdempotencyRejectsDifferentBody(t *testing.T) {
	_, ts, pid, issueID := bootstrapProjectWithIssue(t)
	path := issueURL(pid, issueID, "comments")
	headers := map[string]string{"Idempotency-Key": "comment-request-1"}

	first := postWithHeader(t, ts, path, headers,
		map[string]any{"actor": "agent", "body": "first comment"})
	requireOK(t, first)
	second := postWithHeader(t, ts, path, headers,
		map[string]any{"actor": "agent", "body": "different comment"})

	daemontest.AssertAPIError(t, second.status, second.body, 409, "idempotency_mismatch")
}

func TestCommentEndpoint_EditsCommentAndEmitsEvent(t *testing.T) {
	_, ts, pid, num := bootstrapProjectWithIssue(t)

	resp, bs := daemontest.PostJSON(t, ts, issueURL(pid, num, "comments"),
		map[string]any{"actor": "agent", "body": "token=leaked"})
	require.Equal(t, 200, resp.StatusCode, string(bs))
	var created struct {
		Comment struct {
			UID string `json:"uid"`
		} `json:"comment"`
	}
	require.NoError(t, json.Unmarshal(bs, &created))
	require.NotEmpty(t, created.Comment.UID)

	editResp, editBS := patchJSON(t, ts, issueURL(pid, num, "comments/"+created.Comment.UID),
		map[string]any{"actor": "redactor", "body": "[redacted]"})
	require.Equal(t, 200, editResp.StatusCode, string(editBS))
	assert.Contains(t, string(editBS), `"body":"[redacted]"`)
	assert.Contains(t, string(editBS), `"type":"issue.comment_edited"`)
	assert.NotContains(t, string(editBS), "token=leaked")
}

type moveIssueBeforeCommentEditStore struct {
	db.Storage
	toProjectID int64
	moved       bool
}

func withMoveIssueBeforeCommentEditStore(target **moveIssueBeforeCommentEditStore) serverOption {
	return func(cfg *httpd.Config) {
		wrapped := &moveIssueBeforeCommentEditStore{Storage: cfg.DB}
		*target = wrapped
		cfg.DB = wrapped
	}
}

func (s *moveIssueBeforeCommentEditStore) EditComment(
	ctx context.Context, in db.EditCommentParams,
) (db.Comment, *db.Event, bool, error) {
	if !s.moved && s.toProjectID != 0 {
		issue, err := s.IssueByID(ctx, in.IssueID)
		if err != nil {
			return db.Comment{}, nil, false, err
		}
		_, err = s.MoveIssueProject(ctx, db.MoveIssueProjectIn{
			IssueID: issue.ID, FromProjectID: issue.ProjectID, ToProjectID: s.toProjectID,
			IfMatchRev: issue.Revision, Actor: "coordinator",
		})
		if err != nil {
			return db.Comment{}, nil, false, err
		}
		s.moved = true
	}
	return s.Storage.EditComment(ctx, in)
}

func TestCommentEditPublishesCommittedProjectAfterConcurrentMove(t *testing.T) {
	t.Run("changed body", func(t *testing.T) {
		checkCommentEditPublishesCommittedProjectAfterConcurrentMove(t, "Redacted evidence")
	})
	t.Run("unchanged body", func(t *testing.T) {
		checkCommentEditPublishesCommittedProjectAfterConcurrentMove(t, concurrentMoveOriginalBody)
	})
}

const concurrentMoveOriginalBody = "Original evidence"

func checkCommentEditPublishesCommittedProjectAfterConcurrentMove(t *testing.T, body string) {
	t.Helper()
	broadcaster := httpd.NewEventBroadcaster()
	var wrapped *moveIssueBeforeCommentEditStore
	h, sourceProjectID := bootstrapProject(
		t,
		withBroadcaster(broadcaster),
		withMoveIssueBeforeCommentEditStore(&wrapped),
	)
	issue, _, err := h.DB().CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: sourceProjectID, Title: "Movable issue", Author: "worker",
	})
	require.NoError(t, err)
	comment, _, err := h.DB().CreateComment(t.Context(), db.CreateCommentParams{
		IssueID: issue.ID, Author: "reviewer", Body: concurrentMoveOriginalBody,
	})
	require.NoError(t, err)
	target, err := h.DB().CreateProject(t.Context(), "hub-project")
	require.NoError(t, err)
	wrapped.toProjectID = target.ID
	sub := broadcaster.Subscribe(httpd.SubFilter{ProjectID: target.ID})
	defer sub.Unsub()

	resp, responseBody := patchJSON(t, h.ts.(*httptest.Server),
		daemontest.IssueURLRef(sourceProjectID, issue.ShortID, "comments/"+comment.UID),
		map[string]any{"actor": "redactor", "body": body},
	)
	require.Equalf(t, http.StatusOK, resp.StatusCode, "edit comment: %s", responseBody)
	require.True(t, wrapped.moved)
	if body == concurrentMoveOriginalBody {
		// An unchanged body is a no-op edit: nothing commits, so nothing publishes.
		var edited struct {
			Changed bool `json:"changed"`
		}
		require.NoError(t, json.Unmarshal(responseBody, &edited))
		require.False(t, edited.Changed)
		select {
		case msg := <-sub.Ch:
			t.Fatalf("no-op edit published %+v", msg.Event)
		default:
		}
		return
	}
	select {
	case msg := <-sub.Ch:
		require.NotNil(t, msg.Event)
		require.Equal(t, target.ID, msg.ProjectID)
		require.Equal(t, target.ID, msg.Event.ProjectID)
		require.Equal(t, "issue.comment_edited", msg.Event.Type)
	case <-time.After(time.Second):
		t.Fatal("destination project did not receive the committed comment edit event")
	}
}

func TestCommentEndpoint_RejectsEditingExternallyOwnedComment(t *testing.T) {
	h, ts, pid, issueID := bootstrapProjectWithIssue(t)
	observedAt := time.Date(2026, 8, 23, 9, 0, 0, 0, time.UTC)
	binding, _, err := h.DB().CreateExternalRootBinding(t.Context(), db.CreateExternalRootBindingParams{
		ProjectID: pid, IssueID: issueID, ConnectorInstance: "example-connector",
		ExternalRootKey: "external-root", ExternalAccountKey: "external-account",
		Actor: "connector:example-connector", ReceiveCommentsAfter: observedAt,
	})
	require.NoError(t, err)
	claimed, acquired, err := h.DB().ClaimExternalRootBinding(
		t.Context(), binding.ID, "projection-claim", observedAt, observedAt.Add(-time.Minute),
	)
	require.NoError(t, err)
	require.True(t, acquired)
	comment, _, _, err := h.DB().UpsertExternalCommentProjection(t.Context(), db.ExternalCommentProjectionParams{
		BindingID: claimed.ID, ClaimToken: claimed.ClaimToken,
		ExternalID: "external-comment", ExternalRevision: "revision-1",
		Body: "Provider-owned comment", ExternalActorID: "external-actor",
		ExternalActorName: "External author", ExternalCreatedAt: observedAt,
		ExternalUpdatedAt: observedAt, IntegrationActor: "connector:example-connector",
	})
	require.NoError(t, err)

	resp, body := patchJSON(t, ts, issueURL(pid, issueID, "comments/"+comment.UID),
		map[string]any{"actor": "redactor", "body": "local replacement"})

	daemontest.AssertAPIError(t, resp.StatusCode, body, 409, "external_comment_content_owned")
}

func TestActionsClose_ReopenRoundtrip(t *testing.T) {
	_, ts, pid, num := bootstrapProjectWithIssue(t)

	resp, bs := daemontest.PostJSON(t, ts, issueURL(pid, num, "actions/close"),
		map[string]any{
			"actor":   "agent",
			"reason":  "wontfix",
			"message": "Decided not to fix this; out of scope for this milestone and not aligned with roadmap.",
		})
	require.Equal(t, 200, resp.StatusCode, string(bs))
	assert.Contains(t, string(bs), `"status":"closed"`)
	assert.Contains(t, string(bs), `"closed_reason":"wontfix"`)

	resp2, bs2 := daemontest.PostJSON(t, ts, issueURL(pid, num, "actions/reopen"),
		map[string]any{"actor": "agent"})
	require.Equal(t, 200, resp2.StatusCode, string(bs2))
	assert.Contains(t, string(bs2), `"status":"open"`)
}

func TestActionsClose_RejectsUnsupportedReason(t *testing.T) {
	_, ts, pid, num := bootstrapProjectWithIssue(t)

	resp, bs := daemontest.PostJSON(t, ts, issueURL(pid, num, "actions/close"),
		map[string]any{"actor": "agent", "reason": "obsolete"})
	daemontest.AssertAPIError(t, resp.StatusCode, bs, 400, "validation")
}

func TestActionsClose_AlreadyClosedIsNoOpEnvelope(t *testing.T) {
	_, ts, pid, num := bootstrapProjectWithIssue(t)
	body := map[string]any{
		"actor":   "agent",
		"reason":  "wontfix",
		"message": "Decided not to fix this; out of scope for this milestone and not aligned with roadmap.",
	}
	_, _ = daemontest.PostJSON(t, ts, issueURL(pid, num, "actions/close"), body)

	resp, bs := daemontest.PostJSON(t, ts, issueURL(pid, num, "actions/close"), body)
	require.Equal(t, 200, resp.StatusCode, string(bs))
	assert.Contains(t, string(bs), `"changed":false`)
	assert.Contains(t, string(bs), `"event":null`)
}

func TestCreateComment_BlankActorIs400(t *testing.T) {
	_, ts, pid, num := bootstrapProjectWithIssue(t)

	resp, bs := daemontest.PostJSON(t, ts, issueURL(pid, num, "comments"),
		map[string]any{"actor": "   ", "body": "hi"})
	daemontest.AssertAPIError(t, resp.StatusCode, bs, 400, "validation")
}

func TestCloseIssue_BlankActorIs400(t *testing.T) {
	_, ts, pid, num := bootstrapProjectWithIssue(t)

	resp, bs := daemontest.PostJSON(t, ts, issueURL(pid, num, "actions/close"),
		map[string]any{"actor": "   "})
	daemontest.AssertAPIError(t, resp.StatusCode, bs, 400, "validation")
}

func TestReopenIssue_BlankActorIs400(t *testing.T) {
	_, ts, pid, num := bootstrapProjectWithIssue(t)

	resp, bs := daemontest.PostJSON(t, ts, issueURL(pid, num, "actions/reopen"),
		map[string]any{"actor": "   "})
	daemontest.AssertAPIError(t, resp.StatusCode, bs, 400, "validation")
}

func TestCommentEndpoint_IdempotencyKeyIsScopedToIssue(t *testing.T) {
	h, ts, pid, firstIssueID := bootstrapProjectWithIssue(t)
	second, _, err := h.DB().CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: pid, Title: "second issue", Author: "agent",
	})
	require.NoError(t, err)
	body := map[string]any{"actor": "agent", "body": "same body"}
	headers := map[string]string{"Idempotency-Key": "shared-key"}

	first := postWithHeader(t, ts, issueURL(pid, firstIssueID, "comments"), headers, body)
	requireOK(t, first)
	var firstOut struct {
		Comment struct {
			UID string `json:"uid"`
		} `json:"comment"`
	}
	require.NoError(t, json.Unmarshal(first.body, &firstOut))

	other := postWithHeader(t, ts, daemontest.IssueURLRef(pid, second.ShortID, "comments"), headers, body)
	requireOK(t, other)
	var otherOut struct {
		Comment struct {
			UID string `json:"uid"`
		} `json:"comment"`
		Changed bool `json:"changed"`
	}
	require.NoError(t, json.Unmarshal(other.body, &otherOut))
	assert.True(t, otherOut.Changed, "a key used on another issue must not replay the first issue's comment")
	assert.NotEqual(t, firstOut.Comment.UID, otherOut.Comment.UID)
	comments, err := h.DB().CommentsByIssue(t.Context(), second.ID)
	require.NoError(t, err)
	require.Len(t, comments, 1)
}

func TestCommentEndpoint_IdempotencyReplayRequiresRelatedProject(t *testing.T) {
	h, ts, pid, issueID := bootstrapProjectWithIssue(t)
	issue, err := h.DB().IssueByID(t.Context(), issueID)
	require.NoError(t, err)
	body := map[string]any{"actor": "agent", "body": "first comment"}
	headers := map[string]string{"Idempotency-Key": "comment-request-unrelated-route"}
	requireOK(t, postWithHeader(t, ts, daemontest.IssueURLRef(pid, issue.UID, "comments"), headers, body))

	unrelated, err := h.DB().CreateProject(t.Context(), "unrelated-project")
	require.NoError(t, err)
	retry := postWithHeader(t, ts, daemontest.IssueURLRef(unrelated.ID, issue.UID, "comments"), headers, body)
	daemontest.AssertAPIError(t, retry.status, retry.body, http.StatusNotFound, "issue_not_found")
}

func TestCommentEndpoint_IdempotencyReplayRejectsArchivedCurrentProject(t *testing.T) {
	h, ts, sourceProjectID, issueID := bootstrapProjectWithIssue(t)
	issue, err := h.DB().IssueByID(t.Context(), issueID)
	require.NoError(t, err)
	body := map[string]any{"actor": "agent", "body": "first comment"}
	headers := map[string]string{"Idempotency-Key": "comment-request-then-archive"}
	path := daemontest.IssueURLRef(sourceProjectID, issue.UID, "comments")
	requireOK(t, postWithHeader(t, ts, path, headers, body))

	target, err := h.DB().CreateProject(t.Context(), "archived-target")
	require.NoError(t, err)
	issue, err = h.DB().IssueByID(t.Context(), issueID)
	require.NoError(t, err)
	_, err = h.DB().MoveIssueProject(t.Context(), db.MoveIssueProjectIn{
		IssueID: issue.ID, FromProjectID: sourceProjectID, ToProjectID: target.ID,
		IfMatchRev: issue.Revision, Actor: "coordinator",
	})
	require.NoError(t, err)
	archiveProject(t, h, target.ID, true)

	retry := postWithHeader(t, ts, path, headers, body)
	daemontest.AssertAPIError(t, retry.status, retry.body, http.StatusNotFound, "project_not_found")
}

func TestCommentEndpoint_IdempotencyReplaysShortIDRetryAfterMove(t *testing.T) {
	h, ts, sourceProjectID, issueID := bootstrapProjectWithIssue(t)
	body := map[string]any{"actor": "agent", "body": "first comment", "teammate": "reviewer-7"}
	headers := map[string]string{"Idempotency-Key": "short-id-comment-then-move"}
	path := issueURL(sourceProjectID, issueID, "comments")
	requireOK(t, postWithHeader(t, ts, path, headers, body))

	target, err := h.DB().CreateProject(t.Context(), "target-project")
	require.NoError(t, err)
	issue, err := h.DB().IssueByID(t.Context(), issueID)
	require.NoError(t, err)
	_, err = h.DB().MoveIssueProject(t.Context(), db.MoveIssueProjectIn{
		IssueID: issue.ID, FromProjectID: sourceProjectID, ToProjectID: target.ID,
		IfMatchRev: issue.Revision, Actor: "coordinator",
	})
	require.NoError(t, err)

	retry := postWithHeader(t, ts, path, headers, body)
	requireOK(t, retry)
	assert.Contains(t, string(retry.body), `"teammate":"reviewer-7"`)
	changedBody := map[string]any{"actor": "agent", "body": "first comment", "teammate": "implementer-3"}
	mismatch := postWithHeader(t, ts, daemontest.IssueURLRef(target.ID, issue.UID, "comments"), headers, changedBody)
	assert.Equal(t, 409, mismatch.status, string(mismatch.body))
	var reused struct {
		Changed bool `json:"changed"`
		Issue   struct {
			ProjectID int64 `json:"project_id"`
		} `json:"issue"`
	}
	require.NoError(t, json.Unmarshal(retry.body, &reused))
	assert.False(t, reused.Changed)
	assert.Equal(t, target.ID, reused.Issue.ProjectID)
	comments, err := h.DB().CommentsByIssue(t.Context(), issueID)
	require.NoError(t, err)
	require.Len(t, comments, 1)
}

func TestCommentEndpoint_IdempotencyReplayRejectsSoftDeletedIssue(t *testing.T) {
	h, ts, pid, issueID := bootstrapProjectWithIssue(t)
	issue, err := h.DB().IssueByID(t.Context(), issueID)
	require.NoError(t, err)
	body := map[string]any{"actor": "agent", "body": "first comment"}
	headers := map[string]string{"Idempotency-Key": "comment-then-delete"}
	path := daemontest.IssueURLRef(pid, issue.UID, "comments")
	requireOK(t, postWithHeader(t, ts, path, headers, body))

	_, _, _, err = h.DB().SoftDeleteIssue(t.Context(), issueID, "agent", "")
	require.NoError(t, err)

	retry := postWithHeader(t, ts, path, headers, body)
	daemontest.AssertAPIError(t, retry.status, retry.body, http.StatusNotFound, "issue_not_found")
}
