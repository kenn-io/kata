package issuecmd

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

func setupMoveCLIProjects(t *testing.T) (*testenv.Env, string, db.Project, db.Project, db.Issue) {
	t.Helper()
	env, dir := clitest.SetupCLIEnv(t)
	ctx := t.Context()
	source, err := env.DB.CreateProject(ctx, "source-project")
	require.NoError(t, err)
	target, err := env.DB.CreateProject(ctx, "target-project")
	require.NoError(t, err)
	issue, _, err := env.DB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: source.ID,
		Title:     "misfiled issue",
		Author:    "tester",
	})
	require.NoError(t, err)
	return env, dir, source, target, issue
}

func TestMoveCLI_RoundTrip(t *testing.T) {
	env, dir, source, target, issue := setupMoveCLIProjects(t)

	out := clitest.RunCLI(t, env, dir, "--project", source.Name, "move", issue.ShortID, target.Name)

	assert.Contains(t, out, source.Name+"#"+issue.ShortID)
	assert.Contains(t, out, target.Name+"#")
	stored, err := env.DB.IssueByUID(t.Context(), issue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	assert.Equal(t, target.ID, stored.ProjectID)
	assert.NotEmpty(t, stored.ShortID)
}

func TestMoveCLI_EmptyRefsFileDoesNotMoveIssue(t *testing.T) {
	env, dir, source, target, root := setupMoveCLIProjects(t)
	_, _, err := clitest.ExecuteRootCapture(t, clitest.ContextWithBaseURL(t.Context(), env.URL), "--workspace", dir, "move", "--refs-from", "", source.Name+"#"+root.ShortID, target.Name)
	assert.ErrorContains(t, err, "--refs-from requires a file path")
	storedRoot, err := env.DB.IssueByID(t.Context(), root.ID)
	require.NoError(t, err)
	assert.Equal(t, source.ID, storedRoot.ProjectID)
}

func TestMoveCLI_DryRunDoesNotMoveIssue(t *testing.T) {
	env, dir, source, target, issue := setupMoveCLIProjects(t)

	out := clitest.RunCLI(t, env, dir, "--project", source.Name, "move", issue.ShortID, target.Name, "--dry")

	assert.Contains(t, out, "dry-run")
	assert.Contains(t, out, source.Name+"#"+issue.ShortID)
	assert.Contains(t, out, "project "+target.Name)
	stored, err := env.DB.IssueByID(t.Context(), issue.ID)
	require.NoError(t, err)
	assert.Equal(t, source.ID, stored.ProjectID)
	assert.Equal(t, issue.ShortID, stored.ShortID)
}

func TestMoveCLI_WithCommentAppendsToMovedIssue(t *testing.T) {
	env, dir, source, target, issue := setupMoveCLIProjects(t)

	clitest.RunCLI(t, env, dir, "--project", source.Name, "move", issue.ShortID, target.Name,
		"--comment", "relocated to the target project")

	stored, err := env.DB.IssueByUID(t.Context(), issue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	got := clitest.FetchIssueViaHTTPWithComments(t, env, target.ID, stored.ShortID)
	require.Len(t, got.Comments, 1)
	assert.Equal(t, "relocated to the target project", got.Comments[0].Body)
}

// Contract: the default CLI preview lists all descendants; --single opts out.
func TestMoveCLI_Tree(t *testing.T) {
	for _, single := range []bool{false, true} {
		t.Run(map[bool]string{false: "tree", true: "single"}[single], func(t *testing.T) {
			env, dir, source, target, root := setupMoveCLIProjects(t)
			child, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: source.ID, Title: "child", Author: "tester", Links: []db.InitialLink{{Type: "parent", ToNumber: root.ID}}})
			require.NoError(t, err)
			args := []string{"--project", source.Name, "move", root.ShortID, target.Name}
			if single {
				args = append(args, "--single")
			}
			preview := clitest.RunCLI(t, env, dir, append(args, "--dry")...)
			if single {
				assert.NotContains(t, preview, child.ShortID)
			} else {
				assert.Contains(t, preview, child.ShortID)
			}
			clitest.RunCLI(t, env, dir, args...)
			stored, err := env.DB.IssueByID(t.Context(), child.ID)
			require.NoError(t, err)
			expected := target.ID
			if single {
				expected = source.ID
			}
			assert.Equal(t, expected, stored.ProjectID)
		})
	}
}

