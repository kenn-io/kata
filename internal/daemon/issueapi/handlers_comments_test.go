package issueapi_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/commentref"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

func TestCommentEndpoint_AppendsAndEmitsEvent(t *testing.T) {
	_, ts, pid, num := daemontest.BootstrapProjectWithIssue(t)

	resp, bs := daemontest.PostJSON(t, ts, daemontest.IssueURL(pid, num, "comments"),
		map[string]any{"actor": "agent", "body": "first comment"})
	require.Equal(t, 200, resp.StatusCode, string(bs))
	assert.Contains(t, string(bs), `"body":"first comment"`)
	assert.Contains(t, string(bs), `"type":"issue.commented"`)
}

func TestCommentEndpoint_IdempotencyReusesCommittedComment(t *testing.T) {
	h, ts, pid, issueID := daemontest.BootstrapProjectWithIssue(t)
	path := daemontest.IssueURL(pid, issueID, "comments")
	body := map[string]any{"actor": "agent", "body": "first comment"}
	headers := map[string]string{"Idempotency-Key": "comment-request-1"}

	first := daemontest.PostWithHeader(t, ts, path, headers, body)
	daemontest.RequireOK(t, first)
	var created struct {
		Comment struct {
			UID string `json:"uid"`
		} `json:"comment"`
	}
	require.NoError(t, json.Unmarshal(first.Body, &created))
	require.NotEmpty(t, created.Comment.UID)

	second := daemontest.PostWithHeader(t, ts, path, headers, body)
	daemontest.RequireOK(t, second)
	var reused struct {
		Comment struct {
			UID string `json:"uid"`
		} `json:"comment"`
		Event   *struct{} `json:"event"`
		Changed bool      `json:"changed"`
	}
	require.NoError(t, json.Unmarshal(second.Body, &reused))
	assert.Equal(t, created.Comment.UID, reused.Comment.UID)
	assert.Nil(t, reused.Event)
	assert.False(t, reused.Changed)

	// A later edit of the comment does not make the retry a new request.
	resp, bs := daemontest.PatchJSON(t, ts, path+"/"+created.Comment.UID, map[string]any{"actor": "agent", "body": "corrected comment"})
	require.Equal(t, http.StatusOK, resp.StatusCode, string(bs))
	third := daemontest.PostWithHeader(t, ts, path, headers, body)
	daemontest.RequireOK(t, third)
	require.NoError(t, json.Unmarshal(third.Body, &reused))
	assert.Equal(t, created.Comment.UID, reused.Comment.UID)
	assert.Nil(t, reused.Event)
	assert.False(t, reused.Changed)

	comments, err := h.DB().CommentsByIssue(t.Context(), issueID)
	require.NoError(t, err)
	require.Len(t, comments, 1)
	assert.Equal(t, "corrected comment", comments[0].Body)
}

func TestCommentEndpoint_IdempotencyReplaysCommittedCommentAfterMove(t *testing.T) {
	h, ts, sourceProjectID, issueID := daemontest.BootstrapProjectWithIssue(t)
	issue, err := h.DB().IssueByID(t.Context(), issueID)
	require.NoError(t, err)
	body := map[string]any{"actor": "agent", "body": "first comment", "teammate": "reviewer-7"}
	headers := map[string]string{"Idempotency-Key": "comment-request-then-move"}

	first := daemontest.PostWithHeader(t, ts, daemontest.IssueURLRef(sourceProjectID, issue.UID, "comments"), headers, body)
	daemontest.RequireOK(t, first)
	target, err := h.DB().CreateProject(t.Context(), "target-project")
	require.NoError(t, err)
	issue, err = h.DB().IssueByID(t.Context(), issueID)
	require.NoError(t, err)
	_, err = h.DB().MoveIssueProject(t.Context(), db.MoveIssueProjectIn{
		IssueID: issue.ID, FromProjectID: sourceProjectID, ToProjectID: target.ID,
		IfMatchRev: issue.Revision, Actor: "coordinator",
	})
	require.NoError(t, err)

	retry := daemontest.PostWithHeader(t, ts, daemontest.IssueURLRef(target.ID, issue.UID, "comments"), headers, body)
	daemontest.RequireOK(t, retry)
	assert.Contains(t, string(retry.Body), `"teammate":"reviewer-7"`)
	changedBody := map[string]any{"actor": "agent", "body": "first comment", "teammate": "implementer-3"}
	mismatch := daemontest.PostWithHeader(t, ts, daemontest.IssueURLRef(target.ID, issue.UID, "comments"), headers, changedBody)
	assert.Equal(t, 409, mismatch.Status, string(mismatch.Body))
	var reused struct {
		Changed bool `json:"changed"`
	}
	require.NoError(t, json.Unmarshal(retry.Body, &reused))
	assert.False(t, reused.Changed)
	comments, err := h.DB().CommentsByIssue(t.Context(), issueID)
	require.NoError(t, err)
	require.Len(t, comments, 1)
}

