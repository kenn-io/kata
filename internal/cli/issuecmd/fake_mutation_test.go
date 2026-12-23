package issuecmd

import (
	"encoding/json/v2"
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/db"
)

const (
	otherProjectID   = int64(8)
	otherProjectName = "team-project"
)

// newVersionedFakeDaemon is newBoundFakeDaemon for a daemon that reports an API
// version. It knows a second project, team-project, and answers for the project
// that a command names.
func newVersionedFakeDaemon(t *testing.T, version string) *clitest.FakeDaemon {
	t.Helper()
	d := clitest.NewFakeDaemon(t)
	t.Chdir(d.Dir)
	require.NoError(t, config.WriteProjectConfig(d.Dir, fakeProjectName))
	respondHealth(d, version)
	projects := map[string]api.ProjectOut{}
	for id, name := range map[int64]string{fakeProjectID: fakeProjectName, otherProjectID: otherProjectName} {
		projects[name] = api.ProjectOut{ID: id, UID: fmt.Sprintf("01HZNQ7VFPK1XGD8R5MABCD4P%d", id), Name: name, Active: true}
	}
	d.Handle("POST /api/v1/projects/resolve", func(w http.ResponseWriter, r *http.Request) {
		var in api.ResolveProjectRequest
		if err := json.UnmarshalRead(r.Body, &in.Body); err != nil {
			t.Errorf("read project lookup: %v", err)
		}
		project, ok := projects[in.Body.Name]
		if !ok {
			t.Errorf("lookup of unknown project %q", in.Body.Name)
		}
		clitest.WriteJSON(w, http.StatusOK, api.ProjectResolveBody{Project: project})
	})
	return d
}

// respondOtherProject answers a lookup of team-project by its ID.
func respondOtherProject(d *clitest.FakeDaemon) {
	var project api.ShowProjectResponse
	project.Body.Project = api.ProjectOut{ID: otherProjectID, Name: otherProjectName, Active: true}
	d.Respond(fmt.Sprintf("GET /api/v1/projects/%d", otherProjectID), project)
}

// fakeIssuePath is the path of an issue in the bound project, or of an action or
// comment below it. Commands that look the project up first use it.
func fakeIssuePath(ref, below string) string {
	return fmt.Sprintf("/api/v1/projects/%d/issues/%s%s", fakeProjectID, ref, below)
}

// fakeNamedIssuePath is fakeIssuePath for commands that leave the project lookup
// to the daemon.
func fakeNamedIssuePath(ref, below string) string {
	return "/api/v1/projects/name:" + fakeProjectName + "/issues/" + ref + below
}

// fakeEvent is the event of a change to issue. A nil payload is an empty one.
func fakeEvent(t *testing.T, issue api.IssueOut, payload any) *db.Event {
	t.Helper()
	if payload == nil {
		payload = map[string]any{}
	}
	raw, err := json.Marshal(payload)
	require.NoError(t, err)
	return &db.Event{ProjectID: issue.ProjectID, ProjectName: fakeProjectName, Payload: string(raw)}
}

func fakeMutation(t *testing.T, issue api.IssueOut, payload any) api.MutationResponse {
	t.Helper()
	var out api.MutationResponse
	out.Body.Issue, out.Body.Changed, out.Body.Event = issue.Issue, true, fakeEvent(t, issue, payload)
	return out
}

func fakeShow(issue api.IssueOut, edit ...func(*api.ShowIssueResponseBody)) api.ShowIssueResponse {
	out := api.ShowIssueResponse{Body: api.ShowIssueResponseBody{Issue: api.ShowIssueOut{Issue: issue.Issue}}}
	for _, e := range edit {
		e(&out.Body)
	}
	return out
}

func fakeError(code, message, hint string) api.ErrorEnvelope {
	return api.ErrorEnvelope{Error: api.ErrorBody{Code: code, Message: message, Hint: hint}}
}

// respondComment accepts follow-up comments at a path, once every request in
// after has arrived.
func respondComment(t *testing.T, d *clitest.FakeDaemon, path string, after string) {
	t.Helper()
	d.Handle("POST "+path, func(w http.ResponseWriter, r *http.Request) {
		if after != "" && len(d.Requests(http.MethodPost, after))+len(d.Requests(http.MethodPatch, after)) == 0 {
			t.Errorf("%s was sent before the change it follows", r.URL.Path)
		}
		var out api.CommentResponse
		out.Body.Changed = true
		clitest.WriteJSON(w, http.StatusOK, out.Body)
	})
}

// commentBodies returns the text of each comment sent to a path.
func commentBodies(t *testing.T, d *clitest.FakeDaemon, path string) []string {
	t.Helper()
	var out []string
	for _, r := range d.Requests(http.MethodPost, path) {
		var in api.CommentRequest
		r.Decode(t, &in.Body)
		out = append(out, in.Body.Body)
	}
	return out
}