func TestMoveCLI_OldReference(t *testing.T) {
	env, dir, source, target, issue := setupMoveCLIProjects(t)
	clitest.RunCLI(t, env, dir, "--project", source.Name, "move", issue.ShortID, target.Name)
	oldRef := source.Name + "#" + issue.ShortID
	sourceDir, targetDir := t.TempDir(), t.TempDir()
	for _, workspace := range []struct{ dir, project string }{{sourceDir, source.Name}, {targetDir, target.Name}} {
		require.NoError(t, os.WriteFile(filepath.Join(workspace.dir, ".kata.toml"), []byte("version = 1\n[project]\nname = \""+workspace.project+"\"\n"), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(workspace.dir, "reading.md"), []byte("fixture"), 0o600))
	}
	clitest.RunCLI(t, env, dir, "meta", "set", "--json-value", oldRef, "context.paths", `["reading.md"]`)
	peer := clitest.CreateIssue(t, env, target.ID, "related target")
	clitest.CreateLinkViaHTTP(t, env, target.ID, issue.ShortID, "related", peer)
	for _, tc := range []struct {
		name string
		args []string
		link string
	}{
		{"human", nil, "related: " + peer + "\n"},
		{"agent", []string{"--agent"}, "type=related issue=" + peer + "\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := clitest.RunCLI(t, env, sourceDir, append([]string{"brief", oldRef}, tc.args...)...)
			assert.Contains(t, out, tc.link)
			assert.Contains(t, out, "kind=related ref="+peer+" ")
		})
	}
	for _, tc := range []struct {
		dir, path string
		exists    *bool
	}{
		{sourceDir, "reading.md", nil},
		{targetDir, filepath.Join(targetDir, "reading.md"), new(true)},
	} {
		var result struct {
			Context struct {
				Paths []struct {
					Path   string
					Exists *bool
				}
				Issues []struct{ Ref string }
			}
		}
		require.NoError(t, json.Unmarshal([]byte(clitest.RunCLI(t, env, tc.dir, "brief", oldRef, "--json")), &result))
		require.Len(t, result.Context.Paths, 1)
		assert.Equal(t, tc.path, result.Context.Paths[0].Path)
		assert.Equal(t, tc.exists, result.Context.Paths[0].Exists)
		require.Len(t, result.Context.Issues, 1)
		assert.Equal(t, peer, result.Context.Issues[0].Ref)
	}
	sourcePeer := clitest.CreateIssue(t, env, source.ID, "related source")
	clitest.CreateLinkViaHTTP(t, env, target.ID, issue.ShortID, "related", source.Name+"#"+sourcePeer)
	for _, command := range []string{"show", "brief"} {
		for _, tc := range []struct {
			name, prefix string
			args         []string
		}{
			{"human", "related: ", nil},
			{"agent", "type=related issue=", []string{"--agent"}},
		} {
			t.Run(command+"/"+tc.name+"/peer projects", func(t *testing.T) {
				out := clitest.RunCLI(t, env, sourceDir, append([]string{command, oldRef}, tc.args...)...) + "\n"
				assert.Contains(t, out, tc.prefix+peer+"\n")
				assert.Contains(t, out, tc.prefix+source.Name+"#"+sourcePeer+"\n")
			})
		}
	}
	assert.Contains(t, clitest.RunCLI(t, env, dir, "--project", source.Name, "show", issue.UID), "misfiled issue")
	assert.Contains(t, clitest.RunCLI(t, env, dir, "show", oldRef), "misfiled issue")
	clitest.RunCLI(t, env, dir, "edit", oldRef, "--title", "continued work")
	got, err := env.DB.IssueByID(t.Context(), issue.ID)
	require.NoError(t, err)
	assert.Equal(t, "continued work", got.Title)

	_, err = env.DB.CreateProject(t.Context(), clitest.Itoa(target.ID))
	require.NoError(t, err)
	clitest.RunCLI(t, env, dir, "move", oldRef, source.Name)
	stored, err := env.DB.IssueByUID(t.Context(), issue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	assert.Equal(t, source.ID, stored.ProjectID)
}

// Contract: subtree output names every moved issue. Previews qualify each
// issue's current project; moves report each descendant's new reference.
func TestMoveCLI_TreeOutputNamesDescendants(t *testing.T) {
	for _, agent := range []bool{false, true} {
		t.Run(map[bool]string{false: "human", true: "agent"}[agent], func(t *testing.T) {
			env, dir, source, target, root := setupMoveCLIProjects(t)
			other, err := env.DB.CreateProject(t.Context(), "other-project")
			require.NoError(t, err)
			child, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: other.ID, Title: "child elsewhere", Author: "tester", Links: []db.InitialLink{{Type: "parent", ToNumber: root.ID}}})
			require.NoError(t, err)
			args := []string{"--project", source.Name, "move", root.ShortID, target.Name}
			if agent {
				args = append(args, "--agent")
			}
			preview := clitest.RunCLI(t, env, dir, append(args, "--dry")...)
			assert.Contains(t, preview, other.Name+"#"+child.ShortID)
			out := clitest.RunCLI(t, env, dir, args...)
			moved, err := env.DB.IssueByID(t.Context(), child.ID)
			require.NoError(t, err)
			assert.Contains(t, out, target.Name+"#"+moved.ShortID)
			assert.Contains(t, out, child.UID)
		})
	}
}

func TestMoveCLI_FederatedOldReferenceUsesCurrentClaim(t *testing.T) {
	t.Setenv("KATA_AUTHOR", "tester")
	env, dir, source, target, issue := setupMoveCLIProjects(t)
	_, err := env.DB.EnableProjectFederation(t.Context(), source.ID, "tester")
	require.NoError(t, err)
	_, err = env.DB.EnableProjectFederation(t.Context(), target.ID, "tester")
	require.NoError(t, err)
	_, err = env.DB.AcquireClaim(t.Context(), db.AcquireClaimParams{ProjectID: source.ID, IssueRef: issue.UID, Principal: db.ClaimPrincipal{HolderInstanceUID: env.DB.InstanceUID(), Holder: "tester", ClientKind: "cli"}, ClaimKind: "hard", Now: time.Now().UTC()})
	require.NoError(t, err)
	clitest.RunCLI(t, env, dir, "--project", source.Name, "move", issue.ShortID, target.Name)
	clitest.RunCLI(t, env, dir, "edit", source.Name+"#"+issue.ShortID, "--title", "continued work")
	got, err := env.DB.IssueByID(t.Context(), issue.ID)
	require.NoError(t, err)
	assert.Equal(t, "continued work", got.Title)
}