func TestCommentEndpoint_IdempotencyReauthorizesMovedIssue(t *testing.T) {
	dbh, initialServer, sourceProjectID, issueID := daemontest.BootstrapProjectWithIssue(t)
	issue, err := dbh.DB().IssueByID(t.Context(), issueID)
	require.NoError(t, err)
	body := map[string]any{"actor": "agent", "body": "first comment", "teammate": "reviewer-7"}
	headers := map[string]string{"Idempotency-Key": "comment-request-before-move"}
	path := daemontest.IssueURLRef(sourceProjectID, issue.UID, "comments")
	daemontest.RequireOK(t, daemontest.PostWithHeader(t, initialServer, path, headers, body))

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

	retry := daemontest.PostWithHeader(t, hostServer, path, headers, body)
	daemontest.AssertAPIError(t, retry.Status, retry.Body, http.StatusNotFound, "not_found")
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
			h, initialServer, projectID, sourceIssueID := daemontest.BootstrapProjectWithIssue(t)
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
				created := daemontest.PostWithHeader(t, initialServer, daemontest.IssueURL(projectID, sourceIssueID, "comments"),
					map[string]string{"Idempotency-Key": idempotencyKey}, writeBody)
				daemontest.RequireOK(t, created)
				var result struct {
					Comment struct {
						UID string `json:"uid"`
					} `json:"comment"`
				}
				require.NoError(t, json.Unmarshal(created.Body, &result))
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
				daemontest.IssueURL(projectID, sourceIssueID, ""), nil, nil)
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
					daemontest.IssueURL(projectID, sourceIssueID, "comments/"+replyUID),
					map[string]any{"actor": "agent", "body": "Edited response"}, nil)
			} else {
				response, responseBody = daemontest.DoReq(t, hostServer, http.MethodPost,
					daemontest.IssueURL(projectID, sourceIssueID, "comments"), writeBody,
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
	h, _, projectID, sourceIssueID := daemontest.BootstrapProjectWithIssue(t)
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
		daemontest.IssueURL(projectID, sourceIssueID, "")+"?include_deleted=true", nil, nil)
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
	_, ts, pid, issueID := daemontest.BootstrapProjectWithIssue(t)
	path := daemontest.IssueURL(pid, issueID, "comments")
	headers := map[string]string{"Idempotency-Key": "comment-request-1"}

	first := daemontest.PostWithHeader(t, ts, path, headers,
		map[string]any{"actor": "agent", "body": "first comment"})
	daemontest.RequireOK(t, first)
	second := daemontest.PostWithHeader(t, ts, path, headers,
		map[string]any{"actor": "agent", "body": "different comment"})

	daemontest.AssertAPIError(t, second.Status, second.Body, 409, "idempotency_mismatch")
}

