package endtoend

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/db"
)

func TestMoveBatchMovesOnlyListedIssues(t *testing.T) {
	for _, bound := range []bool{false, true} {
		t.Run(strconv.FormatBool(bound), func(t *testing.T) {
			env, dir, source, target, first := setupMoveCLIProjects(t)
			child, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: source.ID, Title: "child", Author: "tester", Links: []db.InitialLink{{Type: "parent", ToNumber: first.ID}}})
			require.NoError(t, err)
			second, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: source.ID, Title: "second", Author: "tester"})
			require.NoError(t, err)
			args := []string{"--workspace", dir}
			firstRef := first.UID
			if bound {
				dir = t.TempDir()
				args[1] = dir
				require.NoError(t, os.WriteFile(filepath.Join(dir, ".kata.toml"), []byte("version = 1\n[project]\nname = \"source-project\"\n"), 0600))
				_, err = env.DB.AttachAlias(t.Context(), source.ID, "local://"+dir, "local")
				require.NoError(t, err)
				firstRef = first.ShortID
			} else {
				args = append(args, "--project", source.Name)
			}
			args = append(args, "move", firstRef, second.ShortID, target.Name, "--json")
			out, stderr, err := clitest.ExecuteRootCapture(t, clitest.ContextWithBaseURL(t.Context(), env.URL), args...)
			require.NoError(t, err, "stdout: %s\nstderr: %s", out, stderr)
			require.Contains(t, out, `"moved":2`)
			for _, issue := range []db.Issue{first, second} {
				stored, err := env.DB.IssueByID(t.Context(), issue.ID)
				require.NoError(t, err)
				require.Equal(t, target.ID, stored.ProjectID)
			}
			stored, err := env.DB.IssueByID(t.Context(), child.ID)
			require.NoError(t, err)
			require.Equal(t, source.ID, stored.ProjectID)
		})
	}
}
