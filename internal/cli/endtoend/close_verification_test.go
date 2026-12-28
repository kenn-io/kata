package endtoend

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

	out, err = runCloseVerification(t, env.URL, "evidence", issue.ShortID, "--agent")
	require.NoError(t, err, out)
	header, details, ok := strings.Cut(out, "\n")
	require.True(t, ok)
	assert.Equal(t, "OK evidence", header)
	assert.Contains(t, details, "unchanged")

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

func scopedWorkerEnv(t *testing.T, opts ...testenv.Option) (*testenv.Env, db.Issue) {
	t.Helper()
	env := testenv.New(t, append([]testenv.Option{testenv.WithAuthToken("bootstrap-token"), testenv.WithRequireTokenIdentity()}, opts...)...)
	project, err := env.DB.CreateProject(t.Context(), "spoke-project")
	require.NoError(t, err)
	issue, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "Scoped gauge", Author: "alice"})
	require.NoError(t, err)
	expiry := time.Now().UTC().Add(time.Hour)
	_, _, err = env.DB.CreateAPIToken(t.Context(), db.CreateAPITokenParams{PlaintextToken: "worker-token", Actor: "worker", AdminActor: db.BootstrapActor, Scope: &db.APITokenScope{Kind: db.APITokenScopeIssueSubtree, ProjectUID: project.UID, RootIssueUID: issue.UID}, ExpiresAt: &expiry})
	require.NoError(t, err)
	t.Setenv("KATA_AUTH_TOKEN", "worker-token")
	return env, issue
}

func TestCloseAgentEvidenceWithIssueScopedToken(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "gauge.txt"), []byte("synthetic log"), 0o600))
	env, issue := scopedWorkerEnv(t, func(cfg *httpd.Config) {
		cfg.FileEvidence = config.FileEvidenceConfig{Sources: map[string]config.FileEvidenceSource{"logs": {Root: root}}}
	})
	claim, _, err := env.DB.CreateComment(t.Context(), db.CreateCommentParams{IssueID: issue.ID, Author: "alice", Body: "The gauge readings match the log."})
	require.NoError(t, err)
	_, _, err = env.DB.CreateComment(t.Context(), db.CreateCommentParams{IssueID: issue.ID, Author: "bob", Body: "Checked all gauge readings against every row.", ReplyToUID: claim.UID, ReplyKind: "confirm"})
	require.NoError(t, err)
	out, err := runCloseVerification(t, env.URL, "close", issue.ShortID, "--done", "--confirmed", claim.UID, "--file", "logs:gauge.txt", "--test", "true", "--agent", "--message", "Compared all gauge readings against the synthetic daily log.")
	require.NoError(t, err, out)
	require.Equal(t, []string{"Evidence: confirmed:" + claim.UID, "Evidence: test:true", "Evidence: file:logs:gauge.txt"}, clitest.CloseEvidenceLines(out))
	require.NotContains(t, out, root)
	require.NotContains(t, out, "synthetic log")
}