func TestCommentEndpoint_EditsCommentAndEmitsEvent(t *testing.T) {
	_, ts, pid, num := daemontest.BootstrapProjectWithIssue(t)

	resp, bs := daemontest.PostJSON(t, ts, daemontest.IssueURL(pid, num, "comments"),
		map[string]any{"actor": "agent", "body": "token=leaked"})
	require.Equal(t, 200, resp.StatusCode, string(bs))
	var created struct {
		Comment struct {
			UID string `json:"uid"`
		} `json:"comment"`
	}
	require.NoError(t, json.Unmarshal(bs, &created))
	require.NotEmpty(t, created.Comment.UID)

	editResp, editBS := daemontest.PatchJSON(t, ts, daemontest.IssueURL(pid, num, "comments/"+created.Comment.UID),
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

func withMoveIssueBeforeCommentEditStore(target **moveIssueBeforeCommentEditStore) daemontest.ServerOption {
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
	h, sourceProjectID := daemontest.BootstrapProject(
		t,
		daemontest.WithBroadcaster(broadcaster),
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

	resp, responseBody := daemontest.PatchJSON(t, h.Ts.(*httptest.Server),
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
	h, ts, pid, issueID := daemontest.BootstrapProjectWithIssue(t)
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

	resp, body := daemontest.PatchJSON(t, ts, daemontest.IssueURL(pid, issueID, "comments/"+comment.UID),
		map[string]any{"actor": "redactor", "body": "local replacement"})

	daemontest.AssertAPIError(t, resp.StatusCode, body, 409, "external_comment_content_owned")
}

func TestActionsClose_ReopenRoundtrip(t *testing.T) {
	_, ts, pid, num := daemontest.BootstrapProjectWithIssue(t)

	resp, bs := daemontest.PostJSON(t, ts, daemontest.IssueURL(pid, num, "actions/close"),
		map[string]any{
			"actor":   "agent",
			"reason":  "wontfix",
			"message": "Decided not to fix this; out of scope for this milestone and not aligned with roadmap.",
		})
	require.Equal(t, 200, resp.StatusCode, string(bs))
	assert.Contains(t, string(bs), `"status":"closed"`)
	assert.Contains(t, string(bs), `"closed_reason":"wontfix"`)

	resp2, bs2 := daemontest.PostJSON(t, ts, daemontest.IssueURL(pid, num, "actions/reopen"),
		map[string]any{"actor": "agent"})
	require.Equal(t, 200, resp2.StatusCode, string(bs2))
	assert.Contains(t, string(bs2), `"status":"open"`)
}

func TestActionsClose_RejectsUnsupportedReason(t *testing.T) {
	_, ts, pid, num := daemontest.BootstrapProjectWithIssue(t)

	resp, bs := daemontest.PostJSON(t, ts, daemontest.IssueURL(pid, num, "actions/close"),
		map[string]any{"actor": "agent", "reason": "obsolete"})
	daemontest.AssertAPIError(t, resp.StatusCode, bs, 400, "validation")
}

func TestActionsClose_AlreadyClosedIsNoOpEnvelope(t *testing.T) {
	_, ts, pid, num := daemontest.BootstrapProjectWithIssue(t)
	body := map[string]any{
		"actor":   "agent",
		"reason":  "wontfix",
		"message": "Decided not to fix this; out of scope for this milestone and not aligned with roadmap.",
	}
	_, _ = daemontest.PostJSON(t, ts, daemontest.IssueURL(pid, num, "actions/close"), body)

	resp, bs := daemontest.PostJSON(t, ts, daemontest.IssueURL(pid, num, "actions/close"), body)
	require.Equal(t, 200, resp.StatusCode, string(bs))
	assert.Contains(t, string(bs), `"changed":false`)
	assert.Contains(t, string(bs), `"event":null`)
}

// A retry of a finished close must not fail on rules that only a real state
// change has to meet: here an open child and a payload that would not validate.
func TestActionsClose_AlreadyClosedSkipsGuardsAndValidation(t *testing.T) {
	h, ts, pid, parent := daemontest.BootstrapProjectWithIssue(t)
	path := daemontest.IssueURL(pid, parent, "actions/close")
	valid := map[string]any{
		"actor": "agent", "reason": "wontfix",
		"message": "Decided not to fix this; out of scope for this milestone and not aligned with roadmap.",
	}
	resp, bs := daemontest.PostJSON(t, ts, path, valid)
	require.Equal(t, 200, resp.StatusCode, string(bs))
	child, _, err := h.DB().CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: pid, Title: "late child", Author: "agent"})
	require.NoError(t, err)
	resp, bs = daemontest.PatchJSON(t, ts, daemontest.IssueURL(pid, child.ID, ""), map[string]any{
		"actor": "agent", "links_delta": map[string]any{"set_parent": daemontest.IssueRefByID(t, h, parent)},
	})
	require.Equal(t, 200, resp.StatusCode, string(bs))

	for name, body := range map[string]map[string]any{
		"open child":          valid,
		"no message or proof": {"actor": "agent", "reason": "done"},
	} {
		t.Run(name, func(t *testing.T) {
			resp, bs := daemontest.PostJSON(t, ts, path, body)
			require.Equal(t, 200, resp.StatusCode, string(bs))
			var out api.MutationResponse
			require.NoError(t, json.Unmarshal(bs, &out.Body))
			assert.False(t, out.Body.Changed)
			assert.Nil(t, out.Body.Event)
			assert.Equal(t, "closed", out.Body.Issue.Status)
			require.NotNil(t, out.Body.Issue.ClosedReason)
			assert.Equal(t, "wontfix", *out.Body.Issue.ClosedReason)
		})
	}
}

func TestCreateComment_BlankActorIs400(t *testing.T) {
	_, ts, pid, num := daemontest.BootstrapProjectWithIssue(t)

	resp, bs := daemontest.PostJSON(t, ts, daemontest.IssueURL(pid, num, "comments"),
		map[string]any{"actor": "   ", "body": "hi"})
	daemontest.AssertAPIError(t, resp.StatusCode, bs, 400, "validation")
}

func TestCloseIssue_BlankActorIs400(t *testing.T) {
	_, ts, pid, num := daemontest.BootstrapProjectWithIssue(t)

	resp, bs := daemontest.PostJSON(t, ts, daemontest.IssueURL(pid, num, "actions/close"),
		map[string]any{"actor": "   "})
	daemontest.AssertAPIError(t, resp.StatusCode, bs, 400, "validation")
}

func TestReopenIssue_BlankActorIs400(t *testing.T) {
	_, ts, pid, num := daemontest.BootstrapProjectWithIssue(t)

	resp, bs := daemontest.PostJSON(t, ts, daemontest.IssueURL(pid, num, "actions/reopen"),
		map[string]any{"actor": "   "})
	daemontest.AssertAPIError(t, resp.StatusCode, bs, 400, "validation")
}

func TestCommentEndpoint_IdempotencyKeyIsScopedToIssue(t *testing.T) {
	h, ts, pid, firstIssueID := daemontest.BootstrapProjectWithIssue(t)
	second, _, err := h.DB().CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: pid, Title: "second issue", Author: "agent",
	})
	require.NoError(t, err)
	body := map[string]any{"actor": "agent", "body": "same body"}
	headers := map[string]string{"Idempotency-Key": "shared-key"}

	first := daemontest.PostWithHeader(t, ts, daemontest.IssueURL(pid, firstIssueID, "comments"), headers, body)
	daemontest.RequireOK(t, first)
	var firstOut struct {
		Comment struct {
			UID string `json:"uid"`
		} `json:"comment"`
	}
	require.NoError(t, json.Unmarshal(first.Body, &firstOut))

	other := daemontest.PostWithHeader(t, ts, daemontest.IssueURLRef(pid, second.ShortID, "comments"), headers, body)
	daemontest.RequireOK(t, other)
	var otherOut struct {
		Comment struct {
			UID string `json:"uid"`
		} `json:"comment"`
		Changed bool `json:"changed"`
	}
	require.NoError(t, json.Unmarshal(other.Body, &otherOut))
	assert.True(t, otherOut.Changed, "a key used on another issue must not replay the first issue's comment")
	assert.NotEqual(t, firstOut.Comment.UID, otherOut.Comment.UID)
	comments, err := h.DB().CommentsByIssue(t.Context(), second.ID)
	require.NoError(t, err)
	require.Len(t, comments, 1)
}

