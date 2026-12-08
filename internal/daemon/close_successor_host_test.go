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

// A host principal never gets a cross-project successor, whether or not the
// host would allow the successor's project, and the read still succeeds. A
// successor in the closed issue's own project is still returned.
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
			sibling, _, err := dbh.db.CreateIssue(t.Context(), db.CreateIssueParams{
				ProjectID: source.ID, Title: "Sibling plan", Author: "agent",
			})
			require.NoError(t, err)
			inProject, _, err := dbh.db.CreateIssue(t.Context(), db.CreateIssueParams{
				ProjectID: source.ID, Title: "Narwhal ledger", Author: "agent",
			})
			require.NoError(t, err)
			_, _, changed, err = dbh.db.CloseIssueWithEvents(t.Context(), inProject.ID, "superseded", "agent",
				"Replaced by the sibling plan.", []db.Evidence{{Type: "superseded-by", IssueRef: sibling.UID}})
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
			require.Len(t, list.Issues, 2)
			var search struct {
				Results []successorProbe `json:"results"`
			}
			require.NoError(t, json.Unmarshal(get("/api/v1/projects/"+strconv.FormatInt(source.ID, 10)+"/search?q=zebrafish"), &search))
			require.Len(t, search.Results, 1)

			assert.Nil(t, show.Issue.Successor, "show")
			assert.Nil(t, search.Results[0].Successor, "search")
			for _, row := range list.Issues {
				if row.ShortID == closing.ShortID {
					assert.Nil(t, row.Successor, "list")
				} else {
					assert.NotNil(t, row.Successor, "list same-project")
				}
			}

			var sameProject struct {
				Issue successorProbe `json:"issue"`
			}
			require.NoError(t, json.Unmarshal(get(issueURLRef(source.ID, inProject.ShortID, "")), &sameProject))
			if assert.NotNil(t, sameProject.Issue.Successor) {
				assert.Equal(t, "source-project#"+sibling.ShortID, sameProject.Issue.Successor.QualifiedID)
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

// A close recorded before the issue moved is evidence of the old project, which
// the host may deny while allowing the new one. The read succeeds without a
// successor.
func TestClosedIssueReadsOmitSuccessorWhenHostDeniesCloseProject(t *testing.T) {
	dbh := openTestDB(t)
	oldProject, err := dbh.db.CreateProject(t.Context(), "old-project")
	require.NoError(t, err)
	newProject, err := dbh.db.CreateProject(t.Context(), "new-project")
	require.NoError(t, err)
	closing, _, err := dbh.db.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: oldProject.ID, Title: "Zebrafish ledger", Author: "agent",
	})
	require.NoError(t, err)
	peer, _, err := dbh.db.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: oldProject.ID, Title: "Replacement plan", Author: "agent",
	})
	require.NoError(t, err)
	_, _, changed, err := dbh.db.CloseIssueWithEvents(t.Context(), closing.ID, "superseded", "agent",
		"Replaced by a newer plan.", []db.Evidence{{Type: "superseded-by", IssueRef: peer.UID}})
	require.NoError(t, err)
	require.True(t, changed)
	for _, id := range []int64{closing.ID, peer.ID} {
		current, err := dbh.db.IssueByID(t.Context(), id)
		require.NoError(t, err)
		_, err = dbh.db.MoveIssueProject(t.Context(), db.MoveIssueProjectIn{
			IssueID: id, FromProjectID: oldProject.ID, ToProjectID: newProject.ID,
			IfMatchRev: current.Revision, Actor: "agent", Single: true,
		})
		require.NoError(t, err)
	}

	server := daemon.NewServer(daemon.ServerConfig{DB: dbh.db, StartedAt: dbh.now,
		HostAccess: closeEvidenceHostAccess{deniedProjectID: oldProject.ID}})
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
	var show struct {
		Issue successorProbe `json:"issue"`
	}
	require.NoError(t, json.Unmarshal(get(issueURLRef(newProject.ID, closing.ShortID, "")), &show))
	assert.Equal(t, closing.ShortID, show.Issue.ShortID)
	assert.Nil(t, show.Issue.Successor, "show")
	var list struct {
		Issues []successorProbe `json:"issues"`
	}
	require.NoError(t, json.Unmarshal(get("/api/v1/projects/"+strconv.FormatInt(newProject.ID, 10)+"/issues?status=closed"), &list))
	require.Len(t, list.Issues, 1)
	assert.Nil(t, list.Issues[0].Successor, "list")
	var search struct {
		Results []successorProbe `json:"results"`
	}
	require.NoError(t, json.Unmarshal(get("/api/v1/projects/"+strconv.FormatInt(newProject.ID, 10)+"/search?q=zebrafish"), &search))
	require.Len(t, search.Results, 1)
	assert.Nil(t, search.Results[0].Successor, "search")
}
