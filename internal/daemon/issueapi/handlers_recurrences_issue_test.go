package issueapi_test

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

// Starting a series changes the date of its first issue. A refused rule must
// not, and the end of the series must leave the issue open with its date.
func TestRecurrenceRefusalAndStopLeaveTheIssueAlone(t *testing.T) {
	env := testenv.New(t)
	project := daemontest.SeedProject(t, env, "example-project")
	issue, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "Weekly review", Author: "tester"})
	require.NoError(t, err)
	path := daemontest.ProjectPath(project.ID) + "/recurrences"
	body := func(rule string) map[string]any {
		return map[string]any{
			"actor": "tester", "initial_issue_ref": issue.ShortID, "rrule": rule, "dtstart": "2099-11-02", "timezone": "Europe/Paris",
			"template": map[string]any{"title": "Weekly review"},
		}
	}

	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, path, body("every other tuesday"), nil)
	require.Equal(t, http.StatusBadRequest, resp.StatusCode, string(raw))
	assert.Contains(t, string(raw), "every other tuesday", "clients print this message as it is")
	unchanged, err := env.DB.IssueByID(t.Context(), issue.ID)
	require.NoError(t, err)
	assert.Equal(t, issue, unchanged)

	resp, raw = daemontest.EnvDoRaw(t, env, http.MethodPost, path, body("FREQ=WEEKLY"), nil)
	require.Equal(t, http.StatusCreated, resp.StatusCode, string(raw))
	series, err := env.DB.ListRecurrencesByProject(t.Context(), project.ID)
	require.NoError(t, err)
	require.Len(t, series, 1)
	resp, raw = daemontest.EnvDoRaw(t, env, http.MethodDelete, path+"/"+series[0].UID+"?actor=tester", nil,
		map[string]string{"If-Match": fmt.Sprintf(`"rev-%d"`, series[0].Revision)})
	require.Equal(t, http.StatusNoContent, resp.StatusCode, string(raw))
	stopped, err := env.DB.IssueByID(t.Context(), issue.ID)
	require.NoError(t, err)
	assert.Equal(t, "open", stopped.Status)
	assert.JSONEq(t, `{"scheduled_on":"2099-11-02","timezone":"Europe/Paris"}`, string(stopped.Metadata))
}
