package commands

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/cli/projectcmd"
	"go.kenn.io/kata/internal/cli/realdaemon"
	"go.kenn.io/kata/internal/client"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
	"go.kenn.io/kata/internal/testfix"
	"go.kenn.io/kata/pkg/client/generated"
)

func TestFinishMutationRepairsBindingBeforeReportingDecodeError(t *testing.T) {
	decodeErr := errors.New("decode response")
	repaired := ""
	p := &cli.ProjectMutation{Name: "old-project", Repair: func(name string) error {
		repaired = name
		return nil
	}}
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"X-Kata-Project-Name": []string{"renamed-project"}},
	}

	_, err := p.FinishMutation(resp, nil, decodeErr)
	require.ErrorIs(t, err, decodeErr)
	assert.Equal(t, "renamed-project", repaired)
}

func TestHistoricalMutationFollowupCommentUsesStableIssueUID(t *testing.T) {
	for _, operation := range []string{"edit", "label add"} {
		t.Run(operation, func(t *testing.T) {
			t.Setenv("KATA_AUTHOR", "worker")
			env, dir := realdaemon.SetupCLIEnv(t)
			source, err := env.DB.CreateProject(t.Context(), "source-project")
			require.NoError(t, err)
			target, err := env.DB.CreateProject(t.Context(), "target-project")
			require.NoError(t, err)
			issue, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{
				ProjectID: source.ID, UID: "01HZNQ7VFPK1XGD8R5MABCD4EX", Title: "moved task", Author: "worker",
			})
			require.NoError(t, err)
			collision, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{
				ProjectID: target.ID, UID: "01HZNQ7VFPK1XGD8R5MABXD4EX", Title: "existing target task", Author: "worker",
			})
			require.NoError(t, err)
			require.Equal(t, issue.ShortID, collision.ShortID)
			_, err = env.DB.MoveIssueProject(t.Context(), db.MoveIssueProjectIn{
				IssueID: issue.ID, FromProjectID: source.ID, ToProjectID: target.ID, IfMatchRev: issue.Revision, Actor: "worker",
			})
			require.NoError(t, err)
			moved, err := env.DB.IssueByID(t.Context(), issue.ID)
			require.NoError(t, err)
			require.NotEqual(t, issue.ShortID, moved.ShortID)
			oldRef := source.Name + "#" + issue.ShortID
			if operation == "edit" {
				realdaemon.RunCLI(t, env, dir, "edit", oldRef, "--title", "continued work", "--comment", "continuing after relocation")
				updated, err := env.DB.IssueByID(t.Context(), issue.ID)
				require.NoError(t, err)
				assert.Equal(t, "continued work", updated.Title)
			} else {
				realdaemon.RunCLI(t, env, dir, "label", "add", oldRef, "example-label", "--comment", "continuing after relocation")
				labels, err := env.DB.LabelsByIssue(t.Context(), issue.ID)
				require.NoError(t, err)
				require.Len(t, labels, 1)
				assert.Equal(t, "example-label", labels[0].Label)
			}
			unrelatedComments, err := env.DB.CommentsByIssue(t.Context(), collision.ID)
			require.NoError(t, err)
			assert.Empty(t, unrelatedComments, "the destination's original short ID belongs to another issue")
			comments, err := env.DB.CommentsByIssue(t.Context(), issue.ID)
			require.NoError(t, err)
			require.Len(t, comments, 1, "the follow-up comment must stay with the mutated issue")
			assert.Equal(t, "continuing after relocation", comments[0].Body)
		})
	}
}

func TestCreateRepairsRenamedWorkspaceAfterInlineResolution(t *testing.T) {
	env := testenv.New(t)
	dir, pid := realdaemon.InitLocalBoundWorkspace(t, env, "old-project")
	_, err := env.DB.RenameProject(t.Context(), pid, "renamed-project")
	require.NoError(t, err)
	realdaemon.RunCLI(t, env, dir, "create", "Example task", "--body", "Example description")
	cfg, err := config.ReadProjectConfig(dir)
	require.NoError(t, err)
	assert.Equal(t, "renamed-project", cfg.Project.Name)
}