func TestCommentEndpoint_IdempotencyReplayRequiresRelatedProject(t *testing.T) {
	h, ts, pid, issueID := daemontest.BootstrapProjectWithIssue(t)
	issue, err := h.DB().IssueByID(t.Context(), issueID)
	require.NoError(t, err)
	body := map[string]any{"actor": "agent", "body": "first comment"}
	headers := map[string]string{"Idempotency-Key": "comment-request-unrelated-route"}
	daemontest.RequireOK(t, daemontest.PostWithHeader(t, ts, daemontest.IssueURLRef(pid, issue.UID, "comments"), headers, body))

	unrelated, err := h.DB().CreateProject(t.Context(), "unrelated-project")
	require.NoError(t, err)
	retry := daemontest.PostWithHeader(t, ts, daemontest.IssueURLRef(unrelated.ID, issue.UID, "comments"), headers, body)
	daemontest.AssertAPIError(t, retry.Status, retry.Body, http.StatusNotFound, "issue_not_found")
}

func TestCommentEndpoint_IdempotencyReplayRejectsArchivedCurrentProject(t *testing.T) {
	h, ts, sourceProjectID, issueID := daemontest.BootstrapProjectWithIssue(t)
	issue, err := h.DB().IssueByID(t.Context(), issueID)
	require.NoError(t, err)
	body := map[string]any{"actor": "agent", "body": "first comment"}
	headers := map[string]string{"Idempotency-Key": "comment-request-then-archive"}
	path := daemontest.IssueURLRef(sourceProjectID, issue.UID, "comments")
	daemontest.RequireOK(t, daemontest.PostWithHeader(t, ts, path, headers, body))

	target, err := h.DB().CreateProject(t.Context(), "archived-target")
	require.NoError(t, err)
	issue, err = h.DB().IssueByID(t.Context(), issueID)
	require.NoError(t, err)
	_, err = h.DB().MoveIssueProject(t.Context(), db.MoveIssueProjectIn{
		IssueID: issue.ID, FromProjectID: sourceProjectID, ToProjectID: target.ID,
		IfMatchRev: issue.Revision, Actor: "coordinator",
	})
	require.NoError(t, err)
	daemontest.ArchiveProject(t, h, target.ID, true)

	retry := daemontest.PostWithHeader(t, ts, path, headers, body)
	daemontest.AssertAPIError(t, retry.Status, retry.Body, http.StatusNotFound, "project_not_found")
}

