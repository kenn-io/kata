package issuecmd

import (
	"encoding/json/v2"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/db"
)

// A preview must not read the issue first, because that read can refresh a
// federation claim. The fake daemon fails the test if a preview reads the issue
// or posts the comment.
func TestMovePreviewOutput(t *testing.T) {
	root := fakeStoredIssue("abc4", "root")
	child := fakeStoredIssue("bbb2", "child elsewhere", func(i *db.Issue) { i.ProjectID, i.ProjectUID = 9, "01HZNQ7VFPK1XGD8R5MABCD4TH" })
	for _, tc := range []struct{ mode, want string }{
		{"", "dry-run: would move example-project#abc4 to project target-project; target short_id will be assigned by the daemon\n" +
			"  example-project#abc4 root\n  other-project#bbb2 child elsewhere\n"},
		{"--agent", "OK move example-project#abc4 changed=false dry_run=true\n" +
			"- uid=" + root.UID + ` ref=example-project#abc4 short_id=abc4 project_uid="" title=root` + "\n" +
			"- uid=" + child.UID + ` ref=other-project#bbb2 short_id=bbb2 project_uid=01HZNQ7VFPK1XGD8R5MABCD4TH title="child elsewhere"` + "\n" +
			"- from=example-project#abc4 to_project=target-project\n"},
		{"--quiet", ""},
		{"--json", ""},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			d := newBoundFakeDaemon(t)
			respondProjects(d, fakeProject(9, "01HZNQ7VFPK1XGD8R5MABCD4TH", "other-project"))
			var preview api.MoveIssueResponse
			preview.Body.Issue, preview.Body.Issues = root, []db.Issue{root, child}
			d.Respond("POST "+movePath("abc4"), preview)
			args := []string{"--as", "worker", "move", "abc4", fakeTargetName, "--dry", "--comment", "preview only"}
			if tc.mode != "" {
				args = append(args, tc.mode)
			}
			out := d.Output(args...)
			if tc.mode == "--json" {
				var got struct {
					DryRun    bool            `json:"dry_run"`
					Changed   bool            `json:"changed"`
					From      string          `json:"from"`
					ToProject string          `json:"to_project"`
					Issues    []moveIssueWire `json:"issues"`
				}
				require.NoError(t, json.Unmarshal([]byte(out), &got))
				assert.True(t, got.DryRun)
				assert.False(t, got.Changed)
				assert.Equal(t, "example-project#abc4", got.From)
				assert.Equal(t, fakeTargetName, got.ToProject)
				require.Len(t, got.Issues, 2)
				assert.Equal(t, child.UID, got.Issues[1].UID)
			} else {
				assert.Equal(t, tc.want, out)
			}
			sent := d.Request("POST", movePath("abc4"))
			assert.JSONEq(t, `{"actor":"worker","dry_run":true,"to_project_uid":"`+fakeTargetUID+`"}`, string(sent.Body))
			assert.Empty(t, sent.Header.Values("If-Match"))
		})
	}
}

func TestMovePreviewReportsARefusal(t *testing.T) {
	d := newBoundFakeDaemon(t)
	respondProjects(d)
	const message = "cross-project moves involving a federated project are unsupported"
	d.RespondStatus("POST "+movePath("abc4"), http.StatusConflict, fakeError(http.StatusConflict, "federated_project", message))
	out, _, err := d.Run("move", "abc4", fakeTargetName, "--dry")
	assert.Equal(t, message, clitest.RequireCLIError(t, err, cli.ExitConflict).Message)
	assert.Empty(t, out)
}

func TestMoveDryRunFlagWithSingle(t *testing.T) {
	d := newBoundFakeDaemon(t)
	respondProjects(d)
	var preview api.MoveIssueResponse
	preview.Body.Issue = fakeStoredIssue("abc4", "root")
	d.Respond("POST "+movePath("abc4"), preview)
	assert.Contains(t, d.Output("--as", "worker", "move", "abc4", fakeTargetName, "--single", "--dry-run", "--dry-run=true"), "dry-run: would move")
	assert.JSONEq(t, `{"actor":"worker","dry_run":true,"single":true,"to_project_uid":"`+fakeTargetUID+`"}`, string(d.Request("POST", movePath("abc4")).Body))
}

func TestMoveRejectsBadArgumentsBeforeAnyRequest(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want []string
	}{
		{"conflicting dry run flags", []string{"abc4", fakeTargetName, "--dry-run=false", "--dry=true"}, []string{"flag conflict", "--dry-run", "--dry"}},
		{"dry run of a batch", []string{"abc4", "def5", fakeTargetName, "--dry-run"}, []string{"--dry-run accepts one issue ref and a target project"}},
		{"empty file name", []string{"--refs-from", "", "example-project#abc4", fakeTargetName}, []string{"--refs-from requires a file path"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := clitest.NewFakeDaemon(t).Run(append([]string{"--project", fakeProjectName, "move"}, tc.args...)...)
			for _, want := range tc.want {
				assert.ErrorContains(t, err, want)
			}
		})
	}
}

func TestMoveSurfacesWarningsAcrossModes(t *testing.T) {
	const warning = "this task stays on this computer; target-project cannot reconnect until you move it back. To share it, create a new task after reconnecting."
	root := fakeStoredIssue("abc4", "root")
	for _, dryRun := range []bool{false, true} {
		for _, mode := range []string{"", "--quiet", "--agent", "--json"} {
			t.Run(mode+"/dry="+map[bool]string{false: "false", true: "true"}[dryRun], func(t *testing.T) {
				d := newBoundFakeDaemon(t)
				respondProjects(d)
				var resp api.MoveIssueResponse
				if dryRun {
					resp.Body.Issue = root
					resp.Body.Issues = []db.Issue{root}
				} else {
					d.Respond("GET "+fakeIssuePathIn(fakeProjectID, "abc4"), fakeShow(root))
					resp = movedReply(root, "gabc4")
				}
				resp.Body.Warnings = []string{warning}
				d.Respond("POST "+movePath("abc4"), resp)

				args := []string{"--as", "worker", "move", "abc4", fakeTargetName}
				if dryRun {
					args = append(args, "--dry-run")
				}
				if mode != "" {
					args = append(args, mode)
				}
				stdout, stderr, err := d.Run(args...)
				require.NoError(t, err)
				switch mode {
				case "":
					assert.Contains(t, stderr, "warning: "+warning)
				case "--quiet":
					assert.Empty(t, stdout)
					assert.Contains(t, stderr, "warning: "+warning)
				case "--agent":
					assert.Contains(t, stdout, `warning="`+warning+`"`)
					assert.Empty(t, stderr)
				case "--json":
					var got struct {
						Warnings []string `json:"warnings"`
					}
					require.NoError(t, json.Unmarshal([]byte(stdout), &got))
					assert.Equal(t, []string{warning}, got.Warnings)
					assert.Empty(t, stderr)
				}
			})
		}
	}
}
