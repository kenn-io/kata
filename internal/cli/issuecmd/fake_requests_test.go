package issuecmd

import (
	"net/http"
	"testing"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/db"
)

const (
	fakeProjectPath = "/api/v1/projects/7"
	fakeIssuesPath  = fakeProjectPath + "/issues"
)

// respondError makes the daemon refuse a request.
func respondError(d *clitest.FakeDaemon, pattern string, status int, body api.ErrorBody) {
	d.RespondStatus(pattern, status, api.ErrorEnvelope{Status: status, Error: body})
}

// fakeEvent is the event that a daemon returns with a change to the issue. It
// names the project, so the command needs no lookup to print the issue.
func fakeEvent(issue db.Issue) *db.Event {
	return &db.Event{ID: 9, ProjectID: issue.ProjectID, ProjectName: fakeProjectName}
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