func TestCommentEndpoint_IdempotencyReplaysShortIDRetryAfterMove(t *testing.T) {
	h, ts, sourceProjectID, issueID := daemontest.BootstrapProjectWithIssue(t)
	body := map[string]any{"actor": "agent", "body": "first comment", "teammate": "reviewer-7"}
	headers := map[string]string{"Idempotency-Key": "short-id-comment-then-move"}
	path := daemontest.IssueURL(sourceProjectID, issueID, "comments")
	daemontest.RequireOK(t, daemontest.PostWithHeader(t, ts, path, headers, body))

	target, err := h.DB().CreateProject(t.Context(), "target-project")
	require.NoError(t, err)
	issue, err := h.DB().IssueByID(t.Context(), issueID)
	require.NoError(t, err)
	_, err = h.DB().MoveIssueProject(t.Context(), db.MoveIssueProjectIn{
		IssueID: issue.ID, FromProjectID: sourceProjectID, ToProjectID: target.ID,
		IfMatchRev: issue.Revision, Actor: "coordinator",
	})
	require.NoError(t, err)

	retry := daemontest.PostWithHeader(t, ts, path, headers, body)
	daemontest.RequireOK(t, retry)
	assert.Contains(t, string(retry.Body), `"teammate":"reviewer-7"`)
	changedBody := map[string]any{"actor": "agent", "body": "first comment", "teammate": "implementer-3"}
	mismatch := daemontest.PostWithHeader(t, ts, daemontest.IssueURLRef(target.ID, issue.UID, "comments"), headers, changedBody)
	assert.Equal(t, 409, mismatch.Status, string(mismatch.Body))
	var reused struct {
		Changed bool `json:"changed"`
		Issue   struct {
			ProjectID int64 `json:"project_id"`
		} `json:"issue"`
	}
	require.NoError(t, json.Unmarshal(retry.Body, &reused))
	assert.False(t, reused.Changed)
	assert.Equal(t, target.ID, reused.Issue.ProjectID)
	comments, err := h.DB().CommentsByIssue(t.Context(), issueID)
	require.NoError(t, err)
	require.Len(t, comments, 1)
}

func TestCommentEndpoint_IdempotencyReplayRejectsSoftDeletedIssue(t *testing.T) {
	h, ts, pid, issueID := daemontest.BootstrapProjectWithIssue(t)
	issue, err := h.DB().IssueByID(t.Context(), issueID)
	require.NoError(t, err)
	body := map[string]any{"actor": "agent", "body": "first comment"}
	headers := map[string]string{"Idempotency-Key": "comment-then-delete"}
	path := daemontest.IssueURLRef(pid, issue.UID, "comments")
	daemontest.RequireOK(t, daemontest.PostWithHeader(t, ts, path, headers, body))

	_, _, _, err = h.DB().SoftDeleteIssue(t.Context(), issueID, "agent", "")
	require.NoError(t, err)

	retry := daemontest.PostWithHeader(t, ts, path, headers, body)
	daemontest.AssertAPIError(t, retry.Status, retry.Body, http.StatusNotFound, "issue_not_found")
}
