package endtoend

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/cli/realdaemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

func createInboxIssue(t *testing.T, env *testenv.Env, projectID int64, title, key, message string) string {
	t.Helper()
	issue, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: projectID,
		Title:     title,
		Author:    "sender",
		Metadata: map[string]json.RawMessage{
			key: json.RawMessage(fmt.Sprintf(`{"from":"sender","message":%q}`, message)),
		},
	})
	require.NoError(t, err)
	return issue.ShortID
}

func TestAllProjectsInboxFiltersAndQualifiesAcrossActiveProjects(t *testing.T) {
	clitest.ResetFlags(t)
	env := testenv.New(t)
	dir, spokeID := realdaemon.InitLocalBoundWorkspace(t, env, "spoke-project")
	hub, err := env.DB.CreateProject(t.Context(), "hub-project")
	require.NoError(t, err)
	archived, err := env.DB.CreateProject(t.Context(), "archived-project")
	require.NoError(t, err)
	spokeRef := createInboxIssue(t, env, spokeID, "spoke request", clitest.InboxReviewerKey, "review spoke")
	hubRef := createInboxIssue(t, env, hub.ID, "hub request", clitest.InboxReviewerKey, "review hub")
	closedRef := createInboxIssue(t, env, hub.ID, "closed request", clitest.InboxReviewerKey, "already handled")
	realdaemon.RunCLI(t, env, dir, "--project", "hub-project", "meta", "set", hubRef,
		"someday", "true", "--json-value")
	realdaemon.RunCLI(t, env, dir, "--project", "hub-project", "close", closedRef,
		"--done", "--message", "Completed the request and checked its result.", "--commit", "deadbeef")
	createInboxIssue(t, env, hub.ID, "different recipient", "notify.b3Bz", "operate")
	createInboxIssue(t, env, archived.ID, "archived request", clitest.InboxReviewerKey, "hidden")
	_, _, err = env.DB.RemoveProject(t.Context(), db.RemoveProjectParams{
		ProjectID: archived.ID, Actor: "sender", Force: true,
	})
	require.NoError(t, err)

	projectJSON := realdaemon.RunCLI(t, env, dir, "--json", "inbox", "--for", "reviewer")
	var project struct {
		Recipient string `json:"recipient"`
		Requests  []struct {
			Ref     string `json:"ref"`
			Message string `json:"message"`
		} `json:"requests"`
	}
	require.NoError(t, json.Unmarshal([]byte(projectJSON), &project))
	require.Len(t, project.Requests, 1)
	assert.Equal(t, spokeRef, project.Requests[0].Ref)
	assert.NotContains(t, projectJSON, "hub request")
	assert.NotContains(t, projectJSON, "project")

	// A daemon-wide read must not depend on the current directory's binding.
	t.Chdir(t.TempDir())
	globalJSON, err := realdaemon.RunCmdOutput(t, env, "--json", "inbox", "--for", "reviewer", "--all")
	require.NoError(t, err)
	var global struct {
		AllProjects bool `json:"all_projects"`
		Requests    []struct {
			Ref     string `json:"ref"`
			Project string `json:"project"`
		} `json:"requests"`
	}
	require.NoError(t, json.Unmarshal([]byte(globalJSON), &global))
	assert.True(t, global.AllProjects)
	require.Len(t, global.Requests, 2)
	assert.ElementsMatch(t, []string{"spoke-project#" + spokeRef, "hub-project#" + hubRef},
		[]string{global.Requests[0].Ref, global.Requests[1].Ref})
	assert.ElementsMatch(t, []string{"spoke-project", "hub-project"},
		[]string{global.Requests[0].Project, global.Requests[1].Project})
	assert.NotContains(t, globalJSON, "different recipient")
	assert.NotContains(t, globalJSON, "closed request")
	assert.NotContains(t, globalJSON, "archived request")
}
