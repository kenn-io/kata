package daemon_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

func TestRequestDisplayContribution(t *testing.T) {
	h, ts, pid, ref := daemontest.BootstrapProjectWithIssue(t)
	path := daemontest.IssueURL(pid, ref, "comments")
	body := map[string]any{"actor": "coordinator", "body": "progress"}
	first := daemontest.PostWithHeader(t, ts, path, map[string]string{"X-Kata-Teammate": "worker-1", "Idempotency-Key": "display-request"}, body)
	daemontest.RequireOK(t, first)
	var initial api.CommentResponse
	require.NoError(t, json.Unmarshal(first.Body, &initial.Body))
	require.NotNil(t, initial.Body.Comment.AttributedTeammate)
	require.Equal(t, "worker-1", *initial.Body.Comment.AttributedTeammate)
	require.Contains(t, initial.Body.Event.Payload, `"attributed_teammate":"worker-1"`)
	require.NotContains(t, string(first.Body), `"teammate":"worker-1"`, "display must not become comment identity")
	replay := daemontest.PostWithHeader(t, ts, path, map[string]string{"X-Kata-Teammate": "worker-2", "Idempotency-Key": "display-request"}, body)
	daemontest.RequireOK(t, replay)
	var retried api.CommentResponse
	require.NoError(t, json.Unmarshal(replay.Body, &retried.Body))
	require.NotNil(t, retried.Body.Comment.AttributedTeammate)
	require.Equal(t, "worker-1", *retried.Body.Comment.AttributedTeammate)
	require.Nil(t, retried.Body.Event, "replay remains a no-op response")
	retained, err := h.DB().EventsByUIDs(t.Context(), pid, []string{initial.Body.Event.UID})
	require.NoError(t, err)
	require.Equal(t, []db.Event{*initial.Body.Event}, retained)
	invalid := daemontest.PostWithHeader(t, ts, path, map[string]string{"X-Kata-Teammate": "bad/handle"}, body)
	require.Equal(t, 400, invalid.Status)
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
	_, ts, pid, ref := daemontest.BootstrapProjectWithIssue(t)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL+daemontest.IssueURL(pid, ref, ""), nil)
	require.NoError(t, err)
	req.Header.Set("X-Kata-Teammate", "bad/handle")
	resp, err := ts.Client().Do(req)
	require.NoError(t, err)
	defer func() { require.NoError(t, resp.Body.Close()) }()
	require.Equal(t, http.StatusOK, resp.StatusCode)
}

func TestEventTranscriptStoredButNotReturned(t *testing.T) {
	h, ts, pid, ref := daemontest.BootstrapProjectWithIssue(t)
	response := daemontest.PostWithHeader(t, ts, daemontest.IssueURL(pid, ref, "labels"), map[string]string{"X-Kata-Transcript": `{"agent":"worker","session_id":"session-1"}`}, map[string]any{"actor": "tester", "label": "example"})
	daemontest.RequireOK(t, response)
	require.NotContains(t, string(response.Body), "transcript")
	var body struct {
		Event *db.Event `json:"event"`
	}
	require.NoError(t, json.Unmarshal(response.Body, &body))
	require.NotNil(t, body.Event)
	require.NotEmpty(t, body.Event.ContentHash)
	events, err := h.DB().EventsByUIDs(t.Context(), pid, []string{body.Event.UID})
	require.NoError(t, err)
	require.Len(t, events, 1)
	require.Contains(t, events[0].Payload, `"session_id":"session-1"`)
	require.Equal(t, events[0].ContentHash, body.Event.ContentHash)
}

func TestStampedWriteResponseKeyOrder(t *testing.T) {
	_, ts, pid, ref := daemontest.BootstrapProjectWithIssue(t)
	keys := func(body []byte) []string {
		d := json.NewDecoder(bytes.NewReader(body))
		_, err := d.Token()
		require.NoError(t, err)
		var keys []string
		for d.More() {
			key, err := d.Token()
			require.NoError(t, err)
			keys = append(keys, key.(string))
			var value json.RawMessage
			require.NoError(t, d.Decode(&value))
		}
		return keys
	}
	path := daemontest.IssueURL(pid, ref, "labels")
	plain := daemontest.PostWithHeader(t, ts, path, nil, map[string]any{"actor": "tester", "label": "plain"})
	daemontest.RequireOK(t, plain)
	for i := range 20 {
		stamped := daemontest.PostWithHeader(t, ts, path, map[string]string{"X-Kata-Transcript": `{"agent":"worker","session_id":"session-1"}`}, map[string]any{"actor": "tester", "label": fmt.Sprintf("stamped-%d", i)})
		daemontest.RequireOK(t, stamped)
		require.NotContains(t, string(stamped.Body), "transcript")
		require.Equal(t, keys(plain.Body), keys(stamped.Body))
	}
}
