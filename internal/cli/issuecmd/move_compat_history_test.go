package issuecmd

import (
	"encoding/json/v2"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/db"
)

func TestMoveCLI_LegacyDaemonContract(t *testing.T) {
	for _, single := range []bool{false, true} {
		for _, dry := range []bool{false, true} {
			t.Run(map[bool]string{false: "tree", true: "single"}[single]+map[bool]string{false: "_write", true: "_dry"}[dry], func(t *testing.T) {
				moves := 0
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch r.URL.Path {
					case "/api/v1/health":
						_, _ = w.Write([]byte(`{"ok":true,"api_schema_version":"0.34.0"}`))
					case "/api/v1/projects/resolve":
						_, _ = w.Write([]byte(`{"project":{"id":1,"name":"source-project","uid":"01HZNQ7VFPK1XGD8R5MABXD4EX"}}`))
					case "/api/v1/projects":
						_, _ = w.Write([]byte(`{"projects":[{"id":1,"name":"source-project","uid":"01HZNQ7VFPK1XGD8R5MABXD4EX"},{"id":2,"name":"target-project","uid":"01HZNQ7VFPK1XGD8R5MABCD4EX"}]}`))
					case "/api/v1/projects/1", "/api/v1/projects/2":
						_, _ = w.Write([]byte(`{"aliases":[]}`))
					case "/api/v1/projects/1/issues/abc1":
						_, _ = w.Write([]byte(`{"issue":{"id":1,"project_id":1,"short_id":"abc1","revision":1}}`))
					case "/api/v1/projects/1/issues/abc1/actions/move":
						moves++
						var body map[string]any
						require.NoError(t, json.UnmarshalRead(r.Body, &body))
						assert.NotContains(t, body, "single", "legacy daemons reject this property")
						_, _ = w.Write([]byte(`{"issue":{"id":1,"project_id":1,"short_id":"abc1"},"changed":true,"new_short_id":"abc1"}`))
					default:
						http.NotFound(w, r)
					}
				}))
				t.Cleanup(server.Close)
				args := []string{"--project", "source-project", "move", "abc1", "target-project"}
				if single {
					args = append(args, "--single")
				}
				if dry {
					args = append(args, "--dry")
				}
				_, _, err := clitest.ExecuteRootCapture(t, clitest.ContextWithBaseURL(t.Context(), server.URL), args...)
				if single {
					require.NoError(t, err)
					assert.Equal(t, 1, moves)
				} else {
					require.Error(t, err)
					assert.Contains(t, err.Error(), "upgrade the daemon")
					assert.Zero(t, moves)
				}
			})
		}
	}
}

// An old reference still finds an issue that moved. The output must then name the
// project that holds the issue now, not the project of the reference.
func TestMoveCLI_HistoricalReferenceUsesCurrentProject(t *testing.T) {
	const nextUID = "01HZNQ7VFPK1XGD8R5MABCD4NX"
	issue := fakeStoredIssue("gabc4", "moving task", func(i *db.Issue) { i.ProjectID = fakeTargetID })
	for _, mode := range []string{"--format=human", "--agent", "--json"} {
		for _, dry := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s dry=%t", mode, dry), func(t *testing.T) {
				d := newBoundFakeDaemon(t)
				// The last project has the ID of the current one as its name.
				respondProjects(d, fakeProject(9, nextUID, "next-project"), fakeProject(10, "01HZNQ7VFPK1XGD8R5MABCD4NM", fmt.Sprint(fakeTargetID)))
				var reply api.MoveIssueResponse
				args := []string{"move", "example-project#abc4", "next-project", mode}
				if dry {
					args = append(args, "--dry")
					reply.Body.Issue, reply.Body.Issues = issue, []db.Issue{issue}
				} else {
					d.Respond("GET "+fakeIssuePathIn(fakeProjectID, "abc4"), fakeShow(issue))
					reply = movedReply(issue, "gabc4")
					reply.Body.Issue.ProjectID = 9
				}
				d.Respond("POST "+movePath("abc4"), reply)
				out := d.Output(args...)
				var sent api.MoveIssueRequest
				d.Request("POST", movePath("abc4")).Decode(t, &sent.Body)
				assert.Equal(t, nextUID, sent.Body.ToProjectUID)
				if mode == "--json" && !dry {
					var response moveResponseWire
					require.NoError(t, json.Unmarshal([]byte(out), &response))
					assert.Equal(t, int64(9), response.Issue.ProjectID)
					assert.Equal(t, issue.UID, response.Issue.UID)
					return
				}
				assert.Contains(t, out, "target-project#gabc4")
				assert.NotContains(t, out, "example-project#gabc4")
			})
		}
	}
}
