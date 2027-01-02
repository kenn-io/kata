package issueapi_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/commentref"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/db"
)

func TestTypedCommentWriteAndDuplicate(t *testing.T) {
	h, ts, pid, id := daemontest.BootstrapProjectWithIssue(t)
	target, _, err := h.DB().CreateComment(t.Context(), db.CreateCommentParams{IssueID: id, Author: "finder", Body: "Finding"})
	require.NoError(t, err)
	path := daemontest.IssueURL(pid, id, "comments")
	body := map[string]any{"actor": "worker", "body": "Answer", "reply_to": "c:" + strings.ToLower(target.UID[20:]), "kind": "reply", "teammate": "reviewer"}
	first := daemontest.PostWithHeader(t, ts, path, nil, body)
	daemontest.RequireOK(t, first)
	var result struct{ Comment db.Comment }
	require.NoError(t, json.Unmarshal(first.Body, &result))
	require.Equal(t, target.UID, result.Comment.ReplyToUID)
	require.Equal(t, "reply", result.Comment.ReplyKind)
	duplicate := daemontest.PostWithHeader(t, ts, path, nil, body)
	require.Equal(t, 409, duplicate.Status, string(duplicate.Body))
	require.Contains(t, string(duplicate.Body), "duplicate_reply")
	require.Contains(t, string(duplicate.Body), "c:")
	var failure struct{ Error struct{ Message string } }
	require.NoError(t, json.Unmarshal(duplicate.Body, &failure))
	require.Contains(t, failure.Error.Message, "c:", "clients must be able to show the visible existing reply handle in the error")
	body["force"] = true
	daemontest.RequireOK(t, daemontest.PostWithHeader(t, ts, path, nil, body))
	body["force"] = false
	body["kind"] = "confirm"
	body["body"] = strings.Repeat("é", 39)
	require.Equal(t, 400, daemontest.PostWithHeader(t, ts, path, nil, body).Status)
	body["body"] = strings.Repeat("é", 40)
	daemontest.RequireOK(t, daemontest.PostWithHeader(t, ts, path, nil, body))
}

func TestTypedCommentTargetsAndReceipts(t *testing.T) {
	for _, form := range []string{"full", "issue", "project"} {
		t.Run(form, func(t *testing.T) {
			h, ts, pid, id := daemontest.BootstrapProjectWithIssue(t)
			p, err := h.DB().ProjectByID(t.Context(), pid)
			require.NoError(t, err)
			targetIssue, _, err := h.DB().CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: pid, Author: "finder", Title: "Finding task"})
			require.NoError(t, err)
			target, _, err := h.DB().CreateComment(t.Context(), db.CreateCommentParams{IssueID: targetIssue.ID, Author: "finder", Body: "Finding"})
			require.NoError(t, err)
			ref := target.UID
			if form != "full" {
				ref = targetIssue.ShortID + ":" + strings.ToLower(target.UID[20:])
			}
			if form == "project" {
				ref = p.Name + "#" + ref
			}
			body := map[string]any{"actor": "worker", "body": "Answer", "reply_to": ref, "kind": "reply"}
			headers := map[string]string{"Idempotency-Key": "typed-reply"}
			path := daemontest.IssueURL(pid, id, "comments")
			first := daemontest.PostWithHeader(t, ts, path, headers, body)
			daemontest.RequireOK(t, first)
			require.Contains(t, string(first.Body), target.UID)
			_, err = h.DB().PurgeIssue(t.Context(), targetIssue.ID, "worker", nil)
			require.NoError(t, err)
			retry := daemontest.PostWithHeader(t, ts, path, headers, body)
			daemontest.RequireOK(t, retry)
			require.Contains(t, string(retry.Body), `"changed":false`)
			body["reply_to"] = strings.ToLower(target.UID)
			daemontest.RequireOK(t, daemontest.PostWithHeader(t, ts, path, headers, body))
			body["kind"] = "supersede"
			require.Equal(t, 409, daemontest.PostWithHeader(t, ts, path, headers, body).Status)
		})
	}
}

