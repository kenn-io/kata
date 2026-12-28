package storetest

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
)

// beforeClose runs a step after a close request passed its checks and before the
// store commits it.
type beforeClose struct {
	db.Storage
	once sync.Once
	step func()
}

func (s *beforeClose) CloseIssueGuarded(ctx context.Context, p db.CloseIssueParams) (db.Issue, []db.Event, bool, error) {
	s.once.Do(s.step)
	return s.Storage.CloseIssueGuarded(ctx, p)
}

// Two closes that name each other can both pass the loop check while both issues
// are open. The second one to commit must be refused.
func TestOppositeClosesCannotFormLoop(t *testing.T) {
	for name, open := range importParentBackends() {
		for _, reason := range []struct{ reason, evidence string }{{"duplicate", "duplicate-of"}, {"superseded", "superseded-by"}} {
			t.Run(name+"/"+reason.reason, func(t *testing.T) {
				ctx := t.Context()
				backend := open(t)
				var issues [2]db.Issue
				for i := range issues {
					var err error
					issues[i], _, err = backend.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: backend.project, Title: fmt.Sprintf("Issue %d", i), Author: "worker"})
					require.NoError(t, err)
				}
				closeAs := func(b importParentBackend, closing, target db.Issue) (int, []byte) {
					return b.post(t, fmt.Sprintf("/api/v1/projects/%d/issues/%s/actions/close", b.project, closing.ShortID), map[string]any{
						"actor": "worker", "reason": reason.reason, "message": "Both issues describe the same work",
						"evidence": []map[string]any{{"type": reason.evidence, "issue_ref": target.ShortID}},
					})
				}
				raced := &beforeClose{Storage: backend.store, step: func() {
					status, body := closeAs(backend, issues[1], issues[0])
					require.Equal(t, http.StatusOK, status, "%s", body)
				}}
				server := daemon.NewServer(httpd.Config{DB: raced, StartedAt: time.Now().UTC()})
				t.Cleanup(func() { _ = server.Close() })
				httpServer := httptest.NewServer(server.Handler())
				t.Cleanup(httpServer.Close)

				status, body := closeAs(importParentBackend{url: httpServer.URL, client: httpServer.Client(), store: raced, project: backend.project}, issues[0], issues[1])
				require.Equal(t, http.StatusBadRequest, status, "%s", body)
				require.Contains(t, string(body), "pointing to each other in a loop")
				first, err := backend.store.IssueByID(ctx, issues[0].ID)
				require.NoError(t, err)
				require.Equal(t, "open", first.Status)
			})
		}
	}
}