func TestMergeRepairsSymlinkedWorkspaceBinding(t *testing.T) {
	clitest.ResetFlags(t)
	dir := testfix.InitGitRepo(t)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "binding.toml"), []byte("version = 1\n[project]\nname = \"old\"\n"), 0o600))
	if err := os.Symlink("binding.toml", filepath.Join(dir, config.ProjectConfigFilename)); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	t.Chdir(dir)
	require.NoError(t, projectcmd.RepairMergedWorkspaceBinding(cli.ProjectRef{Name: "old"}, cli.ProjectRef{Name: "new"}))
	cfg, err := config.ReadProjectConfig(dir)
	require.NoError(t, err)
	assert.Equal(t, "new", cfg.Project.Name)
}

func TestBareIssueMutationsFollowWorkspaceAlias(t *testing.T) {
	for _, change := range []string{"rename", "merge"} {
		for _, operation := range []string{"edit", "comment", "label"} {
			t.Run(change+"/"+operation, func(t *testing.T) {
				env := testenv.New(t)
				dir, pid := realdaemon.InitLocalBoundWorkspace(t, env, "old-project")
				issue, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{
					ProjectID: pid, Title: "Example task", Author: "user-a",
				})
				require.NoError(t, err)
				if change == "rename" {
					_, err = env.DB.RenameProject(t.Context(), pid, "current-project")
					require.NoError(t, err)
					// An unrelated project can reuse the old name. The alias
					// must still select the workspace's original project.
					_, err = env.DB.CreateProject(t.Context(), "old-project")
					require.NoError(t, err)
				} else {
					target, err := env.DB.CreateProject(t.Context(), "current-project")
					require.NoError(t, err)
					_, err = env.DB.MergeProjects(t.Context(), db.MergeProjectsParams{
						SourceProjectID: pid, TargetProjectID: target.ID,
					})
					require.NoError(t, err)
				}
				switch operation {
				case "edit":
					realdaemon.RunCLI(t, env, dir, "edit", issue.ShortID, "--body", "Updated description")
					updated, err := env.DB.IssueByID(t.Context(), issue.ID)
					require.NoError(t, err)
					assert.Equal(t, "Updated description", updated.Body)
				case "comment":
					realdaemon.RunCLI(t, env, dir, "comment", issue.ShortID, "--body", "Example comment")
					comments, err := env.DB.CommentsByIssue(t.Context(), issue.ID)
					require.NoError(t, err)
					require.Len(t, comments, 1)
					assert.Equal(t, "Example comment", comments[0].Body)
				case "label":
					realdaemon.RunCLI(t, env, dir, "label", "add", issue.ShortID, "example-label")
					labels, err := env.DB.LabelsByIssue(t.Context(), issue.ID)
					require.NoError(t, err)
					require.Len(t, labels, 1)
					assert.Equal(t, "example-label", labels[0].Label)
				}
				cfg, err := config.ReadProjectConfig(dir)
				require.NoError(t, err)
				assert.Equal(t, "current-project", cfg.Project.Name)
			})
		}
	}
}

func TestIssueMutationExplicitProjectDoesNotFollowWorkspaceAlias(t *testing.T) {
	for _, selector := range []string{"flag", "qualified"} {
		t.Run(selector, func(t *testing.T) {
			env := testenv.New(t)
			dir, pid := realdaemon.InitLocalBoundWorkspace(t, env, "old-project")
			_, err := env.DB.RenameProject(t.Context(), pid, "current-project")
			require.NoError(t, err)
			reused, err := env.DB.CreateProject(t.Context(), "old-project")
			require.NoError(t, err)
			issue, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{
				ProjectID: reused.ID, Title: "Explicit target", Author: "user-a",
			})
			require.NoError(t, err)
			args := []string{"edit", issue.ShortID, "--body", "Updated description"}
			if selector == "flag" {
				args = append(args, "--project", "old-project")
			} else {
				args[1] = "old-project#" + issue.ShortID
				args = append(args, "--project", "current-project")
			}
			realdaemon.RunCLI(t, env, dir, args...)
			updated, err := env.DB.IssueByID(t.Context(), issue.ID)
			require.NoError(t, err)
			assert.Equal(t, "Updated description", updated.Body)
			cfg, err := config.ReadProjectConfig(dir)
			require.NoError(t, err)
			assert.Equal(t, "old-project", cfg.Project.Name)
		})
	}
}

