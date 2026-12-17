package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/commentref"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

func TestRemoteFileEvidenceCLIBudget(t *testing.T) {
	t.Setenv("KATA_HTTP_TIMEOUT", "")
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "report.txt"), []byte("fixture"), 0o600))
	env := testenv.New(t, func(cfg *daemon.ServerConfig) {
		cfg.FileEvidence.Sources = map[string]config.FileEvidenceSource{"reports": {Root: root}}
	})
	project, err := env.DB.CreateProject(t.Context(), "spoke-project")
	require.NoError(t, err)
	issue, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "Report", Author: "alice"})
	require.NoError(t, err)

	previous := http.DefaultTransport
	seen := map[string]bool{}
	budget := 30 * time.Second
	http.DefaultTransport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		for _, path := range []string{"/actions/close", "/file-evidence"} {
			if strings.HasSuffix(r.URL.Path, path) {
				seen[path] = true
				deadline, limited := r.Context().Deadline()
				if remaining := time.Until(deadline); !limited || remaining < budget-2*time.Second || remaining > budget {
					return nil, fmt.Errorf("missing or short client budget for %s", path)
				}
			}
		}
		return previous.RoundTrip(r)
	})
	t.Cleanup(func() { http.DefaultTransport = previous })
	out, err := executeCloseAttachmentCLI(t, env.URL, "close", issue.ShortID, "--done", "--file", "reports:report.txt", "--sha256", "-m", "Verified the report against the completed task.")
	require.NoError(t, err, out)
	out, err = executeCloseAttachmentCLI(t, env.URL, "evidence", issue.ShortID)
	require.NoError(t, err, out)
	require.True(t, seen["/actions/close"])
	require.True(t, seen["/file-evidence"])
	t.Setenv("KATA_HTTP_TIMEOUT", "40s")
	budget = 40 * time.Second
	seen = map[string]bool{}
	issue, _, err = env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "Second report", Author: "alice"})
	require.NoError(t, err)
	out, err = executeCloseAttachmentCLI(t, env.URL, "close", issue.ShortID, "--done", "--file", "reports:report.txt", "--sha256", "-m", "Verified the second report against the completed task.")
	require.NoError(t, err, out)
	out, err = executeCloseAttachmentCLI(t, env.URL, "evidence", issue.ShortID)
	require.NoError(t, err, out)
	require.True(t, seen["/actions/close"])
	require.True(t, seen["/file-evidence"])
}

func TestCloseConfirmedAndFileEvidenceCLI(t *testing.T) {
	root := t.TempDir()
	filePath := filepath.Join(root, "artifact.txt")
	require.NoError(t, os.WriteFile(filePath, []byte("verified output"), 0o600))

	env := testenv.New(t, func(cfg *daemon.ServerConfig) {
		cfg.FileEvidence = config.FileEvidenceConfig{
			Sources: map[string]config.FileEvidenceSource{
				"docs": {Root: root},
			},
		}
	})
	project, err := env.DB.CreateProject(t.Context(), "spoke-project")
	require.NoError(t, err)
	issue, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: project.ID, Title: "CLI close verification", Author: "alice",
	})
	require.NoError(t, err)

	// Post claim as alice and confirm as bob.
	out, err := executeCloseAttachmentCLI(t, env.URL, "--as", "alice", "comment", issue.ShortID, "-m", "Implemented and verified locally.", "--json")
	require.NoError(t, err, out)
	var claimResp struct {
		Comment struct {
			UID string `json:"uid"`
		} `json:"comment"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &claimResp))
	require.GreaterOrEqual(t, len(claimResp.Comment.UID), 6)
	claimHandle := "c:" + strings.ToLower(claimResp.Comment.UID[len(claimResp.Comment.UID)-6:])

	out, err = executeCloseAttachmentCLI(t, env.URL, "--as", "bob", "comment", issue.ShortID, "--confirm", claimHandle, "-m", "Independently verified the implementation and confirmed the expected behavior.", "--json")
	require.NoError(t, err, out)

	// Close citing both confirmed claim and file evidence.
	out, err = executeCloseAttachmentCLI(t, env.URL, "--as", "alice", "close", issue.ShortID,
		"--done", "--confirmed", claimHandle,
		"--evidence", "file:docs:artifact.txt", "--sha256",
		"-m", "Completed work with independent confirmation and verifiable file artifact.",
		"--json")
	require.NoError(t, err, out)

	// Show displays both verification summary and file evidence in human/agent modes.
	for _, mode := range []string{"--agent", "--quiet"} {
		out, err = executeCloseAttachmentCLI(t, env.URL, "show", issue.ShortID, mode)
		require.NoError(t, err, out)
		assert.Contains(t, out, "Verification:")
		assert.Contains(t, out, "recorded at close: confirmed "+claimHandle)
		assert.Contains(t, out, "file[0] docs:artifact.txt sha256:")
	}

	// kata evidence reports unchanged, then changed after file mutation.
	out, err = executeCloseAttachmentCLI(t, env.URL, "evidence", issue.ShortID)
	require.NoError(t, err, out)
	assert.Contains(t, out, "unchanged docs:artifact.txt")

	out, err = executeCloseAttachmentCLI(t, env.URL, "evidence", issue.ShortID, "--historical", "--content")
	require.NoError(t, err, out)
	assert.Contains(t, out, "history-unavailable")

	// Equal-length edit verifies SHA-256 digest detection rather than size alone.
	require.NoError(t, os.WriteFile(filePath, []byte("mutated! output"), 0o600))
	out, err = executeCloseAttachmentCLI(t, env.URL, "evidence", issue.ShortID, "--json")
	require.NoError(t, err, out)
	var evResp struct {
		Status string `json:"status"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &evResp))
	assert.Equal(t, "changed", evResp.Status)
}

