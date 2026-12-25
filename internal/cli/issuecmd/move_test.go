package issuecmd

import (
	"encoding/json/v2"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/brief"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/db"
)

// A move names every issue that moved with it, by its new reference.
func TestMoveOutput(t *testing.T) {
	root, child := fakeStoredIssue("abc4", "root", func(i *db.Issue) { i.Revision = 3 }), fakeStoredIssue("bbb2", "child")
	child.ProjectID = fakeTargetID
	for _, tc := range []struct{ mode, want string }{
		{"", "moved example-project#abc4 to target-project#gabc4\n  target-project#bbb2 " + child.UID + " child\n"},
		{"--agent", "OK move example-project#abc4 changed=true dry_run=false\n- from=example-project#abc4 to=target-project#gabc4 event_id=41\n" +
			"- descendant_uid=" + child.UID + " to=target-project#bbb2 title=child\n"},
		{"--quiet", ""},
		{"--json", ""},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			d := newBoundFakeDaemon(t)
			respondProjects(d)
			respondShow(d, fakeShow(root))
			d.Respond("POST "+movePath("abc4"), movedReply(root, "gabc4", child))
			args := []string{"--as", "worker", "move", "abc4", fakeTargetName}
			if tc.mode != "" {
				args = append(args, tc.mode)
			}
			out := d.Output(args...)
			if tc.mode == "--json" {
				var got api.MoveIssueResponse
				require.NoError(t, json.Unmarshal([]byte(out), &got.Body))
				assert.Equal(t, movedReply(root, "gabc4", child).Body, got.Body)
			} else {
				assert.Equal(t, tc.want, out)
			}
			sent := d.Request("POST", movePath("abc4"))
			assert.JSONEq(t, `{"actor":"worker","to_project_uid":"`+fakeTargetUID+`"}`, string(sent.Body))
			assert.Equal(t, `"rev-3"`, sent.Header.Get("If-Match"))
		})
	}
}

// The comment goes to the project and short ID that the issue has after the move.
func TestMoveSingleWithComment(t *testing.T) {
	d := newBoundFakeDaemon(t)
	respondProjects(d)
	issue := fakeStoredIssue("abc4", "misfiled issue")
	respondShow(d, fakeShow(issue))
	d.Respond("POST "+movePath("abc4"), movedReply(issue, "gabc4"))
	comments := fakeIssuePathIn(fakeTargetID, "gabc4") + "/comments"
	d.Respond("POST "+comments, api.CommentResponse{})
	t.Setenv("KATA_TEAMMATE", "reviewer-7")
	d.Output("--as", "worker", "move", "abc4", fakeTargetName, "--single", "--comment", "relocated to the target project")
	assert.JSONEq(t, `{"actor":"worker","single":true,"to_project_uid":"`+fakeTargetUID+`"}`, string(d.Request("POST", movePath("abc4")).Body))
	assert.JSONEq(t, `{"actor":"worker","teammate":"reviewer-7","body":"relocated to the target project"}`, string(d.Request("POST", comments).Body))
}

