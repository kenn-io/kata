package daemon_test

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

type successorProbe struct {
	ShortID   string `json:"short_id"`
	Successor *struct {
		ShortID     string `json:"short_id"`
		QualifiedID string `json:"qualified_id"`
	} `json:"successor"`
}

func TestClosedIssueReadsCarrySuccessor(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("bootstrap-token"), testenv.WithRequireTokenIdentity())
	project, err := env.DB.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	old := createScopedHTTPTestIssue(t, env, project.ID, "Zebrafish ledger", nil)
	replacement := createScopedHTTPTestIssue(t, env, project.ID, "Replacement plan", nil)
	finished := createScopedHTTPTestIssue(t, env, project.ID, "Zebrafish finished", nil)
	newScopedTokens(t, env, project, old)
	_, _, changed, err := env.DB.CloseIssueWithEvents(t.Context(), old.ID, "superseded", "tester",
		"Replaced by a newer plan.", []db.Evidence{{Type: "superseded-by", IssueRef: replacement.UID}})
	require.NoError(t, err)
	require.True(t, changed)
	_, _, changed, err = env.DB.CloseIssueWithEvents(t.Context(), finished.ID, "done", "tester",
		"All work landed.", []db.Evidence{{Type: "reviewed-paths", Paths: []string{"a.go"}}})
	require.NoError(t, err)
	require.True(t, changed)

	coordinator := map[string]string{"Authorization": "Bearer coordinator-token"}
	base := "/api/v1/projects/" + strconv.FormatInt(project.ID, 10)
	get := func(path string, headers map[string]string) []byte {
		t.Helper()
		resp, body := envDoRaw(t, env, http.MethodGet, base+path, nil, headers)
		require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
		return body
	}

	var show struct {
		Issue successorProbe `json:"issue"`
	}
	require.NoError(t, json.Unmarshal(get("/issues/"+old.ShortID, coordinator), &show))
	require.NotNil(t, show.Issue.Successor)
	require.Equal(t, replacement.ShortID, show.Issue.Successor.ShortID)
	require.Equal(t, "example-project#"+replacement.ShortID, show.Issue.Successor.QualifiedID)

	var list struct {
		Issues []struct {
			ShortID string `json:"short_id"`
			successorProbe
		} `json:"issues"`
	}
	require.NoError(t, json.Unmarshal(get("/issues?status=closed", coordinator), &list))
	successors := map[string]string{}
	for _, row := range list.Issues {
		if row.Successor != nil {
			successors[row.ShortID] = row.Successor.ShortID
		}
	}
	require.Equal(t, map[string]string{old.ShortID: replacement.ShortID}, successors)

	var search struct {
		Results []struct {
			Issue struct {
				ShortID string `json:"short_id"`
			} `json:"issue"`
			successorProbe
		} `json:"results"`
	}
	require.NoError(t, json.Unmarshal(get("/search?q="+url.QueryEscape("zebrafish"), coordinator), &search))
	successors = map[string]string{}
	for _, hit := range search.Results {
		if hit.Successor != nil {
			successors[hit.Issue.ShortID] = hit.Successor.ShortID
		}
	}
	require.Len(t, search.Results, 2)
	require.Equal(t, map[string]string{old.ShortID: replacement.ShortID}, successors,
		"a done close has no successor")

	var scoped struct {
		Issue successorProbe `json:"issue"`
	}
	require.NoError(t, json.Unmarshal(get("/issues/"+old.ShortID, map[string]string{"Authorization": "Bearer worker-token"}), &scoped))
	require.Nil(t, scoped.Issue.Successor, "an issue-scoped caller never sees successor evidence")
}