func TestCloseFileFlag(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"restore, verify.md", "index.md"} {
		require.NoError(t, os.WriteFile(filepath.Join(root, name), []byte("runbook"), 0o600))
	}
	env := testenv.New(t, func(cfg *daemon.ServerConfig) {
		cfg.FileEvidence = config.FileEvidenceConfig{
			Sources: map[string]config.FileEvidenceSource{"docs": {Root: root}},
		}
	})
	project, err := env.DB.CreateProject(t.Context(), "spoke-project")
	require.NoError(t, err)
	issue, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: project.ID, Title: "Write restore runbook", Author: "alice",
	})
	require.NoError(t, err)
	closeArgs := []string{"close", issue.ShortID, "--done", "-m", "Documented restore steps and verified the runbook against a backup."}
	closeWith := func(flags ...string) (string, error) {
		return executeCloseAttachmentCLI(t, env.URL, append(closeArgs, flags...)...)
	}
	_, err = closeWith("--test", "true", "--sha256")
	require.ErrorContains(t, err, "--sha256 requires file evidence")
	_, err = closeWith("--file", "docs:../outside.md")
	require.ErrorContains(t, err, "canonical portable relative path")
	_, err = closeWith("--file", "docs:index.md", "--evidence", "file:docs:index.md")
	require.ErrorContains(t, err, "duplicate evidence")
	out, err := closeWith("--file", "docs:restore, verify.md", "--evidence", "file:docs:index.md", "--sha256")
	require.NoError(t, err, out)
	out, err = executeCloseAttachmentCLI(t, env.URL, "show", issue.ShortID, "--agent")
	require.NoError(t, err, out)
	assert.Contains(t, out, "file[1] docs:restore, verify.md sha256:")
	assert.Contains(t, out, "file[0] docs:index.md sha256:")
}

func TestCloseAgentEvidenceSummaries(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "gauge.txt"), []byte("synthetic log"), 0o600))
	env := testenv.New(t, func(cfg *daemon.ServerConfig) {
		cfg.FileEvidence = config.FileEvidenceConfig{Sources: map[string]config.FileEvidenceSource{"logs": {Root: root}}}
	})
	project, err := env.DB.CreateProject(t.Context(), "spoke-project")
	require.NoError(t, err)
	var commentUIDs []string
	for _, tc := range []struct {
		name, verdict string
		flags         []string
		expected      []string
	}{
		{"confirmed", "confirm", []string{"--done", "--confirmed", "$claim"}, []string{"confirmed:$claim"}},
		{"refuted", "refute", []string{"--wontfix", "--refuted", "$claim"}, []string{"refuted:$claim"}},
		{"file", "", []string{"--done", "--file", "logs:gauge.txt"}, []string{"file:logs:gauge.txt"}},
		{"mixed", "confirm", []string{"--done", "--confirmed", "$claim", "--file", "logs:gauge.txt", "--test", "true"}, []string{"confirmed:$claim", "test:true", "file:logs:gauge.txt"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			issue, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "Rain gauge mixed", Author: "alice"})
			require.NoError(t, err)
			var claim, claimUID string
			if tc.verdict != "" {
				out, err := executeCloseAttachmentCLI(t, env.URL, "--as", "alice", "comment", issue.ShortID, "-m", "The gauge readings match the log.", "--json")
				require.NoError(t, err, out)
				var response struct {
					Comment struct {
						UID string `json:"uid"`
					} `json:"comment"`
				}
				require.NoError(t, json.Unmarshal([]byte(out), &response))
				claimUID = response.Comment.UID
				commentUIDs = append(commentUIDs, claimUID)
				claim = "c:" + commentref.Handles(commentUIDs)[claimUID]
				out, err = executeCloseAttachmentCLI(t, env.URL, "--as", "bob", "comment", issue.ShortID, "--"+tc.verdict, claim, "-m", "I checked all gauge readings and compared every row.", "--json")
				require.NoError(t, err, out)
				require.NoError(t, json.Unmarshal([]byte(out), &response))
				commentUIDs = append(commentUIDs, response.Comment.UID)
				claim = "c:" + commentref.Handles(commentUIDs)[claimUID]
			}
			args := []string{"--as", "alice", "close", issue.ShortID}
			for _, flag := range tc.flags {
				args = append(args, strings.ReplaceAll(flag, "$claim", claim))
			}
			args = append(args, "--agent", "--message", "Compared the gauge readings to every entry in the synthetic daily log.")
			out, err := executeCloseAttachmentCLI(t, env.URL, args...)
			require.NoError(t, err, out)
			shown, err := executeCloseAttachmentCLI(t, env.URL, "show", issue.ShortID, "--json")
			require.NoError(t, err, shown)
			var snapshot struct {
				CloseEvidence []db.Evidence `json:"close_evidence"`
			}
			require.NoError(t, json.Unmarshal([]byte(shown), &snapshot))
			require.Len(t, snapshot.CloseEvidence, len(tc.expected))
			var wantLines []string
			for i, expected := range tc.expected {
				expected = strings.ReplaceAll(expected, "$claim", claim)
				ev := snapshot.CloseEvidence[i]
				var value string
				switch ev.Type {
				case "confirmed", "refuted":
					value = ev.Comment
				case "file":
					require.NotNil(t, ev.File)
					value = ev.File.Source + ":" + ev.File.Path
				case "test":
					value = ev.Command
				}
				assert.Equal(t, expected, ev.Type+":"+value)
				if claim != "" {
					expected = strings.ReplaceAll(expected, claim, claimUID)
				}
				wantLines = append(wantLines, "Evidence: "+expected)
			}
			assert.Equal(t, wantLines, closeEvidenceLines(out))
			assert.NotContains(t, out, root)
			assert.NotContains(t, out, "synthetic log")
		})
	}
}