func TestRelationshipEditFollowsRenamedWorkspaceAlias(t *testing.T) {
	env := testenv.New(t)
	dir, pid := realdaemon.InitLocalBoundWorkspace(t, env, "old-project")
	issue, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: pid, Title: "Child task", Author: "user-a",
	})
	require.NoError(t, err)
	parent := realdaemon.CreateIssue(t, env, pid, "Parent task")
	_, err = env.DB.RenameProject(t.Context(), pid, "current-project")
	require.NoError(t, err)
	realdaemon.RunCLI(t, env, dir, "edit", issue.UID, "--parent", parent)
	updated := realdaemon.FetchIssueViaHTTP(t, env, pid, issue.ShortID)
	require.Len(t, updated.Links, 1)
	assert.Equal(t, "parent", updated.Links[0].Type)
	assert.Equal(t, parent, updated.Links[0].To.ShortID)
	cfg, err := config.ReadProjectConfig(dir)
	require.NoError(t, err)
	assert.Equal(t, "current-project", cfg.Project.Name)
}

// Local repair is now after the write. A failure must not suggest that
// creation failed and encourage the caller to create a duplicate issue.
func TestInlineMutationRepairFailureReportsCommittedWrite(t *testing.T) {
	env := testenv.New(t)
	dir, pid := realdaemon.InitLocalBoundWorkspace(t, env, "example-project")
	t.Setenv("KATA_SERVER", env.URL)
	t.Chdir(dir)
	clitest.ResetFlags(t)
	a, err := cli.DialDaemon(t.Context())
	require.NoError(t, err)
	p := &cli.ProjectMutation{
		API: a, Selector: clitest.Itoa(pid), Name: "example-project",
		Repair: func(string) error { return os.ErrPermission },
	}
	apiClient, err := p.GeneratedClient()
	require.NoError(t, err)
	response, err := apiClient.CreateIssueWithResponse(t.Context(), &generated.CreateIssueRequestOptions{
		PathParams: &generated.CreateIssuePath{ProjectID: p.Selector},
		Body:       &generated.CreateIssueBody{Title: "Example task", Actor: new("tester")},
	})
	require.NoError(t, err)
	_, err = p.FinishMutation(response.HTTPResponse, response.Body, nil)
	require.Error(t, err)
	var cli *cli.Error
	require.True(t, errors.As(err, &cli), "expected explicit post-commit error, got %v", err)
	assert.Equal(t, "workspace_repair_failed", cli.Code)
	assert.Contains(t, cli.Message, "mutation succeeded")
	assert.Contains(t, cli.Message, "do not repeat")
	// Creation did actually commit; this is not only an error-message test.
	output := realdaemon.RunCLI(t, env, dir, "list", "--json")
	assert.Contains(t, output, "Example task")
}

