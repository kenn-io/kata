package daemon_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/fileevidence"
)

type closeEvidenceHostAccess struct {
	deniedProjectID int64
}

func (a closeEvidenceHostAccess) Authorize(_ context.Context, request daemon.HostAccessRequest) (daemon.HostAccessDecision, error) {
	if a.deniedProjectID != 0 && (request.Operation.AllProjects || slices.Contains(request.Operation.ProjectIDs, a.deniedProjectID)) {
		return daemon.HostAccessDecision{}, daemon.ErrHostAccessDenied
	}
	return daemon.HostAccessDecision{
		TransactionFence: func(context.Context, db.Transaction) error { return nil },
	}, nil
}

func TestCloseEvidenceRequiresCompleteHostAccess(t *testing.T) {
	for _, reason := range []string{"duplicate", "superseded"} {
		for _, allowed := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/allowed=%t", reason, allowed), func(t *testing.T) {
				dbh := openTestDB(t)
				source, err := dbh.db.CreateProject(t.Context(), "source-project")
				require.NoError(t, err)
				target, err := dbh.db.CreateProject(t.Context(), "target-project")
				require.NoError(t, err)
				closing, _, err := dbh.db.CreateIssue(t.Context(), db.CreateIssueParams{
					ProjectID: source.ID, Title: "Duplicate request", Author: "agent",
				})
				require.NoError(t, err)
				peer, _, err := dbh.db.CreateIssue(t.Context(), db.CreateIssueParams{
					ProjectID: source.ID, Title: "Evidence target", Author: "agent",
				})
				require.NoError(t, err)
				_, err = dbh.db.MoveIssueProject(t.Context(), db.MoveIssueProjectIn{
					IssueID: peer.ID, FromProjectID: source.ID, ToProjectID: target.ID,
					IfMatchRev: peer.Revision, Actor: "agent",
				})
				require.NoError(t, err)
				access := closeEvidenceHostAccess{}
				if !allowed {
					access.deniedProjectID = target.ID
				}
				server := daemon.NewServer(daemon.ServerConfig{DB: dbh.db, StartedAt: dbh.now, HostAccess: access})
				t.Cleanup(func() { _ = server.Close() })
				ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					ctx := daemon.WithPrincipal(r.Context(), daemon.Principal{
						Kind: daemon.PrincipalHost, Subject: "host-user", Actor: "agent",
					})
					server.Handler().ServeHTTP(w, r.WithContext(ctx))
				}))
				t.Cleanup(ts.Close)
				typ := "duplicate-of"
				if reason == "superseded" {
					typ = "superseded-by"
				}
				response := postWithHeader(t, ts, issueURLRef(source.ID, closing.ShortID, "actions/close"), nil, map[string]any{
					"actor": "agent", "reason": reason,
					"message":  "This request is covered by the existing tracked replacement issue.",
					"evidence": []map[string]any{{"type": typ, "issue_ref": peer.ShortID}},
				})
				current, err := dbh.db.IssueByID(t.Context(), closing.ID)
				require.NoError(t, err)
				events, err := dbh.db.EventsAfter(t.Context(), db.EventsAfterParams{
					ProjectID: source.ID, IssueUID: closing.UID, Types: []string{"issue.closed"}, Limit: 10,
				})
				require.NoError(t, err)
				if allowed {
					assert.Equal(t, http.StatusOK, response.status, string(response.body))
					assert.Equal(t, "closed", current.Status)
					assert.Len(t, events, 1)
				} else {
					assertAPIError(t, response.status, response.body, http.StatusNotFound, "not_found")
					assert.NotContains(t, string(response.body), peer.UID)
					assert.NotContains(t, string(response.body), target.UID)
					assert.Equal(t, "open", current.Status)
					assert.Empty(t, events, "denied evidence must not commit a close event")
				}
			})
		}
	}
}

type movedCloseHostAccess struct {
	denied *db.Project
}