func TestAgentEvidenceSummariesUseVisibleEventOnly(t *testing.T) {
	var m agentIssueMutation
	require.Empty(t, agentEvidenceSummaries(m))
	m.Event = &struct {
		Payload string `json:"payload"`
	}{Payload: `{"evidence":[{"type":"confirmed"},{"type":"refuted","comment":""},{"type":"file"},{"type":"file","file":{"source":"logs"}},{"type":"test","command":"true"}]}`}
	require.Equal(t, []string{"test:true"}, agentEvidenceSummaries(m))
}

func TestCloseAgentEvidenceWithIssueScopedToken(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "gauge.txt"), []byte("synthetic log"), 0o600))
	env := testenv.New(t, testenv.WithAuthToken("bootstrap-token"), testenv.WithRequireTokenIdentity(), func(cfg *daemon.ServerConfig) {
		cfg.FileEvidence = config.FileEvidenceConfig{Sources: map[string]config.FileEvidenceSource{"logs": {Root: root}}}
	})
	project, err := env.DB.CreateProject(t.Context(), "spoke-project")
	require.NoError(t, err)
	issue, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "Scoped gauge", Author: "alice"})
	require.NoError(t, err)
	claim, _, err := env.DB.CreateComment(t.Context(), db.CreateCommentParams{IssueID: issue.ID, Author: "alice", Body: "The gauge readings match the log."})
	require.NoError(t, err)
	_, _, err = env.DB.CreateComment(t.Context(), db.CreateCommentParams{IssueID: issue.ID, Author: "bob", Body: "Checked all gauge readings against every row.", ReplyToUID: claim.UID, ReplyKind: "confirm"})
	require.NoError(t, err)
	expiry := time.Now().UTC().Add(time.Hour)
	_, _, err = env.DB.CreateAPIToken(t.Context(), db.CreateAPITokenParams{PlaintextToken: "worker-token", Actor: "worker", AdminActor: db.BootstrapActor, Scope: &db.APITokenScope{Kind: db.APITokenScopeIssueSubtree, ProjectUID: project.UID, RootIssueUID: issue.UID}, ExpiresAt: &expiry})
	require.NoError(t, err)
	t.Setenv("KATA_AUTH_TOKEN", "worker-token")
	out, err := executeCloseAttachmentCLI(t, env.URL, "close", issue.ShortID, "--done", "--confirmed", claim.UID, "--file", "logs:gauge.txt", "--test", "true", "--agent", "--message", "Compared all gauge readings against the synthetic daily log.")
	require.NoError(t, err, out)
	require.Equal(t, []string{"Evidence: confirmed:" + claim.UID, "Evidence: test:true", "Evidence: file:logs:gauge.txt"}, closeEvidenceLines(out))
	require.NotContains(t, out, root)
	require.NotContains(t, out, "synthetic log")
}

func closeEvidenceLines(out string) []string {
	var lines []string
	for line := range strings.SplitSeq(out, "\n") {
		if strings.HasPrefix(line, "Evidence: ") {
			lines = append(lines, line)
		}
	}
	return lines
}
