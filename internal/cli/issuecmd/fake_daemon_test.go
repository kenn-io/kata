package issuecmd

import (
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
// is bound to the project it knows. Pass withAPIVersion to imitate an older one.
func newBoundFakeDaemon(t *testing.T, health ...func(*api.HealthResponse)) *clitest.FakeDaemon {
	t.Helper()
	d := newFakeDaemon(t, health...)
	require.NoError(t, config.WriteProjectConfig(d.Dir, fakeProjectName))
	respondResolve(d, fakeProjectName)
	return d
}

func withAPIVersion(version string) func(*api.HealthResponse) {
	return func(h *api.HealthResponse) { h.Body.APISchemaVersion = version }
}

// newFakeDaemon returns a fake daemon that knows no project. Looking one up fails
// the test.
func newFakeDaemon(t *testing.T, edit ...func(*api.HealthResponse)) *clitest.FakeDaemon {
	t.Helper()
	d := clitest.NewFakeDaemon(t)
	t.Chdir(d.Dir)
	var health api.HealthResponse
	health.Body.OK, health.Body.APISchemaVersion = true, "999.0.0"
	for _, e := range edit {
		e(&health)
	}
	d.Respond("GET /api/v1/health", health)
	return d
}

func fakeIssue(shortID, title string, edit ...func(*api.IssueOut)) api.IssueOut {
	issue := api.IssueOut{
		ProjectID: fakeProjectID, UID: "01HZNQ7VFPK1XGD8R5MABC" + shortID, ShortID: shortID, Title: title, Status: "open", Author: "tester", Revision: 1,
		QualifiedID: fakeProjectName + "#" + shortID,
	}
	for _, e := range edit {
		e(&issue)
	}
	return issue
}

// fakeShow is the response to a read of an issue.
func fakeShow[I db.Issue | api.IssueOut](issue I, edit ...func(*api.ShowIssueResponseBody)) api.ShowIssueResponse {
	out := api.ShowIssueResponse{Body: api.ShowIssueResponseBody{
		Issue: api.ShowIssueOut{Labels: []string{}}, Comments: []api.CommentOut{}, Links: []api.LinkOut{}, Labels: []db.IssueLabel{},
	}}
	switch i := any(issue).(type) {
	case db.Issue:
		out.Body.Issue.Issue = i
	case api.IssueOut:
		out.Body.Issue.Issue, out.Body.Issue.Successor = i.Issue, i.Successor
		if i.Labels != nil {
			out.Body.Issue.Labels = i.Labels
		}
	}
	for _, e := range edit {
		e(&out.Body)
	}
	return out
}

// respondShow answers a read of an issue of the bound project, by its short ID
// and by its UID.
func respondShow(d *clitest.FakeDaemon, show api.ShowIssueResponse) {
	for _, ref := range []string{show.Body.Issue.ShortID, show.Body.Issue.UID} {
		d.Respond("GET "+fakeProjectPath+"/issues/"+ref, show)
	}
}

func fakeError(status int, code, message string) api.ErrorEnvelope {
	return api.ErrorEnvelope{Status: status, Error: api.ErrorBody{Code: code, Message: message}}
}