func TestCommentShowGraphSelectors(t *testing.T) {
	h, ts, pid, id := daemontest.BootstrapProjectWithIssue(t)
	issue, err := h.DB().IssueByID(t.Context(), id)
	require.NoError(t, err)
	target, _, err := h.DB().CreateComment(t.Context(), db.CreateCommentParams{IssueID: id, Author: "finder", Body: "Finding"})
	require.NoError(t, err)
	other, _, err := h.DB().CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: pid, Author: "worker", Title: "Reply task"})
	require.NoError(t, err)
	reply, _, err := h.DB().CreateComment(t.Context(), db.CreateCommentParams{IssueID: other.ID, Author: "worker", Body: "Answer", ReplyToUID: target.UID, ReplyKind: "reply"})
	require.NoError(t, err)
	get := func(query string) struct {
		Comments          []commentref.Record
		CommentsTruncated bool `json:"comments_truncated"`
	} {
		req, reqErr := http.NewRequestWithContext(t.Context(), http.MethodGet, fmt.Sprintf("%s/api/v1/projects/%d/issues/%s%s", ts.URL, pid, issue.ShortID, query), nil)
		require.NoError(t, reqErr)
		resp, err := ts.Client().Do(req)
		require.NoError(t, err)
		defer func() { require.NoError(t, resp.Body.Close()) }()
		require.Equal(t, 200, resp.StatusCode)
		var out struct {
			Comments          []commentref.Record
			CommentsTruncated bool `json:"comments_truncated"`
		}
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&out))
		return out
	}
	shown := get("")
	require.Len(t, shown.Comments, 1)
	require.NotEmpty(t, shown.Comments[0].Handle)
	require.Len(t, shown.Comments[0].Backlinks, 1)
	require.Equal(t, reply.UID, shown.Comments[0].Backlinks[0].UID)
	thread := get("?thread=" + target.UID)
	require.Len(t, thread.Comments, 2)
	require.Equal(t, reply.UID, thread.Comments[1].UID)
	inbound := get("?inbound=finder&kind=reply")
	require.Len(t, inbound.Comments, 1)
	require.Equal(t, reply.UID, inbound.Comments[0].UID)
	since := get("?thread=" + target.UID + "&since=" + target.UID)
	require.Len(t, since.Comments, 1)
	require.Equal(t, reply.UID, since.Comments[0].UID)
}

func TestCommentHandleEdit(t *testing.T) {
	h, ts, pid, id := daemontest.BootstrapProjectWithIssue(t)
	c, _, err := h.DB().CreateComment(t.Context(), db.CreateCommentParams{IssueID: id, Author: "worker", Body: "Before"})
	require.NoError(t, err)
	response, body := daemontest.PatchJSON(t, ts, daemontest.IssueURL(pid, id, "comments/c:"+strings.ToLower(c.UID[20:])), map[string]any{"actor": "worker", "body": "After"})
	require.Equal(t, 200, response.StatusCode, string(body))
	require.Contains(t, string(body), "edited_at")
}

func TestDeletedIssueCommentSelectors(t *testing.T) {
	h, ts, pid, id := daemontest.BootstrapProjectWithIssue(t)
	issue, err := h.DB().IssueByID(t.Context(), id)
	require.NoError(t, err)
	root, _, err := h.DB().CreateComment(t.Context(), db.CreateCommentParams{IssueID: id, Author: "finder", Body: "Finding"})
	require.NoError(t, err)
	reply, _, err := h.DB().CreateComment(t.Context(), db.CreateCommentParams{IssueID: id, Author: "worker", Body: "Answer", ReplyToUID: root.UID, ReplyKind: "reply"})
	require.NoError(t, err)
	_, _, _, err = h.DB().SoftDeleteIssue(t.Context(), id, "worker", "")
	require.NoError(t, err)
	req, reqErr := http.NewRequestWithContext(t.Context(), http.MethodGet, fmt.Sprintf("%s/api/v1/projects/%d/issues/%s?include_deleted=true&thread=%s&since=%s", ts.URL, pid, issue.ShortID, root.UID, root.UID), nil)
	require.NoError(t, reqErr)
	resp, err := ts.Client().Do(req)
	require.NoError(t, err)
	defer func() { require.NoError(t, resp.Body.Close()) }()
	require.Equal(t, 200, resp.StatusCode)
	var out struct{ Comments []commentref.Record }
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&out))
	require.Len(t, out.Comments, 1)
	require.Equal(t, reply.UID, out.Comments[0].UID)
}

