package issueapi_test

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

func TestAddLabel_PriorityLabelRejected(t *testing.T) {
	env := testenv.New(t)
	pid, n := daemontest.SetupOneIssue(t, env)
	issue, err := env.DB.IssueByID(t.Context(), n)
	require.NoError(t, err)
	for _, label := range []string{"p0", "p1", "p2", "p3", "p4", "priority:high", "priority:"} {
		t.Run(label, func(t *testing.T) {
			resp, body := daemontest.EnvDoRaw(t, env, http.MethodPost, daemontest.IssuePath(pid, n, "labels"), map[string]string{"actor": "tester", "label": label}, nil)
			assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
			assert.Contains(t, string(body), "kata edit kata#"+issue.ShortID+" --priority N")
		})
	}
	resp, body := daemontest.EnvDoRaw(t, env, http.MethodPost, daemontest.IssuePathRef(pid, issue.UID, "labels"), map[string]string{"actor": "tester", "label": "p2"}, nil)
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
	assert.Contains(t, string(body), "kata edit kata#"+issue.ShortID+" --priority N")
	_, _, err = env.DB.AddLabelAndEvent(t.Context(), n, db.LabelEventParams{EventType: "issue.labeled", Label: "p2", Actor: "tester"})
	require.NoError(t, err)
	resp, body = daemontest.EnvDoRaw(t, env, http.MethodPost, daemontest.IssuePath(pid, n, "labels"), map[string]string{"actor": "tester", "label": "p2"}, nil)
	require.Equal(t, http.StatusBadRequest, resp.StatusCode, string(body))
	assert.Contains(t, string(body), "kata edit kata#"+issue.ShortID+" --priority N")
	for _, label := range []string{"p5", "priority"} {
		daemontest.PostLabel(t, env, pid, n, label)
	}
}

func TestUpdateLabels_PriorityAddChangesNothing(t *testing.T) {
	env := testenv.New(t)
	pid, issueID := daemontest.SetupOneIssue(t, env)
	daemontest.PostLabel(t, env, pid, issueID, "bug")

	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPatch, daemontest.IssuePath(pid, issueID, "labels"),
		map[string]any{"actor": "tester", "add": []string{"priority:high"}, "remove": []string{"bug"}}, nil)
	daemontest.AssertAPIError(t, resp.StatusCode, raw, http.StatusBadRequest, "validation")
	assert.Contains(t, string(raw), "--priority N")
	assert.Equal(t, []string{"bug"}, issueLabelNames(t, env, issueID))
}

func TestAddLabel_HappyPath(t *testing.T) {
	env := testenv.New(t)
	pid, n := daemontest.SetupOneIssue(t, env)
	out := daemontest.PostLabel(t, env, pid, n, "needs-review")
	require.NotNil(t, out.Event)
	assert.Equal(t, "issue.labeled", out.Event.Type)
	assert.True(t, out.Changed)
	assert.Equal(t, "needs-review", out.Label.Label)
}

func TestAddLabel_DuplicateIsNoOp(t *testing.T) {
	env := testenv.New(t)
	pid, n := daemontest.SetupOneIssue(t, env)
	daemontest.PostLabel(t, env, pid, n, "bug")
	out := daemontest.PostLabel(t, env, pid, n, "bug")
	assert.Nil(t, out.Event)
	assert.False(t, out.Changed)
	// No-op response must still carry the existing label row, not a zero value.
	assert.Equal(t, "bug", out.Label.Label)
}

func TestAddLabel_InvalidIs400(t *testing.T) {
	env := testenv.New(t)
	pid, n := daemontest.SetupOneIssue(t, env)
	resp := daemontest.EnvDoJSON(t, env, http.MethodPost, daemontest.IssuePath(pid, n, "labels"),
		map[string]string{"actor": "tester", "label": "Bad-Case"}, nil)
	assert.Equal(t, 400, resp.StatusCode)
}

func TestRemoveLabel_HappyPath(t *testing.T) {
	env := testenv.New(t)
	pid, n := daemontest.SetupOneIssue(t, env)
	daemontest.PostLabel(t, env, pid, n, "bug")

	resp, out := daemontest.DeleteLabel(t, env, pid, n, "bug")
	require.Equal(t, 200, resp.StatusCode)
	require.NotNil(t, out.Event)
	assert.Equal(t, "issue.unlabeled", out.Event.Type)
	assert.True(t, out.Changed)
}

func TestRemoveLabel_AbsentIs200NoOp(t *testing.T) {
	env := testenv.New(t)
	pid, n := daemontest.SetupOneIssue(t, env)
	resp, out := daemontest.DeleteLabel(t, env, pid, n, "never-attached")
	require.Equal(t, 200, resp.StatusCode)
	assert.Nil(t, out.Event)
	assert.False(t, out.Changed)
}

func TestAddLabel_BlankActorIs400(t *testing.T) {
	env := testenv.New(t)
	pid, n := daemontest.SetupOneIssue(t, env)
	resp := daemontest.EnvDoJSON(t, env, http.MethodPost, daemontest.IssuePath(pid, n, "labels"),
		map[string]string{"actor": "   ", "label": "bug"}, nil)
	assert.Equal(t, 400, resp.StatusCode)
}

func TestRemoveLabel_BlankActorIs400(t *testing.T) {
	env := testenv.New(t)
	pid, n := daemontest.SetupOneIssue(t, env)
	resp, _ := daemontest.DeleteLabelAs(t, env, pid, n, "  ", "bug")
	assert.Equal(t, 400, resp.StatusCode)
}

