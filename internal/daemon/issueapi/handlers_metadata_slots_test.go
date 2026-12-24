package issueapi_test

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/notification"
	"go.kenn.io/kata/internal/testenv"
)

// Clients change one inbox slot at a time while other people work on the issue.
// A close in between must not lose the request, and a request must not lose the
// slot of somebody else. A slot can also be cleared after the close.
func TestPatchIssueMetadataChangesOneSlotOnAClosedIssue(t *testing.T) {
	env := testenv.New(t)
	project := daemontest.SeedProject(t, env, "example-project")
	ops, reviewer := notification.MetadataKey("ops"), notification.MetadataKey("reviewer")
	issue, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: project.ID, Title: "Concurrent recipients", Author: "tester",
		Metadata: map[string]json.RawMessage{ops: json.RawMessage(`{"from":"agent-b","message":"check rollout"}`)},
	})
	require.NoError(t, err)
	_, _, _, err = env.DB.CloseIssue(t.Context(), issue.ID, "done", "agent-b", "", nil)
	require.NoError(t, err)
	patch := func(value string) {
		t.Helper()
		daemontest.EnvPostJSON(t, env, daemontest.IssuePathRef(project.ID, issue.ShortID, "metadata"),
			map[string]any{"actor": "agent-a", "patch": map[string]json.RawMessage{reviewer: json.RawMessage(value)}}, nil)
	}

	patch(`{"from":"agent-a","message":"review it"}`)
	assert.Equal(t, map[string]notification.Value{
		ops: {From: "agent-b", Message: "check rollout"}, reviewer: {From: "agent-a", Message: "review it"},
	}, notificationSlots(t, env, issue.ID))
	patch(`null`)
	assert.Equal(t, map[string]notification.Value{ops: {From: "agent-b", Message: "check rollout"}}, notificationSlots(t, env, issue.ID))
	stored, err := env.DB.IssueByID(t.Context(), issue.ID)
	require.NoError(t, err)
	assert.Equal(t, "closed", stored.Status)
}

func TestPatchIssueMetadataRecordsTheOwnerOfTheToken(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("bootstrap-token"), testenv.WithRequireTokenIdentity())
	project := daemontest.SeedProject(t, env, "example-project")
	issue, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "Attributed request", Author: "operator"})
	require.NoError(t, err)
	const token = "operator-bearer"
	_, _, err = env.DB.CreateAPIToken(t.Context(), db.CreateAPITokenParams{PlaintextToken: token, Actor: "operator", AdminActor: db.BootstrapActor}) //nolint:gosec // test-only bearer credential
	require.NoError(t, err)

	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, daemontest.IssuePathRef(project.ID, issue.ShortID, "metadata"),
		map[string]any{"actor": "agent-a", "patch": map[string]string{"work.branch": "example"}}, map[string]string{"Authorization": "Bearer " + token})
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	var response api.PatchIssueMetadataResponse
	require.NoError(t, json.Unmarshal(raw, &response.Body))
	require.NotNil(t, response.Body.Event)
	assert.Equal(t, "operator", response.Body.Event.Actor)
}