func TestDeletedSourceCommentRetainsReplyEndpointState(t *testing.T) {
	for _, test := range []struct {
		name        string
		targetState string
		wantStatus  string
		wantProject string
	}{
		{name: "moved target", targetState: "moved", wantStatus: "moved", wantProject: "moved-project"},
		{name: "removed target", targetState: "removed", wantStatus: "removed"},
	} {
		t.Run(test.name, func(t *testing.T) {
			h, ts, projectID, sourceID := daemontest.BootstrapProjectWithIssue(t)
			sourceIssue, err := h.DB().IssueByID(t.Context(), sourceID)
			require.NoError(t, err)
			targetIssue, _, err := h.DB().CreateIssue(t.Context(), db.CreateIssueParams{
				ProjectID: projectID, Title: "Target issue", Author: "finder",
			})
			require.NoError(t, err)
			target, _, err := h.DB().CreateComment(t.Context(), db.CreateCommentParams{
				IssueID: targetIssue.ID, Author: "finder", Body: "Finding",
			})
			require.NoError(t, err)
			reply, _, err := h.DB().CreateComment(t.Context(), db.CreateCommentParams{
				IssueID: sourceIssue.ID, Author: "worker", Body: "Response",
				ReplyToUID: target.UID, ReplyKind: "confirm",
			})
			require.NoError(t, err)

			if test.targetState == "moved" {
				movedProject, err := h.DB().CreateProject(t.Context(), test.wantProject)
				require.NoError(t, err)
				_, err = h.DB().MoveIssueProject(t.Context(), db.MoveIssueProjectIn{
					IssueID: targetIssue.ID, FromProjectID: projectID, ToProjectID: movedProject.ID,
					IfMatchRev: targetIssue.Revision, Actor: "coordinator",
				})
				require.NoError(t, err)
			} else {
				_, _, _, err = h.DB().SoftDeleteIssue(t.Context(), targetIssue.ID, "coordinator", "")
				require.NoError(t, err)
			}
			_, _, _, err = h.DB().SoftDeleteIssue(t.Context(), sourceIssue.ID, "coordinator", "")
			require.NoError(t, err)

			path := fmt.Sprintf("%s/api/v1/projects/%d/issues/%s?include_deleted=true",
				ts.URL, projectID, sourceIssue.ShortID)
			req, reqErr := http.NewRequestWithContext(t.Context(), http.MethodGet, path, nil)
			require.NoError(t, reqErr)
			response, err := ts.Client().Do(req)
			require.NoError(t, err)
			defer func() { require.NoError(t, response.Body.Close()) }()
			require.Equal(t, 200, response.StatusCode)
			var out struct {
				Comments []commentref.Record `json:"comments"`
			}
			require.NoError(t, json.NewDecoder(response.Body).Decode(&out))
			var got *commentref.Record
			for i := range out.Comments {
				if out.Comments[i].UID == reply.UID {
					got = &out.Comments[i]
					break
				}
			}
			require.NotNil(t, got)
			require.NotNil(t, got.Reply)
			require.Equal(t, target.UID, got.Reply.UID)
			require.Equal(t, test.wantStatus, got.Reply.Status)
			if test.wantProject != "" {
				require.Contains(t, got.Reply.Handle, test.wantProject+"#")
				require.NotContains(t, got.Reply.Handle, "pending")
			}
		})
	}
}

func TestCanonicalReplyReceiptAfterProjectRename(t *testing.T) {
	h, ts, pid, id := daemontest.BootstrapProjectWithIssue(t)
	issue, err := h.DB().IssueByID(t.Context(), id)
	require.NoError(t, err)
	target, _, err := h.DB().CreateComment(t.Context(), db.CreateCommentParams{IssueID: id, Author: "finder", Body: "Finding"})
	require.NoError(t, err)
	path := daemontest.IssueURL(pid, id, "comments")
	headers := map[string]string{"Idempotency-Key": "canonical-reply"}
	body := map[string]any{"actor": "worker", "body": "Answer", "reply_to": target.UID, "kind": "reply"}
	daemontest.RequireOK(t, daemontest.PostWithHeader(t, ts, path, headers, body))
	renamed, err := h.DB().RenameProject(t.Context(), pid, "renamed-project")
	require.NoError(t, err)
	body["reply_to"] = renamed.Name + "#" + issue.ShortID + ":" + strings.ToLower(target.UID[20:])
	daemontest.RequireOK(t, daemontest.PostWithHeader(t, ts, path, headers, body))
}
