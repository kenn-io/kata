package endtoend

import (
	"encoding/json/v2"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli/realdaemon"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

// wontfixMessage is the canned ≥60-char wontfix message used by the
// audit tests. Centralizing it keeps the per-test lines under 100
// chars (which the close prose alone otherwise blows past).
const wontfixMessage = "Decided not to fix; out of scope for this milestone and product direction."

// TestAuditCloses_ListsAllClosesInWindow verifies the happy path: every
// close event in the default (open) window surfaces in the JSON output
// with its reason intact.
func TestAuditCloses_ListsAllClosesInWindow(t *testing.T) {
	env, dir, pid, refOne := realdaemon.SetupWorkspaceWithIssue(t, "issue one")
	refTwo := realdaemon.CreateIssue(t, env, pid, "issue two")
	realdaemon.RunCLI(t, env, dir, "close", refOne, "--done",
		"--message", "Fixed first issue and ran the auth tests.",
		"--commit", "abc1234")
	realdaemon.RunCLI(t, env, dir, "close", refTwo, "--wontfix",
		"--message", wontfixMessage)

	out := realdaemon.RunCLI(t, env, dir, "audit", "closes", "--json")
	assert.Contains(t, out, `"issue":"`+refOne+`"`)
	assert.Contains(t, out, `"issue":"`+refTwo+`"`)
	assert.Contains(t, out, `"reason":"done"`)
	assert.Contains(t, out, `"reason":"wontfix"`)
}

func TestAuditCloses_RejectsBlankSelectors(t *testing.T) {
	env, dir, _, _ := realdaemon.SetupWorkspaceWithIssue(t, "first issue")
	for _, flag := range []string{"--issue", "--session"} {
		for _, value := range []string{"", "  "} {
			_, _, err := realdaemon.RunCLIWithErr(t, env, dir, "audit", "closes", flag, value)
			assert.ErrorContains(t, err, flag+" must not be empty")
		}
	}
}

func TestAuditCloses_BareIssueFollowsRenamedWorkspaceAlias(t *testing.T) {
	env := testenv.New(t)
	dir, pid := realdaemon.InitLocalBoundWorkspace(t, env, "old-project")
	_, err := env.DB.RenameProject(t.Context(), pid, "current-project")
	require.NoError(t, err)
	reused, err := env.DB.CreateProject(t.Context(), "old-project")
	require.NoError(t, err)
	seedClose := func(projectID int64, uid, message string) {
		t.Helper()
		issue, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{
			ProjectID: projectID, Title: "Same suffix", Author: "tester", UID: uid,
		})
		require.NoError(t, err)
		_, _, _, err = env.DB.CloseIssueWithEvents(t.Context(), issue.ID, "done", "tester", message, nil)
		require.NoError(t, err)
	}
	seedClose(pid, "01H0000000000000000001ABC4", "Original project close")
	seedClose(reused.ID, "01H0000000000000000002ABC4", "Reused name close")

	out := realdaemon.RunCLI(t, env, dir, "audit", "closes", "--issue", "abc4", "--json")
	assert.Contains(t, out, "Original project close")
	assert.NotContains(t, out, "Reused name close")
	cfg, err := config.ReadProjectConfig(dir)
	require.NoError(t, err)
	assert.Equal(t, "current-project", cfg.Project.Name)
}

func TestAuditCloses_HonorsProjectFlag(t *testing.T) {
	env, dir, _, _ := realdaemon.SetupWorkspaceWithIssue(t, "workspace issue")
	other, err := env.DB.CreateProject(t.Context(), "hub-project")
	require.NoError(t, err)
	issue, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: other.ID, Title: "other issue", Author: "tester"})
	require.NoError(t, err)
	_, _, _, err = env.DB.CloseIssueWithEvents(t.Context(), issue.ID, "done", "tester", "Other project close", nil)
	require.NoError(t, err)

	for _, selector := range [][]string{nil, {"--issue", issue.ShortID}} {
		args := append([]string{"audit", "closes", "--project", "hub-project", "--json"}, selector...)
		assert.Contains(t, realdaemon.RunCLI(t, env, dir, args...), "Other project close")
	}
}

func TestAuditCloses_TranscriptFilters(t *testing.T) {
	env, dir, pid, first := realdaemon.SetupWorkspaceWithIssue(t, "first issue")
	second := realdaemon.CreateIssue(t, env, pid, "second issue")
	const transcriptSessionOne = "00000000-0000-4000-8000-000000000001"
	const transcriptSessionTwo = "00000000-0000-4000-8000-000000000002"
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	t.Setenv("KATA_CLOSE_TRANSCRIPT_ENABLED", "true")
	t.Setenv("KATA_TRANSCRIPT_AGENT", "codex")
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte("[close.transcript]\nagentsview_url = \"https://agentsview.example\"\n"), 0600))
	closeIssue := func(ref, session string) {
		t.Helper()
		t.Setenv("KATA_TRANSCRIPT_SESSION_ID", session)
		realdaemon.RunCLI(t, env, dir, "close", ref, "--done", "--message", "Implemented the requested change and verified the result.", "--commit", "abc1234")
	}
	closeIssue(first, transcriptSessionOne)
	closeIssue(second, transcriptSessionOne)
	realdaemon.RunCLI(t, env, dir, "reopen", first)
	closeIssue(first, transcriptSessionTwo)
	realdaemon.RunCLI(t, env, dir, "delete", first, "--force", "--confirm", "DELETE kata#"+first)

	// A qualified ref selects its own project even outside a workspace.
	out := realdaemon.RunCLI(t, env, t.TempDir(), "audit", "closes", "--issue", "kata#"+first, "--json")
	var audit struct {
		Rows []struct {
			Issue      string         `json:"issue"`
			Transcript map[string]any `json:"transcript"`
			EventID    int64          `json:"event_id"`
		} `json:"rows"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &audit))
	require.Len(t, audit.Rows, 2)
	require.Equal(t, first, audit.Rows[0].Issue)
	require.Equal(t, first, audit.Rows[1].Issue)
	require.Less(t, audit.Rows[0].EventID, audit.Rows[1].EventID)
	for i, id := range []string{transcriptSessionOne, transcriptSessionTwo} {
		require.Equal(t, map[string]any{"agent": "codex", "session_id": id, "url": "https://agentsview.example/sessions/codex/" + id}, audit.Rows[i].Transcript)
	}
	agent := realdaemon.RunCLI(t, env, dir, "audit", "closes", "--session", transcriptSessionOne, "--agent")
	assert.Contains(t, agent, "OK audit count=2")
	assert.Contains(t, agent, "issue="+first)
	assert.Contains(t, agent, "issue="+second)
	assert.Contains(t, agent, "agent=codex")
	assert.Contains(t, agent, "session_id="+transcriptSessionOne)
	assert.Contains(t, agent, "https://agentsview.example/sessions/codex/"+transcriptSessionOne)
	assert.NotContains(t, agent, transcriptSessionTwo)

	human := realdaemon.RunCLI(t, env, dir, "audit", "closes", "--issue", first, "--session", transcriptSessionTwo)
	assert.Contains(t, human, "session: codex "+transcriptSessionTwo)
	assert.NotContains(t, human, transcriptSessionOne)
	out = realdaemon.RunCLI(t, env, dir, "audit", "closes", "--issue", second, "--session", transcriptSessionTwo, "--json")
	assert.Contains(t, out, `"rows":[]`)
}
