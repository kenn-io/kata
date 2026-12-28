package endtoend

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/cli/realdaemon"
	"go.kenn.io/kata/internal/testenv"
)

func createNextTestIssue(t *testing.T, env *testenv.Env, projectID int64, title string, priority *int64) string {
	t.Helper()
	payload := map[string]any{"actor": "tester", "title": title}
	if priority != nil {
		payload["priority"] = *priority
	}
	type response struct {
		Issue struct {
			ShortID string `json:"short_id"`
		} `json:"issue"`
	}
	created := clitest.PostJSON[response](t, env.URL+"/api/v1/projects/"+clitest.Itoa(projectID)+"/issues", payload)
	return created.Issue.ShortID
}

func TestNext_HumanSelectsP0AndPrintsOneReadyRow(t *testing.T) {
	env, dir, pid := realdaemon.SetupCLIWorkspace(t)
	p0 := int64(0)
	highest := createNextTestIssue(t, env, pid, "highest priority", &p0)
	createNextTestIssue(t, env, pid, "newer unprioritized", nil)

	out := realdaemon.RunCLI(t, env, dir, "next")

	assert.Len(t, strings.Split(out, "\n"), 1, "next prints exactly one row")
	assert.Contains(t, out, highest)
	assert.Contains(t, out, "• P0")
	assert.Contains(t, out, "highest priority")
	assert.NotContains(t, out, "newer unprioritized")
	assert.NotContains(t, out, "Ready:")
}