func TestIssueRefsAfterWorkspaceRename(t *testing.T) {
	for _, selector := range []string{"bare", "flag", "qualified", "free"} {
		t.Run(selector, func(t *testing.T) {
			env := testenv.New(t)
			dir, pid := realdaemon.InitLocalBoundWorkspace(t, env, "orchard")
			create := func(id int64, uid string) db.Issue {
				t.Helper()
				issue, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: id, UID: uid, Title: "Sample report", Author: "worker"})
				require.NoError(t, err)
				return issue
			}
			original := create(pid, "01HZNQ7VFPK1XGD8R5MABCD4EX")
			_, err := env.DB.RenameProject(t.Context(), pid, "garden")
			require.NoError(t, err)
			if selector == "free" {
				require.Contains(t, realdaemon.RunCLI(t, env, dir, "show", original.ShortID, "--json"), original.UID)
				return
			}
			reused, err := env.DB.CreateProject(t.Context(), "orchard")
			require.NoError(t, err)
			replacement := create(reused.ID, "01HZNQ7VFPK1XGD8R5MABXD4EX")
			require.Equal(t, original.ShortID, replacement.ShortID)
			require.Equal(t, original.Revision, replacement.Revision)
			args := []string{"close", original.ShortID, "--done", "--message", "Checked both sample reports and verified each of the synthetic rows.", "--test", "true", "--agent"}
			switch selector {
			case "flag":
				args = append(args, "--project", "orchard")
			case "qualified":
				args[1] = "orchard#" + original.ShortID
			}
			realdaemon.RunCLI(t, env, dir, args...)
			closedUID := replacement.UID
			if selector == "bare" {
				closedUID = original.UID
			}
			for _, issue := range []db.Issue{original, replacement} {
				got, err := env.DB.IssueByID(t.Context(), issue.ID)
				require.NoError(t, err)
				assert.Equal(t, issue.UID, got.UID)
				assert.Equal(t, got.UID == closedUID, got.Status == "closed", issue.UID)
			}
		})
	}
}

func TestUIBareRefUsesTheAliasWithoutABinding(t *testing.T) {
	for _, route := range []string{"remote", "gateway"} {
		t.Run(route, func(t *testing.T) {
			env, dir := offerEnv(t)
			prepared := client.PreparedWebUI{BaseURL: env.URL, Client: env.HTTP, ConfiguredRemote: route == "remote"}
			cli.Flags.Workspace = dir
			cmd := &cobra.Command{Use: "ui"}
			cmd.SetContext(t.Context())

			_, err := resolveUIIssuePath(cmd, prepared, "abc4")
			assert.Contains(t, clitest.RequireCLIError(t, err, cli.ExitValidation).Message, "no project bound to this workspace")

			_, issue := registeredCheckout(t, env, dir)
			path, err := resolveUIIssuePath(cmd, prepared, issue.ShortID)
			require.NoError(t, err)
			assert.Contains(t, path, issue.UID)

			// Without a repository there is nothing to ask the daemon.
			cli.Flags.Workspace = t.TempDir()
			prepared.BaseURL = "http://127.0.0.1:1"
			_, err = resolveUIIssuePath(cmd, prepared, issue.ShortID)
			assert.Contains(t, clitest.RequireCLIError(t, err, cli.ExitValidation).Message, "no project bound to this workspace")
		})
	}
}

func TestBareWorkspaceRefLookup(t *testing.T) {
	for _, operation := range []string{"ui", "local-ui"} {
		t.Run(operation, func(t *testing.T) {
			env := testenv.New(t)
			dir, pid := realdaemon.InitLocalBoundWorkspace(t, env, "old-project")
			clitest.ResetFlags(t)
			cli.Flags.Workspace = dir
			cmd := &cobra.Command{Use: "unbind"}
			cmd.SetContext(t.Context())
			issue, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: pid, Title: "Original", Author: "user-a"})
			require.NoError(t, err)
			_, err = env.DB.RenameProject(t.Context(), pid, "current-project")
			require.NoError(t, err)
			_, err = env.DB.CreateProject(t.Context(), "old-project")
			require.NoError(t, err)
			path, err := resolveUIIssuePath(cmd, client.PreparedWebUI{BaseURL: env.URL, Client: env.HTTP, ConfiguredRemote: operation == "ui"}, issue.ShortID)
			require.NoError(t, err)
			assert.Contains(t, path, issue.UID)
		})
	}
}
