package daemon_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

func TestRequestDisplayContribution(t *testing.T) {
	h, ts, pid, ref := bootstrapProjectWithIssue(t)
	path := issueURL(pid, ref, "comments")
	body := map[string]any{"actor": "coordinator", "body": "progress"}
	first := postWithHeader(t, ts, path, map[string]string{"X-Kata-Teammate": "worker-1", "Idempotency-Key": "display-request"}, body)
	requireOK(t, first)
	var initial api.CommentResponse
	require.NoError(t, json.Unmarshal(first.body, &initial.Body))
	require.NotNil(t, initial.Body.Comment.AttributedTeammate)
	require.Equal(t, "worker-1", *initial.Body.Comment.AttributedTeammate)
	require.Contains(t, initial.Body.Event.Payload, `"attributed_teammate":"worker-1"`)
	require.NotContains(t, string(first.body), `"teammate":"worker-1"`, "display must not become comment identity")
	replay := postWithHeader(t, ts, path, map[string]string{"X-Kata-Teammate": "worker-2", "Idempotency-Key": "display-request"}, body)
	requireOK(t, replay)
	var retried api.CommentResponse
	require.NoError(t, json.Unmarshal(replay.body, &retried.Body))
	require.NotNil(t, retried.Body.Comment.AttributedTeammate)
	require.Equal(t, "worker-1", *retried.Body.Comment.AttributedTeammate)
	require.Nil(t, retried.Body.Event, "replay remains a no-op response")
	retained, err := h.DB().EventsByUIDs(t.Context(), pid, []string{initial.Body.Event.UID})
	require.NoError(t, err)
	require.Equal(t, []db.Event{*initial.Body.Event}, retained)
	invalid := postWithHeader(t, ts, path, map[string]string{"X-Kata-Teammate": "bad/handle"}, body)
	require.Equal(t, 400, invalid.status)
}

func TestCommentRetryOmittingReplyTargetConflicts(t *testing.T) {
	h, ts, pid, ref := bootstrapProjectWithIssue(t)
	issue, err := h.DB().IssueByID(t.Context(), ref)
	require.NoError(t, err)
	target, _, err := h.DB().CreateComment(t.Context(), db.CreateCommentParams{IssueID: issue.ID, Author: "agent", Body: "original"})
	require.NoError(t, err)
	headers := map[string]string{"Idempotency-Key": "reply-retry"}
	path := issueURL(pid, ref, "comments")
	first := postWithHeader(t, ts, path, headers, map[string]any{"actor": "agent", "body": "response", "reply_to": target.UID, "kind": "reply"})
	requireOK(t, first)
	retry := postWithHeader(t, ts, path, headers, map[string]any{"actor": "agent", "body": "response"})
	assertAPIError(t, retry.status, retry.body, http.StatusConflict, "idempotency_mismatch")
}

func TestRequestContributionAuthenticatesFirst(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("display-test-token"))
	for _, test := range []struct {
		token, handle string
		status        int
	}{
		{"", "bad/handle", http.StatusUnauthorized},
		{"display-test-token", "bad/handle", http.StatusBadRequest},
	} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, env.URL+"/api/v1/projects", strings.NewReader(`{"name":"example-project","actor":"test-author"}`))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Kata-Teammate", test.handle)
		if test.token != "" {
			req.Header.Set("Authorization", "Bearer "+test.token)
		}
		resp, err := env.HTTP.Do(req)
		require.NoError(t, err)
		require.Equal(t, test.status, resp.StatusCode)
		if test.token != "" {
			var body struct {
				Error struct {
					Code string `json:"code"`
				} `json:"error"`
			}
			require.NoError(t, json.NewDecoder(resp.Body).Decode(&body))
			require.Equal(t, "invalid_teammate", body.Error.Code)
		}
		require.NoError(t, resp.Body.Close())
	}
}

func TestReadIgnoresInvalidContributionHeader(t *testing.T) {
	_, ts, pid, ref := bootstrapProjectWithIssue(t)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL+issueURL(pid, ref, ""), nil)
	require.NoError(t, err)
	req.Header.Set("X-Kata-Teammate", "bad/handle")
	resp, err := ts.Client().Do(req)
	require.NoError(t, err)
	defer func() { require.NoError(t, resp.Body.Close()) }()
	require.Equal(t, http.StatusOK, resp.StatusCode)
}
