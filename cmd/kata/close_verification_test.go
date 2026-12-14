package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

func TestCloseConfirmedAndFileEvidenceCLI(t *testing.T) {
	root := t.TempDir()
	filePath := filepath.Join(root, "artifact.txt")
	require.NoError(t, os.WriteFile(filePath, []byte("verified output"), 0o600))

	env := testenv.New(t, func(cfg *daemon.ServerConfig) {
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
		"--evidence", "file:docs:artifact.txt",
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
			Sources: map[string]config.FileEvidenceSource{"docs": {Root: root, SHA256: true}},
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
	_, err = closeWith("--file", "docs:../outside.md")
	require.ErrorContains(t, err, "canonical portable relative path")
	_, err = closeWith("--file", "docs:index.md", "--evidence", "file:docs:index.md")
	require.ErrorContains(t, err, "duplicate evidence")
	out, err := closeWith("--file", "docs:restore, verify.md", "--file", "docs:index.md")
	require.NoError(t, err, out)
	out, err = executeCloseAttachmentCLI(t, env.URL, "show", issue.ShortID, "--agent")
	require.NoError(t, err, out)
	assert.Contains(t, out, "file[0] docs:restore, verify.md sha256:")
	assert.Contains(t, out, "file[1] docs:index.md sha256:")
}
