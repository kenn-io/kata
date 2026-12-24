package issuecmd

import (
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/db"
)

// fakeMutation is the response to a write that changed the issue.
func fakeMutation(issue api.IssueOut) api.MutationResponse {
	var out api.MutationResponse
	out.Body.Issue = issue.Issue
	out.Body.Event = &db.Event{ProjectID: fakeProjectID, ProjectName: fakeProjectName}
	out.Body.Changed = true
	return out
}

// respondNoCloseEvidence answers the history that show reads for a closed issue.
func respondNoCloseEvidence(d *clitest.FakeDaemon) {
	d.Handle("GET "+fakeProjectPath+"/events", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Kata-Events-Issue-UID", r.URL.Query().Get("issue"))
		clitest.WriteJSON(w, http.StatusOK, api.PollEventsBody{Events: []api.EventEnvelope{}})
	})
}

// writeError sends an API error, for use in a FakeDaemon handler.
func writeError(w http.ResponseWriter, status int, code, message string) {
	clitest.WriteJSON(w, status, fakeError(status, code, message))
}

// printedCommand returns the form of a suggested command that kata prints on
// this platform.
func printedCommand(posix, powerShell string) string {
	if runtime.GOOS == "windows" {
		return powerShell
	}
	return posix
}

// writeGitDir makes dir a git repository without starting git.
func writeGitDir(t *testing.T, dir string) {
	t.Helper()
	gitDir := filepath.Join(dir, ".git")
	require.NoError(t, os.Mkdir(gitDir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(gitDir, "HEAD"), []byte("ref: refs/heads/main\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(gitDir, "config"), []byte("[core]\n\tbare = false\n"), 0o600))
}
