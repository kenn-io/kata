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
	fakeProjectPath = "/api/v1/projects/7"
	fakeIssuesPath  = fakeProjectPath + "/issues"
)

// newBoundFakeDaemonWithHealth is newBoundFakeDaemon for a test that changes
// what the daemon says about itself, such as an older API version.
func newBoundFakeDaemonWithHealth(t *testing.T, edit func(*api.HealthResponse)) *clitest.FakeDaemon {
	t.Helper()
	d := clitest.NewFakeDaemon(t)
	t.Chdir(d.Dir)
	require.NoError(t, config.WriteProjectConfig(d.Dir, fakeProjectName))
	d.Respond("POST /api/v1/projects/resolve", api.ResolveProjectResponse{Body: api.ProjectResolveBody{
		Project: api.ProjectOut{ID: fakeProjectID, UID: "01HZNQ7VFPK1XGD8R5MABCD4PR", Name: fakeProjectName, Active: true},
	}})
	var health api.HealthResponse
	health.Body.OK, health.Body.APISchemaVersion = true, "999.0.0"
	edit(&health)
	d.Respond("GET /api/v1/health", health)
	return d
}

func withAPIVersion(version string) func(*api.HealthResponse) {
	return func(h *api.HealthResponse) { h.Body.APISchemaVersion = version }
}

// respondError makes the daemon refuse a request.
func respondError(d *clitest.FakeDaemon, pattern string, status int, body api.ErrorBody) {
	d.RespondStatus(pattern, status, api.ErrorEnvelope{Status: status, Error: body})
}

// fakeEvent is the event that a daemon returns with a change to the issue. It
// names the project, so the command needs no lookup to print the issue.
func fakeEvent(issue db.Issue) *db.Event {
	return &db.Event{ID: 9, ProjectID: issue.ProjectID, ProjectName: fakeProjectName}
}

func respondShow(d *clitest.FakeDaemon, issue db.Issue, edit ...func(*api.ShowIssueResponseBody)) {
	body := api.ShowIssueResponseBody{Issue: api.ShowIssueOut{Issue: issue}}
	for _, e := range edit {
		e(&body)
	}
	d.Respond("GET "+fakeIssuesPath+"/"+issue.ShortID, api.ShowIssueResponse{Body: body})
}

func respondMetadataPatch(d *clitest.FakeDaemon, issue db.Issue) {
	var response api.PatchIssueMetadataResponse
	response.Body.Issue, response.Body.Event, response.Body.Changed = issue, fakeEvent(issue), true
	d.Respond("POST "+fakeIssuesPath+"/"+issue.ShortID+"/metadata", response)
}

// metadataPatch returns the only metadata change that a command sent.
func metadataPatch(t *testing.T, d *clitest.FakeDaemon, shortID string) (clitest.APIRequest, api.PatchIssueMetadataRequest) {
	t.Helper()
	request := d.Request(http.MethodPost, fakeIssuesPath+"/"+shortID+"/metadata")
	var out api.PatchIssueMetadataRequest
	request.Decode(t, &out.Body)
	return request, out
}