func TestLabelsList_ReturnsCounts(t *testing.T) {
	env := testenv.New(t)
	pid, a := daemontest.SetupOneIssue(t, env)
	b := daemontest.CreateIssueViaHTTP(t, env, pid, "b")
	daemontest.PostLabel(t, env, pid, a, "bug")
	daemontest.PostLabel(t, env, pid, a, "area:ui")
	daemontest.PostLabel(t, env, pid, b, "bug")

	var out struct {
		Labels []struct {
			Label string `json:"label"`
			Count int64  `json:"count"`
		} `json:"labels"`
	}
	daemontest.EnvGetJSON(t, env, daemontest.ProjectPath(pid)+"/labels", &out)
	got := map[string]int64{}
	for _, c := range out.Labels {
		got[c.Label] = c.Count
	}
	assert.Equal(t, int64(2), got["bug"])
	assert.Equal(t, int64(1), got["area:ui"])
}

// issueLabelNames reads the labels straight from the store so tests check
// what is persisted, not what the response claims.
func issueLabelNames(t *testing.T, env *testenv.Env, issueID int64) []string {
	t.Helper()
	rows, err := env.DB.LabelsByIssue(t.Context(), issueID)
	require.NoError(t, err)
	names := make([]string, 0, len(rows))
	for _, r := range rows {
		names = append(names, r.Label)
	}
	return names
}

func TestUpdateLabels_SwapsTriageLabels(t *testing.T) {
	env := testenv.New(t)
	pid, n := daemontest.SetupOneIssue(t, env)
	daemontest.PostLabel(t, env, pid, n, "ready-for-agent")
	daemontest.PostLabel(t, env, pid, n, "keep")

	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPatch, daemontest.IssuePath(pid, n, "labels"),
		map[string]any{"actor": "tester", "add": []string{"ready-for-human"}, "remove": []string{"ready-for-agent"}}, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	var out struct {
		Labels []string `json:"labels"`
		Events []struct {
			Type string `json:"type"`
		} `json:"events"`
		Changed bool `json:"changed"`
	}
	require.NoError(t, json.Unmarshal(raw, &out))
	assert.Equal(t, []string{"keep", "ready-for-human"}, out.Labels)
	assert.True(t, out.Changed)
	require.Len(t, out.Events, 2)
	assert.Equal(t, "issue.unlabeled", out.Events[0].Type)
	assert.Equal(t, "issue.labeled", out.Events[1].Type)
	assert.ElementsMatch(t, []string{"keep", "ready-for-human"}, issueLabelNames(t, env, n))
}

func TestUpdateLabels_NoOpReportsLabelsWithoutEvents(t *testing.T) {
	env := testenv.New(t)
	pid, n := daemontest.SetupOneIssue(t, env)
	daemontest.PostLabel(t, env, pid, n, "bug")

	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPatch, daemontest.IssuePath(pid, n, "labels"),
		map[string]any{"actor": "tester", "add": []string{"bug"}, "remove": []string{"absent"}}, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	var out struct {
		Labels  []string `json:"labels"`
		Events  []any    `json:"events"`
		Changed bool     `json:"changed"`
	}
	require.NoError(t, json.Unmarshal(raw, &out))
	assert.Equal(t, []string{"bug"}, out.Labels)
	assert.Empty(t, out.Events)
	assert.False(t, out.Changed)
}

func TestUpdateLabels_SameLabelInAddAndRemoveIs400(t *testing.T) {
	env := testenv.New(t)
	pid, n := daemontest.SetupOneIssue(t, env)
	daemontest.PostLabel(t, env, pid, n, "ready-for-agent")

	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPatch, daemontest.IssuePath(pid, n, "labels"),
		map[string]any{"actor": "tester", "add": []string{"ready-for-agent"}, "remove": []string{"ready-for-agent"}}, nil)
	daemontest.AssertAPIError(t, resp.StatusCode, raw, http.StatusBadRequest, "validation")
	assert.Contains(t, string(raw), "ready-for-agent")
	assert.Equal(t, []string{"ready-for-agent"}, issueLabelNames(t, env, n))
}

func TestUpdateLabels_InvalidRemoveChangesNothing(t *testing.T) {
	env := testenv.New(t)
	pid, n := daemontest.SetupOneIssue(t, env)
	daemontest.PostLabel(t, env, pid, n, "ready-for-agent")

	// The mistyped remove names no attached label, so only validation stops
	// the add from landing next to ready-for-agent.
	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPatch, daemontest.IssuePath(pid, n, "labels"),
		map[string]any{"actor": "tester", "add": []string{"ready-for-human"}, "remove": []string{"Ready-For-Agent"}}, nil)
	daemontest.AssertAPIError(t, resp.StatusCode, raw, http.StatusBadRequest, "validation")
	assert.Equal(t, []string{"ready-for-agent"}, issueLabelNames(t, env, n))
}

func TestUpdateLabels_EmptyListsAre400(t *testing.T) {
	env := testenv.New(t)
	pid, n := daemontest.SetupOneIssue(t, env)

	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPatch, daemontest.IssuePath(pid, n, "labels"),
		map[string]any{"actor": "tester", "add": []string{}, "remove": []string{}}, nil)
	daemontest.AssertAPIError(t, resp.StatusCode, raw, http.StatusBadRequest, "validation")
}
