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

func TestFullAccessTokenReadsCrossProjectSuccessor(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("bootstrap-token"), testenv.WithRequireTokenIdentity())
	project, err := env.DB.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	other, err := env.DB.CreateProject(t.Context(), "other-project")
	require.NoError(t, err)
	old := createScopedHTTPTestIssue(t, env, project.ID, "Zebrafish ledger", nil)
	replacement := createScopedHTTPTestIssue(t, env, other.ID, "Replacement plan", nil)
	newScopedTokens(t, env, project, old)
	_, _, changed, err := env.DB.CloseIssueWithEvents(t.Context(), old.ID, "superseded", "tester",
		"Replaced by a plan in another project.", []db.Evidence{{Type: "superseded-by", IssueRef: replacement.UID}})
	require.NoError(t, err)
	require.True(t, changed)

	coordinator := map[string]string{"Authorization": "Bearer coordinator-token"}
	base := "/api/v1/projects/" + strconv.FormatInt(project.ID, 10)
	get := func(path string) []byte {
		t.Helper()
		resp, body := envDoRaw(t, env, http.MethodGet, base+path, nil, coordinator)
		require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
		return body
	}
	want := "other-project#" + replacement.ShortID

	var show struct {
		Issue successorProbe `json:"issue"`
	}
	require.NoError(t, json.Unmarshal(get("/issues/"+old.ShortID), &show))
	require.NotNil(t, show.Issue.Successor)
	require.Equal(t, want, show.Issue.Successor.QualifiedID)

	var list struct {
		Issues []successorProbe `json:"issues"`
	}
	require.NoError(t, json.Unmarshal(get("/issues?status=closed"), &list))
	require.Len(t, list.Issues, 1)
	require.NotNil(t, list.Issues[0].Successor)
	require.Equal(t, want, list.Issues[0].Successor.QualifiedID)

	var search struct {
		Results []successorProbe `json:"results"`
	}
	require.NoError(t, json.Unmarshal(get("/search?q="+url.QueryEscape("zebrafish")), &search))
	require.Len(t, search.Results, 1)
	require.NotNil(t, search.Results[0].Successor)
	require.Equal(t, want, search.Results[0].Successor.QualifiedID)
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

func TestCloseUnblocked(t *testing.T) {
	for _, tc := range []struct {
		name string
		want bool
	}{
		{"closed replacement", false}, {"open blocker", false}, {"replacement blocks", false},
		{"direct prerequisite", true}, {"indirect prerequisite", true}, {"preview open blocker", false},
		{"closed dependent", false}, {"replacement dependent", false}, {"closed blocker", true}, {"archived blocker", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := testenv.New(t)
			ctx := t.Context()
			p, err := env.DB.CreateProject(ctx, "example-project")
			require.NoError(t, err)
			old := createScopedHTTPTestIssue(t, env, p.ID, "Compile", nil)
			next := createScopedHTTPTestIssue(t, env, p.ID, "Revise", nil)
			dep := createScopedHTTPTestIssue(t, env, p.ID, "Publish", nil)
			if tc.name == "replacement dependent" {
				dep = next
			}
			block := func(id, target int64) {
				t.Helper()
				_, err := env.DB.CreateLink(ctx, db.CreateLinkParams{FromIssueID: id, ToIssueID: target, Type: "blocks", Author: "tester"})
				require.NoError(t, err)
			}
			closeIssue := func(id int64) {
				t.Helper()
				_, _, _, err := env.DB.CloseIssueWithEvents(ctx, id, "done", "tester", "Completed work.", nil)
				require.NoError(t, err)
			}
			block(old.ID, dep.ID)
			switch tc.name {
			case "closed replacement":
				closeIssue(next.ID)
			case "closed dependent":
				closeIssue(dep.ID)
			case "direct prerequisite":
				block(dep.ID, next.ID)
			case "indirect prerequisite":
				mid := createScopedHTTPTestIssue(t, env, p.ID, "Review", nil)
				block(dep.ID, mid.ID)
				block(mid.ID, next.ID)
			case "replacement blocks":
				block(next.ID, dep.ID)
			case "preview open blocker", "open blocker", "closed blocker", "archived blocker":
				other, err := env.DB.CreateProject(ctx, "other-project")
				require.NoError(t, err)
				b := createScopedHTTPTestIssue(t, env, other.ID, "Review", nil)
				block(b.ID, dep.ID)
				if tc.name == "closed blocker" {
					closeIssue(b.ID)
				}
				if tc.name == "archived blocker" {
					_, _, err = env.DB.RemoveProject(ctx, db.RemoveProjectParams{ProjectID: other.ID, Actor: "tester", Force: true})
					require.NoError(t, err)
				}
			}
			path := "/api/v1/projects/" + strconv.FormatInt(p.ID, 10) + "/issues/" + old.ShortID + "/actions/close"
			resp, data := envDoRaw(t, env, http.MethodPost, path, map[string]any{"dry_run": tc.name == "preview open blocker", "actor": "tester", "reason": "duplicate", "message": "Track the corrected import instead.", "evidence": []map[string]string{{"type": "duplicate-of", "issue_ref": next.ShortID}}}, nil)
			require.Equal(t, http.StatusOK, resp.StatusCode, string(data))
			var result struct {
				Successor *successorProbe
				Unblocked []successorProbe
			}
			require.NoError(t, json.Unmarshal(data, &result))
			if tc.want {
				require.NotNil(t, result.Successor)
				require.Equal(t, next.ShortID, result.Successor.ShortID)
				require.Len(t, result.Unblocked, 1)
				require.Equal(t, dep.ShortID, result.Unblocked[0].ShortID)
			} else {
				require.Nil(t, result.Successor)
				require.Nil(t, result.Unblocked)
			}
		})
	}
}
