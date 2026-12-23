package issuecmd

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/db"
)

const (
	fakeProjectID   = int64(7)
	fakeProjectName = "example-project"
)

// newBoundFakeDaemon returns a fake daemon and moves the test into a folder that
// is bound to the project it knows.
func newBoundFakeDaemon(t *testing.T) *clitest.FakeDaemon {
	t.Helper()
	d := newFakeDaemon(t)
	require.NoError(t, config.WriteProjectConfig(d.Dir, fakeProjectName))
	d.Respond("POST /api/v1/projects/resolve", api.ResolveProjectResponse{Body: api.ProjectResolveBody{
		Project: api.ProjectOut{ID: fakeProjectID, UID: "01HZNQ7VFPK1XGD8R5MABCD4PR", Name: fakeProjectName, Active: true},
	}})
	return d
}

// newFakeDaemon returns a fake daemon that knows no project. Looking one up fails
// the test.
func newFakeDaemon(t *testing.T) *clitest.FakeDaemon {
	t.Helper()
	d := clitest.NewFakeDaemon(t)
	t.Chdir(d.Dir)
	respondHealth(d, "999.0.0")
	return d
}

// respondHealth makes the daemon report an API version.
func respondHealth(d *clitest.FakeDaemon, version string) {
	var health api.HealthResponse
	health.Body.OK, health.Body.APISchemaVersion = true, version
	d.Handle("GET /api/v1/health", func(w http.ResponseWriter, _ *http.Request) { clitest.WriteJSON(w, http.StatusOK, health.Body) })
}

func fakeIssue(shortID, title string, edit ...func(*api.IssueOut)) api.IssueOut {
	issue := api.IssueOut{
		Issue:       db.Issue{ProjectID: fakeProjectID, UID: "01HZNQ7VFPK1XGD8R5MABC" + shortID, ShortID: shortID, Title: title, Status: "open", Author: "tester", Revision: 1},
		QualifiedID: fakeProjectName + "#" + shortID,
	}
	for _, e := range edit {
		e(&issue)
	}
	return issue
}
