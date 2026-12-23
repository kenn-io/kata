package issuecmd

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

// runCloseVerification runs a command against a real daemon.
func runCloseVerification(t *testing.T, base string, args ...string) (string, error) {
	t.Helper()
	clitest.ResetFlags(t)
	cmd := clitest.NewRootCmd()
	var b bytes.Buffer
	cmd.SetOut(&b)
	cmd.SetErr(&b)
	cmd.SetContext(clitest.ContextWithBaseURL(t.Context(), base))
	cmd.SetArgs(append([]string{"--project", "spoke-project"}, args...))
	err := cmd.Execute()
	return b.String(), err
}

func TestCloseConfirmedAndFileEvidenceCLI(t *testing.T) {
	root := t.TempDir()
	filePath := filepath.Join(root, "artifact.txt")
	require.NoError(t, os.WriteFile(filePath, []byte("verified output"), 0o600))

	env := testenv.New(t, func(cfg *httpd.Config) {
		cfg.FileEvidence = config.FileEvidenceConfig{
			Sources: map[string]config.FileEvidenceSource{
				"docs": {Root: root, SHA256: true},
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
	out, err := runCloseVerification(t, env.URL, "--as", "alice", "comment", issue.ShortID, "-m", "Implemented and verified locally.", "--json")
	require.NoError(t, err, out)
	var claimResp struct {
		Comment struct {
			UID string `json:"uid"`
		} `json:"comment"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &claimResp))
	require.GreaterOrEqual(t, len(claimResp.Comment.UID), 6)
	claimHandle := "c:" + strings.ToLower(claimResp.Comment.UID[len(claimResp.Comment.UID)-6:])

	out, err = runCloseVerification(t, env.URL, "--as", "bob", "comment", issue.ShortID, "--confirm", claimHandle, "-m", "Independently verified the implementation and confirmed the expected behavior.", "--json")
	require.NoError(t, err, out)

	// Close citing both confirmed claim and file evidence.
	out, err = runCloseVerification(t, env.URL, "--as", "alice", "close", issue.ShortID,
		"--done", "--confirmed", claimHandle,
		"--evidence", "file:docs:artifact.txt",
		"-m", "Completed work with independent confirmation and verifiable file artifact.",
		"--json")
	require.NoError(t, err, out)

	// Show displays both verification summary and file evidence in human/agent modes.
	for _, mode := range []string{"--agent", "--quiet"} {
		out, err = runCloseVerification(t, env.URL, "show", issue.ShortID, mode)
		require.NoError(t, err, out)
		assert.Contains(t, out, "Verification:")
		assert.Contains(t, out, "recorded at close: confirmed "+claimHandle)
		assert.Contains(t, out, "file[0] docs:artifact.txt sha256:")
	}

	// kata evidence reports unchanged, then changed after file mutation.
	out, err = runCloseVerification(t, env.URL, "evidence", issue.ShortID)
	require.NoError(t, err, out)
	assert.Contains(t, out, "unchanged docs:artifact.txt")

	// Equal-length edit verifies SHA-256 digest detection rather than size alone.
	require.NoError(t, os.WriteFile(filePath, []byte("mutated! output"), 0o600))
	out, err = runCloseVerification(t, env.URL, "evidence", issue.ShortID, "--json")
	require.NoError(t, err, out)
	var evResp struct {
		Status string `json:"status"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &evResp))
	assert.Equal(t, "changed", evResp.Status)
}

func TestCloseSendsFileAndVerdictEvidence(t *testing.T) {
	file := func(path string) api.Evidence {
		return api.Evidence{Type: api.EvidenceFile, File: &db.FileEvidenceRef{Source: "docs", Path: path}}
	}
	for _, tc := range []struct {
		name string
		args []string
		want []api.Evidence
	}{
		{"files with a comma", []string{"--done", "--file", "docs:restore, verify.md", "--file", "docs:index.md"}, []api.Evidence{file("restore, verify.md"), file("index.md")}},
		{"confirmed", []string{"--done", "--confirmed", "c:abc123"}, []api.Evidence{{Type: api.EvidenceConfirmed, Comment: "c:abc123"}}},
		{"refuted", []string{"--wontfix", "--refuted", "c:abc123"}, []api.Evidence{{Type: api.EvidenceRefuted, Comment: "c:abc123"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newBoundFakeDaemon(t)
			d.Respond("POST "+closePath, fakeClosed(t))
			d.Output(append([]string{"close", "abc4", "-m", attachmentCloseMessage}, tc.args...)...)
			assert.Equal(t, tc.want, sentClose(t, d).Evidence)
		})
	}
}

func TestCloseRejectsBadFileEvidenceBeforeAnyRequest(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"--file", "docs:../outside.md"}, "canonical portable relative path"},
		{[]string{"--file", "docs:index.md", "--evidence", "file:docs:index.md"}, "duplicate evidence"},
	} {
		_, _, err := clitest.NewFakeDaemon(t).Run(append([]string{"close", "abc4", "--done", "-m", attachmentCloseMessage}, tc.args...)...)
		require.ErrorContains(t, err, tc.want)
	}
}

func TestCloseAgentEvidenceSummaries(t *testing.T) {
	d := newBoundFakeDaemon(t)
	d.Respond("POST "+closePath, fakeClosed(t,
		api.Evidence{Type: api.EvidenceConfirmed, Comment: fakeCommentUID},
		api.Evidence{Type: api.EvidenceRefuted, Comment: fakeCommentUID},
		api.Evidence{Type: api.EvidenceTest, Command: "true"},
		api.Evidence{Type: api.EvidenceFile, File: &db.FileEvidenceRef{Source: "logs", Path: "gauge.txt", SHA256: strings.Repeat("a", 64)}},
	))
	assert.Equal(t, []string{
		"Evidence: confirmed:" + fakeCommentUID, "Evidence: refuted:" + fakeCommentUID, "Evidence: test:true", "Evidence: file:logs:gauge.txt",
	}, closeEvidenceLines(d.Output("--agent", "close", "abc4", "--done", "-m", attachmentCloseMessage, "--test", "true")))
}

func TestAgentEvidenceSummariesUseVisibleEventOnly(t *testing.T) {
	var m cli.AgentIssueMutation
	require.Empty(t, cli.AgentEvidenceSummaries(m))
	m.Event = &struct {
		Payload string `json:"payload"`
	}{Payload: `{"evidence":[{"type":"confirmed"},{"type":"refuted","comment":""},{"type":"file"},{"type":"file","file":{"source":"logs"}},{"type":"test","command":"true"}]}`}
	require.Equal(t, []string{"test:true"}, cli.AgentEvidenceSummaries(m))
}

func TestCloseAgentEvidenceWithIssueScopedToken(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "gauge.txt"), []byte("synthetic log"), 0o600))
	env := testenv.New(t, testenv.WithAuthToken("bootstrap-token"), testenv.WithRequireTokenIdentity(), func(cfg *httpd.Config) {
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
	out, err := runCloseVerification(t, env.URL, "close", issue.ShortID, "--done", "--confirmed", claim.UID, "--file", "logs:gauge.txt", "--test", "true", "--agent", "--message", "Compared all gauge readings against the synthetic daily log.")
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