// An old reference can lead to an issue that is in another project now. Its links
// are then relative to that project, and its reading list is relative to that
// project's folder.
func TestShowAndBriefOfAMovedIssueUseItsCurrentProject(t *testing.T) {
	moved := fakeStoredIssue("gabc4", "misfiled issue", func(i *db.Issue) {
		i.ProjectID, i.Metadata = fakeTargetID, `{"context.paths":["reading.md"]}`
	})
	peer, sourcePeer := fakeStoredIssue("ppp1", "related target"), fakeStoredIssue("sss2", "related source")
	setup := func(t *testing.T, folder string) *clitest.FakeDaemon {
		d := newFakeDaemon(t)
		require.NoError(t, config.WriteProjectConfig(d.Dir, folder))
		respondResolve(d, fakeProjectName)
		respondProjects(d)
		self := fakeLinkPeer("gabc4", fakeTargetName)
		d.Respond("GET "+fakeIssuePathIn(fakeProjectID, "abc4"), fakeShow(moved, func(b *api.ShowIssueResponseBody) {
			b.Links = []api.LinkOut{
				{Type: "related", From: self, To: fakeLinkPeer("ppp1", fakeTargetName)},
				{Type: "related", From: self, To: fakeLinkPeer("sss2", fakeProjectName)},
			}
		}))
		d.Respond("GET /api/v1/issues/"+peer.UID, fakeShow(peer))
		d.Respond("GET /api/v1/issues/"+sourcePeer.UID, fakeShow(sourcePeer))
		return d
	}
	for _, command := range []string{"show", "brief"} {
		t.Run(command, func(t *testing.T) {
			d := setup(t, fakeProjectName)
			human := d.Output(command, "example-project#abc4")
			assert.Contains(t, human, "target-project#gabc4  misfiled issue")
			assert.Contains(t, human, "\nrelated: target-project#ppp1\nrelated: example-project#sss2\n")
			agent := d.Output(command, "example-project#abc4", "--agent")
			assert.Contains(t, agent, "OK "+command+" target-project#gabc4\n")
			assert.Contains(t, agent, "\n- type=related issue=target-project#ppp1\n- type=related issue=example-project#sss2\n")
			if command == "brief" {
				assert.Contains(t, agent, "\n- kind=related ref=target-project#ppp1 title=\"related target\" status=open\n- kind=related ref=example-project#sss2 title=\"related source\" status=open\n")
			}
		})
	}
	for _, folder := range []string{fakeProjectName, fakeTargetName} {
		t.Run("reading list in the folder of "+folder, func(t *testing.T) {
			d := setup(t, folder)
			var got struct {
				Context brief.Context `json:"context"`
			}
			require.NoError(t, json.Unmarshal([]byte(d.Output("--workspace", d.Dir, "brief", "example-project#abc4", "--json")), &got))
			want := brief.Path{Path: "reading.md"}
			if folder == fakeTargetName {
				want = brief.Path{Path: filepath.Join(d.Dir, "reading.md"), Exists: new(false)}
			}
			assert.Equal(t, []brief.Path{want}, got.Context.Paths)
		})
	}
}

func TestMoveReportsARefusal(t *testing.T) {
	d := newBoundFakeDaemon(t)
	respondProjects(d)
	respondShow(d, fakeShow(fakeStoredIssue("abc4", "changed issue")))
	d.RespondStatus("POST "+movePath("abc4"), http.StatusPreconditionFailed, fakeError(http.StatusPreconditionFailed, "revision_conflict", "issue revision is 2"))
	out, _, err := d.Run("move", "abc4", fakeTargetName, "--comment", "must not be posted")
	assert.ErrorContains(t, err, "issue revision is 2")
	assert.Empty(t, out)
}

func TestMoveAllowsLongRunningRequest(t *testing.T) {
	for _, dryRun := range []bool{false, true} {
		name := "write"
		if dryRun {
			name = "dry-run"
		}
		t.Run(name, func(t *testing.T) {
			d := newBoundFakeDaemon(t)
			respondProjects(d)
			root := fakeStoredIssue("abc4", "large subtree")
			respondShow(d, fakeShow(root))
			d.Handle("POST "+movePath("abc4"), func(w http.ResponseWriter, _ *http.Request) {
				time.Sleep(300 * time.Millisecond)
				if dryRun {
					reply := movedReply(root, "gabc4")
					reply.Body.Issue = root
					reply.Body.Issues = []db.Issue{root}
					reply.Body.Changed = false
					clitest.WriteJSON(w, http.StatusOK, reply.Body)
					return
				}
				clitest.WriteJSON(w, http.StatusOK, movedReply(root, "gabc4").Body)
			})
			t.Setenv("KATA_HTTP_TIMEOUT", "100ms")

			args := []string{"--as", "worker", "move", "abc4", fakeTargetName}
			if dryRun {
				args = append(args, "--dry-run")
			}
			out := d.Output(args...)
			if dryRun {
				assert.Contains(t, out, "dry-run: would move example-project#abc4 to project target-project")
			} else {
				assert.Contains(t, out, "moved example-project#abc4 to target-project#gabc4")
			}
		})
	}
}
