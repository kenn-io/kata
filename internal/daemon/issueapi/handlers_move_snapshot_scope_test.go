package issueapi_test

import (
	"encoding/json/v2"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

func TestMoveSnapshotHiddenLinkResetsScopedEventPoll(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("owner-token"))
	source, target, issue := daemontest.SeedMovePair(t, env)
	hidden, err := env.DB.CreateProject(t.Context(), "hidden-link-project")
	require.NoError(t, err)
	for _, project := range []db.Project{source, target, hidden} {
		_, err := env.DB.EnableProjectFederation(t.Context(), project.ID, "worker")
		require.NoError(t, err)
	}
	peer, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: hidden.ID, Title: "restricted link endpoint", Author: "worker"})
	require.NoError(t, err)
	_, err = env.DB.CreateLink(t.Context(), db.CreateLinkParams{FromIssueID: issue.ID, ToIssueID: peer.ID, Type: "related", Author: "worker"})
	require.NoError(t, err)
	moved, err := env.DB.MoveIssueProject(t.Context(), db.MoveIssueProjectIn{IssueID: issue.ID, FromProjectID: source.ID, ToProjectID: target.ID, IfMatchRev: issue.Revision, Actor: "worker"})
	require.NoError(t, err)
	headers := daemontest.Bearer("owner-token")
	headers[daemontest.RequestProjectScopeHeader] = daemontest.RequestScopeValue(t, source.UID, target.UID)
	for _, filter := range []string{"", "&exclude_type=issue.moved", "&type=cron."} {
		query := fmt.Sprintf("after_id=%d%s", moved.EventID-1, filter)
		response, raw := daemontest.EnvDoRaw(t, env, http.MethodGet, "/api/v1/events?"+query, nil, headers)
		require.Equal(t, http.StatusOK, response.StatusCode, string(raw))
		var result api.PollEventsBody
		require.NoError(t, json.Unmarshal(raw, &result))
		require.True(t, result.ResetRequired, "move snapshot links must respect the explicit project scope: %s", query)
		require.Equal(t, moved.EventID, result.ResetAfterID)
		require.Empty(t, result.Events)
		for _, identity := range []string{peer.UID, peer.ShortID, hidden.UID, issue.UID} {
			require.NotContains(t, string(raw), identity)
		}

		stream := daemontest.OpenStream(t, env, "/api/v1/events/stream?"+query, http.Header{
			"Authorization": {headers["Authorization"]}, daemontest.RequestProjectScopeHeader: {headers[daemontest.RequestProjectScopeHeader]},
		})
		frame, ok := daemontest.NewSSEFramer(stream.Body).Next(t, 2*time.Second)
		_ = stream.Body.Close()
		require.True(t, ok)
		require.Equal(t, "sync.reset_required", frame.Event)
		require.Equal(t, fmt.Sprint(moved.EventID), frame.ID)
	}
}
