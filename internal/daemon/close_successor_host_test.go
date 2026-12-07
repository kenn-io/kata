package daemon_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/db"
)

// A host that may read the closed issue's project but not the successor's
// project still gets the issue back, without the successor.
func TestClosedIssueReadsOmitSuccessorHostDenied(t *testing.T) {
	for _, allowed := range []bool{false, true} {
		t.Run(map[bool]string{false: "denied", true: "allowed"}[allowed], func(t *testing.T) {
			dbh := openTestDB(t)
			source, err := dbh.db.CreateProject(t.Context(), "source-project")
			require.NoError(t, err)
			target, err := dbh.db.CreateProject(t.Context(), "target-project")
			require.NoError(t, err)
			closing, _, err := dbh.db.CreateIssue(t.Context(), db.CreateIssueParams{
				ProjectID: source.ID, Title: "Zebrafish ledger", Author: "agent",
			})
			require.NoError(t, err)
			peer, _, err := dbh.db.CreateIssue(t.Context(), db.CreateIssueParams{
				ProjectID: target.ID, Title: "Replacement plan", Author: "agent",
			})
			require.NoError(t, err)
			_, _, changed, err := dbh.db.CloseIssueWithEvents(t.Context(), closing.ID, "superseded", "agent",
				"Replaced by a newer plan.", []db.Evidence{{Type: "superseded-by", IssueRef: peer.UID}})
			require.NoError(t, err)
			require.True(t, changed)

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

			get := func(path string) []byte {
				t.Helper()
				req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL+path, nil)
				require.NoError(t, err)
				resp, err := ts.Client().Do(req) //nolint:gosec // G704: test request to httptest server URL
				require.NoError(t, err)
				defer func() { _ = resp.Body.Close() }()
				body, err := io.ReadAll(resp.Body)
				require.NoError(t, err)
				require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
				return body
			}
			base := issueURLRef(source.ID, closing.ShortID, "")
			var show struct {
				Issue successorProbe `json:"issue"`
			}
			require.NoError(t, json.Unmarshal([]byte(get(base)), &show))
			var list struct {
				Issues []successorProbe `json:"issues"`
			}
			require.NoError(t, json.Unmarshal(get("/api/v1/projects/"+strconv.FormatInt(source.ID, 10)+"/issues?status=closed"), &list))
			require.Len(t, list.Issues, 1)
			var search struct {
				Results []successorProbe `json:"results"`
			}
			require.NoError(t, json.Unmarshal(get("/api/v1/projects/"+strconv.FormatInt(source.ID, 10)+"/search?q=zebrafish"), &search))
			require.Len(t, search.Results, 1)

			for name, got := range map[string]*struct {
				ShortID     string `json:"short_id"`
				QualifiedID string `json:"qualified_id"`
			}{"show": show.Issue.Successor, "list": list.Issues[0].Successor, "search": search.Results[0].Successor} {
				if allowed {
					if assert.NotNil(t, got, name) {
						assert.Equal(t, "target-project#"+peer.ShortID, got.QualifiedID, name)
					}
				} else {
					assert.Nil(t, got, name)
				}
			}
		})
	}
}

// Closes written before evidence refs were normalized hold the ref as typed.
func TestClosedIssueReadResolvesLegacyShortIDEvidence(t *testing.T) {
	dbh := openTestDB(t)
	project, err := dbh.db.CreateProject(t.Context(), "legacy-project")
	require.NoError(t, err)
	closing, _, err := dbh.db.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: project.ID, Title: "Old duplicate", Author: "agent",
	})
	require.NoError(t, err)
	peer, _, err := dbh.db.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: project.ID, Title: "Canonical", Author: "agent",
	})
	require.NoError(t, err)
	_, _, changed, err := dbh.db.CloseIssueWithEvents(t.Context(), closing.ID, "duplicate", "agent",
		"Same as the canonical issue.", []db.Evidence{{Type: "duplicate-of", IssueRef: peer.ShortID}})
	require.NoError(t, err)
	require.True(t, changed)
	server := daemon.NewServer(daemon.ServerConfig{DB: dbh.db, StartedAt: dbh.now})
	t.Cleanup(func() { _ = server.Close() })
	ts := httptest.NewServer(server.Handler())
	t.Cleanup(ts.Close)

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet,
		ts.URL+issueURLRef(project.ID, closing.ShortID, ""), nil)
	require.NoError(t, err)
	resp, err := ts.Client().Do(req) //nolint:gosec // G704: test request to httptest server URL
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	var show struct {
		Issue successorProbe `json:"issue"`
	}
	require.NoError(t, json.Unmarshal(body, &show))
	require.NotNil(t, show.Issue.Successor)
	require.Equal(t, peer.ShortID, show.Issue.Successor.ShortID)
}
