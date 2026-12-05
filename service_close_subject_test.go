package kata_test

import (
	"encoding/json"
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
	var result struct {
		Event *db.Event `json:"event"`
	}
	postJSON(t, server.Client(), path, `{"reason":"wontfix","message":"Reviewed this task and recorded why the requested work should stop here."}`, &result)
	event := result.Event
	require.NotNil(t, event)
	require.Equal(t, "Example User", event.Actor)
	var payload map[string]any
	require.NoError(t, json.Unmarshal([]byte(event.Payload), &payload))
	require.Equal(t, "user-123", payload["actor_subject"])
}
