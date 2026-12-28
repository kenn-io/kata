package issueapi_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

func TestCloseEvidenceRequiresCompleteHostAccess(t *testing.T) {
	for _, reason := range []string{"duplicate", "superseded"} {
		for _, allowed := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/allowed=%t", reason, allowed), func(t *testing.T) {
				dbh := daemontest.OpenTestDB(t)
				source, err := dbh.Db.CreateProject(t.Context(), "source-project")
				require.NoError(t, err)
				target, err := dbh.Db.CreateProject(t.Context(), "target-project")
				require.NoError(t, err)
				closing, _, err := dbh.Db.CreateIssue(t.Context(), db.CreateIssueParams{
					ProjectID: source.ID, Title: "Duplicate request", Author: "agent",
				})
				require.NoError(t, err)
				peer, _, err := dbh.Db.CreateIssue(t.Context(), db.CreateIssueParams{
					ProjectID: source.ID, Title: "Evidence target", Author: "agent",
				})
				require.NoError(t, err)
				_, err = dbh.Db.MoveIssueProject(t.Context(), db.MoveIssueProjectIn{
					IssueID: peer.ID, FromProjectID: source.ID, ToProjectID: target.ID,
					IfMatchRev: peer.Revision, Actor: "agent",
				})
				require.NoError(t, err)
				access := daemontest.CloseEvidenceHostAccess{}
				if !allowed {
					access.DeniedProjectID = target.ID
				}
				server := testenv.NewServer(httpd.Config{DB: dbh.Db, StartedAt: dbh.Now, HostAccess: access})
				t.Cleanup(func() { _ = server.Close() })
				ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					ctx := httpd.WithPrincipal(r.Context(), httpd.Principal{
						Kind: httpd.PrincipalHost, Subject: "host-user", Actor: "agent",
					})
					server.Handler().ServeHTTP(w, r.WithContext(ctx))
				}))
				t.Cleanup(ts.Close)
				typ := "duplicate-of"
				if reason == "superseded" {
					typ = "superseded-by"
				}
				response := daemontest.PostWithHeader(t, ts, daemontest.IssueURLRef(source.ID, closing.ShortID, "actions/close"), nil, map[string]any{
					"actor": "agent", "reason": reason,
					"message":  "This request is covered by the existing tracked replacement issue.",
					"evidence": []map[string]any{{"type": typ, "issue_ref": peer.ShortID}},
				})
				current, err := dbh.Db.IssueByID(t.Context(), closing.ID)
				require.NoError(t, err)
				events, err := dbh.Db.EventsAfter(t.Context(), db.EventsAfterParams{
					ProjectID: source.ID, IssueUID: closing.UID, Types: []string{"issue.closed"}, Limit: 10,
				})
				require.NoError(t, err)
				if allowed {
					assert.Equal(t, http.StatusOK, response.Status, string(response.Body))
					assert.Equal(t, "closed", current.Status)
					assert.Len(t, events, 1)
				} else {
					daemontest.AssertAPIError(t, response.Status, response.Body, http.StatusNotFound, "not_found")
					assert.NotContains(t, string(response.Body), peer.UID)
					assert.NotContains(t, string(response.Body), target.UID)
					assert.Equal(t, "open", current.Status)
					assert.Empty(t, events, "denied evidence must not commit a close event")
				}
			})
		}
	}
}
