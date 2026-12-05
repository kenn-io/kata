package kata_test

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

func TestServiceCloseActorSubject(t *testing.T) {
	_, server := newAccessTestServer(t, &recordingAccessController{})
	project := createProject(t, server.URL, "example-project")
	issue := createAccessIssue(t, server, project.Project.ID, "Example task")
	path := server.URL + "/api/v1/projects/" + strconv.FormatInt(project.Project.ID, 10) + "/issues/" + issue.Issue.ShortID + "/actions/close"
	type result struct {
		Event         *db.Event `json:"event"`
		OriginalEvent *db.Event `json:"original_event"`
		Reused        bool      `json:"reused"`
	}
	closeIssue := func() result {
		t.Helper()
		body := `{"reason":"wontfix","message":"Reviewed this task and recorded why the requested work should stop here.","retry_protocol":"close-v1"}`
		request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, path, bytes.NewBufferString(body))
		require.NoError(t, err)
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Idempotency-Key", "close-request")
		response, err := server.Client().Do(request)
		require.NoError(t, err)
		defer func() { _ = response.Body.Close() }()
		responseBody, err := io.ReadAll(response.Body)
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, response.StatusCode, string(responseBody))
		var out result
		require.NoError(t, json.Unmarshal(responseBody, &out))
		return out
	}
	event := closeIssue().Event
	require.NotNil(t, event)
	require.Equal(t, "Example User", event.Actor)
	var payload map[string]any
	require.NoError(t, json.Unmarshal([]byte(event.Payload), &payload))
	require.Equal(t, "user-123", payload["actor_subject"])
	replayed := closeIssue()
	require.True(t, replayed.Reused)
	require.NotNil(t, replayed.OriginalEvent)
	require.Equal(t, event.UID, replayed.OriginalEvent.UID)
	require.JSONEq(t, event.Payload, replayed.OriginalEvent.Payload)
}
