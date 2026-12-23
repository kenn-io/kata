package issuecmd

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/db"
)

// fakeTime is when everything in a fake daemon was created.
var fakeTime = time.Date(2026, 5, 24, 12, 0, 0, 0, time.UTC)

const (
	fakeTargetID   = int64(8)
	fakeTargetUID  = "01HZNQ7VFPK1XGD8R5MABCD4TG"
	fakeTargetName = "target-project"
)

// fakeUID returns a valid UID that ends in a short ID.
func fakeUID(shortID string) string {
	const prefix = "01HZNQ7VFPK1XGD8R5MABCDEFG"
	return prefix[:len(prefix)-len(shortID)] + strings.ToUpper(shortID)
}

// fakeStoredIssue returns an open issue of the bound project.
func fakeStoredIssue(shortID, title string, edit ...func(*db.Issue)) db.Issue {
	issue := db.Issue{
		ID: 1, ProjectID: fakeProjectID, UID: fakeUID(shortID), ShortID: shortID, Title: title,
		Status: "open", Author: "tester", Metadata: "{}", Revision: 1, CreatedAt: fakeTime, UpdatedAt: fakeTime,
	}
	for _, e := range edit {
		e(&issue)
	}
	return issue
}

// newBoundFakeDaemonAt is newBoundFakeDaemon with an API version.
func newBoundFakeDaemonAt(t *testing.T, version string) *clitest.FakeDaemon {
	t.Helper()
	d := clitest.NewFakeDaemon(t)
	t.Chdir(d.Dir)
	respondHealth(d, version)
	require.NoError(t, config.WriteProjectConfig(d.Dir, fakeProjectName))
	respondResolve(d, fakeProjectName)
	return d
}

// respondResolve finds the bound project under a name.
func respondResolve(d *clitest.FakeDaemon, name string) {
	d.Respond("POST /api/v1/projects/resolve", api.ResolveProjectResponse{Body: api.ProjectResolveBody{
		Project: fakeProject(fakeProjectID, "01HZNQ7VFPK1XGD8R5MABCD4PR", name),
	}})
}

func fakeIssuePath(projectID int64, ref string) string {
	return fmt.Sprintf("/api/v1/projects/%d/issues/%s", projectID, ref)
}

// respondShow answers a read of an issue, by its short ID and by its UID.
func respondShow(d *clitest.FakeDaemon, body api.ShowIssueResponseBody) {
	for _, ref := range []string{body.Issue.ShortID, body.Issue.UID} {
		d.Respond("GET "+fakeIssuePath(fakeProjectID, ref), body)
	}
}

func fakeShow(issue db.Issue, edit ...func(*api.ShowIssueResponseBody)) api.ShowIssueResponseBody {
	body := api.ShowIssueResponseBody{Issue: api.ShowIssueOut{Issue: issue, Labels: []string{}}, Comments: []api.CommentOut{}, Links: []api.LinkOut{}, Labels: []db.IssueLabel{}}
	for _, e := range edit {
		e(&body)
	}
	return body
}

// fakeComment returns the nth comment of an issue. Its handle is in UID order.
func fakeComment(issue db.Issue, n int, body string) api.CommentOut {
	uid := fmt.Sprintf("01HZNQ7VFPK1XGD8R5MCMT%04d", n)
	var c api.CommentOut
	c.UID, c.Handle = uid, "c:"+strings.ToLower(uid[len(uid)-6:])
	c.IssueUID, c.IssueShortID = issue.UID, issue.ShortID
	c.Author, c.Body, c.CreatedAt = "tester", body, fakeTime.Add(time.Duration(n)*time.Minute)
	return c
}

func fakeLinkPeer(shortID, project string) api.LinkPeer {
	return api.LinkPeer{UID: fakeUID(shortID), ShortID: shortID, Project: project, QualifiedID: project + "#" + shortID, Status: "open"}
}

func fakeProject(id int64, uid, name string) api.ProjectOut {
	return api.ProjectOut{ID: id, UID: uid, Name: name, Metadata: "{}", Active: true, Aliases: []db.ProjectAlias{}}
}

// respondProjects lists the bound project, the target of moves, and others.
func respondProjects(d *clitest.FakeDaemon, others ...api.ProjectOut) {
	var list api.ListProjectsResponse
	list.Body.Projects = append([]api.ProjectOut{
		fakeProject(fakeProjectID, "01HZNQ7VFPK1XGD8R5MABCD4PR", fakeProjectName),
		fakeProject(fakeTargetID, fakeTargetUID, fakeTargetName),
	}, others...)
	d.Respond("GET /api/v1/projects", list)
	for _, project := range list.Body.Projects {
		var show api.ShowProjectResponse
		show.Body.Project, show.Body.Aliases = project, []db.ProjectAlias{}
		d.Respond(fmt.Sprintf("GET /api/v1/projects/%d", project.ID), show)
	}
}

func fakeError(status int, code, message string) api.ErrorEnvelope {
	return api.ErrorEnvelope{Status: status, Error: api.ErrorBody{Code: code, Message: message}}
}

// dropConnection ends a request without a response.
func dropConnection(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }

// printedArgs splits a command that kata printed for a shell into the arguments
// after the program name. The fixtures need no escaped quotes.
func printedArgs(t *testing.T, command string) []string {
	t.Helper()
	require.NotContains(t, command, `\'`)
	var args []string
	var word strings.Builder
	quoted, started := false, false
	for _, r := range strings.TrimPrefix(command, "& ") + " " {
		switch {
		case r == '\'':
			quoted, started = !quoted, true
		case r == ' ' && !quoted:
			if started {
				args = append(args, word.String())
			}
			word.Reset()
			started = false
		default:
			word.WriteRune(r)
			started = true
		}
	}
	require.False(t, quoted, command)
	require.NotEmpty(t, args)
	require.Equal(t, "kata", args[0])
	return args[1:]
}
