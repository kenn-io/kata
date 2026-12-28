package storetest

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/db"
)

func TestCommentMutationResponsesRespectNativeProjectPermissions(t *testing.T) {
	projectAccessBackends(t, func(t *testing.T, store db.Storage) {
		f := daemontest.NewProjectAccessFixture(t, store)
		targetIssue, _, err := store.CreateIssue(t.Context(), db.CreateIssueParams{
			ProjectID: f.Public.ID, Title: "Reply target", Author: "member",
		})
		require.NoError(t, err)
		target, _, err := store.CreateComment(t.Context(), db.CreateCommentParams{
			IssueID: targetIssue.ID, Author: "member", Body: "Finding",
		})
		require.NoError(t, err)

		path := daemontest.IssueURLRef(f.Public.ID, f.Visible.UID, "comments")
		writeBody := map[string]string{"body": "Response", "reply_to": target.UID, "kind": "reply"}
		replies := make(map[string]db.Comment)
		for _, actor := range []string{"member", "nonmember"} {
			status, _, raw := f.Request(t, http.MethodPost, path, actor, writeBody,
				map[string]string{"Idempotency-Key": "reply-" + actor})
			require.Equal(t, http.StatusOK, status, string(raw))
			var created struct {
				Comment db.Comment `json:"comment"`
			}
			require.NoError(t, json.Unmarshal(raw, &created))
			require.Equal(t, target.UID, created.Comment.ReplyToUID)
			require.Equal(t, "reply", created.Comment.ReplyKind)
			replies[actor] = created.Comment
		}
		_, err = store.MoveIssueProject(t.Context(), db.MoveIssueProjectIn{
			IssueID: targetIssue.ID, FromProjectID: f.Public.ID, ToProjectID: f.Private.ID,
			IfMatchRev: targetIssue.Revision, Actor: "member",
		})
		require.NoError(t, err)

		for _, actor := range []string{"member", "nonmember"} {
			t.Run(actor, func(t *testing.T) {
				status, _, raw := f.Request(t, http.MethodGet,
					daemontest.IssueURLRef(f.Private.ID, targetIssue.UID, ""), actor, nil, nil)
				if actor == "member" {
					require.Equal(t, http.StatusOK, status, string(raw))
				} else {
					require.Equal(t, http.StatusNotFound, status, string(raw))
				}
				for _, operation := range []string{"edit", "idempotent replay"} {
					t.Run(operation, func(t *testing.T) {
						var status int
						var raw []byte
						if operation == "edit" {
							status, _, raw = f.Request(t, http.MethodPatch, path+"/"+replies[actor].UID,
								actor, map[string]string{"actor": actor, "body": "Edited response"}, nil)
						} else {
							status, _, raw = f.Request(t, http.MethodPost, path, actor, writeBody,
								map[string]string{"Idempotency-Key": "reply-" + actor})
						}
						require.Equal(t, http.StatusOK, status, string(raw))
						var result struct {
							Comment db.Comment `json:"comment"`
						}
						require.NoError(t, json.Unmarshal(raw, &result))
						require.Equal(t, replies[actor].UID, result.Comment.UID)
						require.Equal(t, "Edited response", result.Comment.Body)
						if actor == "member" {
							assert.Equal(t, target.UID, result.Comment.ReplyToUID)
							assert.Equal(t, "reply", result.Comment.ReplyKind)
						} else {
							assert.NotContains(t, string(raw), target.UID)
							assert.NotContains(t, string(raw), `"reply_to_uid"`)
							assert.NotContains(t, string(raw), `"reply_kind"`)
						}
					})
				}
			})
		}
	})
}
