package issuecmd

import (
	"context"
	"encoding/json/v2"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/db"
)

func movePath(ref string) string { return fakeIssuePathIn(fakeProjectID, ref) + "/actions/move" }

// movedReply is the answer to a move of an issue to the target project, where it
// gets a new short ID.
func movedReply(issue db.Issue, newShortID string, descendants ...db.Issue) api.MoveIssueResponse {
	issue.ProjectID, issue.ProjectUID, issue.ShortID, issue.Revision = fakeTargetID, fakeTargetUID, newShortID, issue.Revision+1
	var moved api.MoveIssueResponse
	moved.Body.Issue, moved.Body.Issues = issue, append([]db.Issue{issue}, descendants...)
	moved.Body.EventID, moved.Body.NewShortID, moved.Body.Changed = 41, &newShortID, true
	return moved
}

// newBatchFakeDaemon knows the projects and issues of a batch move, and moves
// every issue. An override replaces an answer.
func newBatchFakeDaemon(t *testing.T, overrides map[string]http.HandlerFunc, issues ...db.Issue) *clitest.FakeDaemon {
	t.Helper()
	d := newFakeDaemon(t)
	respond := func(pattern string, response http.HandlerFunc) {
		if override, ok := overrides[pattern]; ok {
			response = override
		}
		d.Handle(pattern, response)
	}
	var list api.ListProjectsResponse
	list.Body.Projects = []api.ProjectOut{
		fakeProject(fakeProjectID, "01HZNQ7VFPK1XGD8R5MABCD4PR", fakeProjectName),
		fakeProject(fakeTargetID, fakeTargetUID, fakeTargetName),
		fakeProject(9, "01HZNQ7VFPK1XGD8R5MABCD4TH", "other-project"),
	}
	respond("GET /api/v1/projects", jsonReply(http.StatusOK, list.Body))
	for _, issue := range issues {
		shown := jsonReply(http.StatusOK, fakeShow(issue))
		respond("GET /api/v1/issues/"+issue.UID, shown)
		respond("GET "+fakeIssuePathIn(fakeProjectID, issue.ShortID), shown)
		moved := jsonReply(http.StatusOK, movedReply(issue, "g"+issue.ShortID).Body)
		respond("POST "+movePath(issue.ShortID), moved)
		respond("POST "+movePath(issue.UID), moved)
	}
	return d
}

func jsonReply(status int, body any) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { clitest.WriteJSON(w, status, body) }
}

// moveRequests returns the moves that the daemon received.
func moveRequests(d *clitest.FakeDaemon, issues ...db.Issue) []clitest.APIRequest {
	var sent []clitest.APIRequest
	for _, issue := range issues {
		sent = append(sent, d.Requests("POST", movePath(issue.ShortID))...)
		sent = append(sent, d.Requests("POST", movePath(issue.UID))...)
	}
	return sent
}

type moveBatchReply struct {
	Summary moveBatchSummary  `json:"summary"`
	Results []moveBatchResult `json:"results"`
}

// writeRefs writes a file for --refs-from.
func writeRefs(t *testing.T, lines ...string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "refs")
	require.NoError(t, os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600))
	return path
}

// runMoveBatchJSON runs a batch move with --json.
func runMoveBatchJSON(t *testing.T, d *clitest.FakeDaemon, args ...string) (moveBatchReply, string, error) {
	t.Helper()
	return runMoveBatchJSONIn(d.Context(), t, args...)
}

func runMoveBatchJSONIn(ctx context.Context, t *testing.T, args ...string) (moveBatchReply, string, error) {
	t.Helper()
	out, stderr, err := clitest.ExecuteRootCapture(t, ctx, append([]string{"--json", "move"}, args...)...)
	var reply moveBatchReply
	require.NoError(t, json.Unmarshal([]byte(out), &reply), out)
	return reply, stderr, err
}