func (a *movedCloseHostAccess) Authorize(_ context.Context, request daemon.HostAccessRequest) (daemon.HostAccessDecision, error) {
	if a.denied != nil && (request.Operation.AllProjects ||
		slices.Contains(request.Operation.ProjectIDs, a.denied.ID) ||
		slices.Contains(request.Operation.ProjectUIDs, a.denied.UID)) {
		return daemon.HostAccessDecision{}, daemon.ErrHostAccessDenied
	}
	return daemon.HostAccessDecision{
		TransactionFence: func(context.Context, db.Transaction) error { return nil },
	}, nil
}

// A close recorded in a project the host denies stays hidden after the issue
// moves to an allowed project; the issue itself remains readable.
func TestMovedCloseEvidenceRequiresOriginalProjectHostAccess(t *testing.T) {
	for _, denied := range []bool{false, true} {
		t.Run(fmt.Sprintf("denied=%t", denied), func(t *testing.T) {
			dbh := openTestDB(t)
			source, err := dbh.db.CreateProject(t.Context(), "source-project")
			require.NoError(t, err)
			target, err := dbh.db.CreateProject(t.Context(), "target-project")
			require.NoError(t, err)
			issue, _, err := dbh.db.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: source.ID, Title: "Moved after close", Author: "agent"})
			require.NoError(t, err)
			access := &movedCloseHostAccess{}
			root := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(root, "report.md"), []byte("source-only bytes"), 0o600))
			server := daemon.NewServer(daemon.ServerConfig{DB: dbh.db, StartedAt: dbh.now, HostAccess: access,
				FileEvidence: fileevidence.Config{Sources: map[string]fileevidence.Source{"notes": {Root: root}}}})
			t.Cleanup(func() { _ = server.Close() })
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				ctx := daemon.WithPrincipal(r.Context(), daemon.Principal{Kind: daemon.PrincipalHost, Subject: "host-user", Actor: "agent"})
				server.Handler().ServeHTTP(w, r.WithContext(ctx))
			}))
			t.Cleanup(ts.Close)
			closed := postWithHeader(t, ts, issueURLRef(source.ID, issue.ShortID, "actions/close"), nil, map[string]any{
				"actor": "agent", "reason": "done", "message": "Completed the requested change and checked it in the focused suite.",
				"evidence": []map[string]any{
					{"type": "test", "command": "go test ./source-only-check"},
					{"type": "file", "file": map[string]any{"source": "notes", "path": "report.md"}},
				},
			})
			require.Equal(t, http.StatusOK, closed.status, string(closed.body))
			live, err := dbh.db.IssueByID(t.Context(), issue.ID)
			require.NoError(t, err)
			_, err = dbh.db.MoveIssueProject(t.Context(), db.MoveIssueProjectIn{IssueID: issue.ID, FromProjectID: source.ID, ToProjectID: target.ID, IfMatchRev: live.Revision, Actor: "agent"})
			require.NoError(t, err)
			moved, err := dbh.db.IssueByID(t.Context(), issue.ID)
			require.NoError(t, err)
			if denied {
				access.denied = &source
			}

			closes, err := dbh.db.EventsAfter(t.Context(), db.EventsAfterParams{IssueUID: issue.UID, Types: []string{"issue.closed"}, Limit: 10})
			require.NoError(t, err)
			require.Len(t, closes, 1)

			resp, body := getStatusBody(t, ts, issueURLRef(target.ID, moved.ShortID, ""))
			require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
			require.Contains(t, string(body), "Moved after close", "the current issue stays readable")
			for _, selection := range []string{"", "&event_uid=" + closes[0].UID} {
				fileResp, fileBody := getStatusBody(t, ts, issueURLRef(target.ID, moved.ShortID, "file-evidence?index=0&content=true"+selection))
				if denied {
					require.Equal(t, http.StatusNotFound, fileResp.StatusCode, "selection %q: %s", selection, fileBody)
					require.NotContains(t, string(fileBody), "report.md")
					continue
				}
				require.Equal(t, http.StatusOK, fileResp.StatusCode, "selection %q: %s", selection, fileBody)
				require.Contains(t, string(fileBody), "report.md")
			}
			if denied {
				require.NotContains(t, string(body), "source-only-check", "the denied project's close evidence stays hidden")
				return
			}
			require.Contains(t, string(body), "source-only-check")
		})
	}
}
