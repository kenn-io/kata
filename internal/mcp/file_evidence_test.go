package mcpserver

import (
	"encoding/base64"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
	kataclient "go.kenn.io/kata/pkg/client"
)

func TestMCPCloseVerificationAndFileEvidence(t *testing.T) {
	root := t.TempDir()
	report := filepath.Join(root, "notes.txt")
	require.NoError(t, os.WriteFile(report, []byte("original bytes"), 0o600))

	store, err := sqlitestore.Open(t.Context(), filepath.Join(t.TempDir(), "kata.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	project, err := store.CreateProject(t.Context(), "spoke-project")
	require.NoError(t, err)
	issue, _, err := store.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: project.ID, Title: "MCP file evidence", Author: "alice",
	})
	require.NoError(t, err)
	claim, _, err := store.CreateComment(t.Context(), db.CreateCommentParams{
		IssueID: issue.ID, Author: "alice", Body: "Done and ready for confirmation.",
	})
	require.NoError(t, err)
	_, _, err = store.CreateComment(t.Context(), db.CreateCommentParams{
		IssueID: issue.ID, Author: "bob", Body: "Independently verified the output bytes and confirmed the claim.", ReplyToUID: claim.UID, ReplyKind: "confirm",
	})
	require.NoError(t, err)

	srv := daemon.NewServer(daemon.ServerConfig{
		DB:        store,
		StartedAt: time.Now(),
		FileEvidence: config.FileEvidenceConfig{
			Sources: map[string]config.FileEvidenceSource{
				"docs": {Root: root},
			},
		},
	})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	client, err := kataclient.NewWithHTTPClient(ts.URL, &http.Client{Transport: fileEvidenceShortTransport{}})
	require.NoError(t, err)
	longClient, err := kataclient.NewWithHTTPClient(ts.URL, &http.Client{Transport: fileEvidenceBudgetTransport{}})
	require.NoError(t, err)
	scope, err := NewBoundScope(ProjectIdentity{ID: project.ID, UID: project.UID, Name: project.Name})
	require.NoError(t, err)
	handlers := toolHandlers{options: Options{
		Client: client, LongRunningClient: longClient, Scope: scope, Actor: "alice",
	}}

	_, closed, err := handlers.close(t.Context(), nil, CloseInput{
		Ref:     issue.ShortID,
		Reason:  "done",
		Message: "Completed task with confirmed claim and local file evidence.",
		Evidence: []Evidence{
			{Type: "confirmed", Comment: claim.UID},
			{Type: " file ", File: &db.FileEvidenceRef{Source: "docs", Path: "notes.txt", CaptureSHA256: true}},
		},
	})
	require.NoError(t, err)
	assert.True(t, closed.Changed)

	_, shown, err := handlers.show(t.Context(), nil, ShowInput{Ref: issue.ShortID})
	require.NoError(t, err)
	require.NotNil(t, shown.Verification)
	require.Len(t, shown.Verification.Evidence, 1)
	assert.Equal(t, "confirmed", shown.Verification.Evidence[0].Type)
	require.Len(t, shown.FileEvidence, 1)
	assert.NotNil(t, shown.CloseEventUID)

	_, ev, err := handlers.fileEvidence(t.Context(), nil, FileEvidenceInput{Ref: issue.ShortID, Content: true})
	require.NoError(t, err)
	assert.Equal(t, "unchanged", ev.Status)
	require.NotNil(t, ev.Content)
	decoded, err := base64.StdEncoding.DecodeString(*ev.Content)
	require.NoError(t, err)
	assert.Equal(t, "original bytes", string(decoded))

	_, history, err := handlers.fileEvidence(t.Context(), nil, FileEvidenceInput{Ref: issue.ShortID, Historical: true})
	require.NoError(t, err)
	assert.Equal(t, "history-unavailable", history.Status)

	// Equal-length edit verifies SHA-256 digest detection rather than size alone.
	require.NoError(t, os.WriteFile(report, []byte("modified bytes"), 0o600))
	_, evAfter, err := handlers.fileEvidence(t.Context(), nil, FileEvidenceInput{Ref: issue.ShortID})
	require.NoError(t, err)
	assert.Equal(t, "changed", evAfter.Status)
	assert.Nil(t, evAfter.Content)
}

type fileEvidenceShortTransport struct{}

func (fileEvidenceShortTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if strings.HasSuffix(r.URL.Path, "/actions/close") || strings.HasSuffix(r.URL.Path, "/file-evidence") {
		return nil, errors.New("short client cannot complete file operation")
	}
	return http.DefaultTransport.RoundTrip(r)
}

// The long-running client must still apply a finite file-operation deadline.
type fileEvidenceBudgetTransport struct{}

func (fileEvidenceBudgetTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if strings.HasSuffix(r.URL.Path, "/actions/close") || strings.HasSuffix(r.URL.Path, "/file-evidence") {
		deadline, ok := r.Context().Deadline()
		if !ok || time.Until(deadline) > 30*time.Second || time.Until(deadline) < 15*time.Second {
			return nil, errors.New("file operation requires a 30-second deadline")
		}
	}
	return http.DefaultTransport.RoundTrip(r)
}
