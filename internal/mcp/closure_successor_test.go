package mcpserver

import (
	"encoding/json"
	"net/http"
	"testing"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
	kataclient "go.kenn.io/kata/pkg/client"
)

func TestMCPClosureSuccessors(t *testing.T) {
	env := testenv.New(t)
	ctx := t.Context()
	project, err := env.DB.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	replacement, _, err := env.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Replacement", Author: "agent"})
	require.NoError(t, err)
	client, err := kataclient.NewWithHTTPClient(env.URL, env.HTTP)
	require.NoError(t, err)
	bound, err := NewBoundScope(ProjectIdentity{ID: project.ID, UID: project.UID, Name: project.Name})
	require.NoError(t, err)
	for _, reason := range []string{"duplicate", "superseded"} {
		t.Run(reason, func(t *testing.T) {
			old, _, err := env.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Parcel " + reason, Author: "agent"})
			require.NoError(t, err)
			_, _, changed, err := env.DB.CloseIssueWithEvents(ctx, old.ID, reason, "agent", "Replaced by the newer issue.", []db.Evidence{{Type: map[string]string{"duplicate": "duplicate-of", "superseded": "superseded-by"}[reason], IssueRef: replacement.UID}})
			require.NoError(t, err)
			require.True(t, changed)
			for name, scope := range map[string]*Scope{"bound": bound, "all": NewAllScope()} {
				t.Run(name, func(t *testing.T) {
					session := connectTestServerWithOptions(t, Options{Client: client, Scope: scope, Actor: "agent", Version: "test"})
					check := func(closed bool) {
						t.Helper()
						for _, call := range []struct {
							name string
							args map[string]any
						}{
							{"kata_show", map[string]any{"ref": project.Name + "#" + old.ShortID}},
							{"kata_list", map[string]any{}},
							{"kata_search", map[string]any{"query": old.Title, "mode": "lexical"}},
						} {
							result, err := session.CallTool(ctx, &sdkmcp.CallToolParams{Name: call.name, Arguments: call.args})
							require.NoError(t, err)
							require.False(t, result.IsError, "%s", mustJSON(t, result))
							var output map[string]any
							require.NoError(t, json.Unmarshal(mustJSON(t, result.StructuredContent), &output))
							var issue map[string]any
							switch call.name {
							case "kata_show":
								issue = output["issue"].(map[string]any)
							case "kata_list":
								for _, row := range output["issues"].([]any) {
									candidate := row.(map[string]any)
									if candidate["ref"] == old.ShortID {
										issue = candidate
										break
									}
								}
							case "kata_search":
								for _, hit := range output["results"].([]any) {
									candidate := hit.(map[string]any)["issue"].(map[string]any)
									if candidate["ref"] == old.ShortID {
										issue = candidate
										break
									}
								}
							}
							require.NotNil(t, issue, call.name)
							if closed {
								require.Equal(t, reason, issue["closed_reason"], call.name)
								successor := issue["successor"].(map[string]any)
								require.Equal(t, project.Name+"#"+replacement.ShortID, successor["qualified_id"], call.name)
								require.Contains(t, string(mustJSON(t, result.Content)), replacement.ShortID)
							} else {
								require.NotContains(t, issue, "closed_reason", call.name)
								require.NotContains(t, issue, "successor", call.name)
							}
						}
					}
					check(true)
				})
			}
			_, _, changed, err = env.DB.ReopenIssue(ctx, old.ID, "agent")
			require.NoError(t, err)
			require.True(t, changed)
			session := connectTestServerWithOptions(t, Options{Client: client, Scope: bound, Actor: "agent", Version: "test"})
			for _, call := range []struct {
				name string
				args map[string]any
			}{{"kata_show", map[string]any{"ref": old.ShortID}}, {"kata_list", map[string]any{}}, {"kata_search", map[string]any{"query": old.Title, "mode": "lexical"}}} {
				result, err := session.CallTool(ctx, &sdkmcp.CallToolParams{Name: call.name, Arguments: call.args})
				require.NoError(t, err)
				require.False(t, result.IsError, "%s", mustJSON(t, result))
				// The reopened issue must have neither closure field in any returned row.
				var output map[string]any
				require.NoError(t, json.Unmarshal(mustJSON(t, result.StructuredContent), &output))
				var issue map[string]any
				switch call.name {
				case "kata_show":
					issue = output["issue"].(map[string]any)
				case "kata_list":
					for _, row := range output["issues"].([]any) {
						c := row.(map[string]any)
						if c["ref"] == old.ShortID {
							issue = c
						}
					}
				case "kata_search":
					for _, hit := range output["results"].([]any) {
						c := hit.(map[string]any)["issue"].(map[string]any)
						if c["ref"] == old.ShortID {
							issue = c
						}
					}
				}
				require.NotNil(t, issue)
				require.NotContains(t, issue, "closed_reason")
				require.NotContains(t, issue, "successor")
			}
		})
	}
}

// The daemon can withhold a successor even while returning a closed reason.
func TestMCPWithheldClosureSuccessor(t *testing.T) {
	session, _ := connectMultiProjectServer(t, func(w http.ResponseWriter, r *http.Request) bool {
		issue := globalIssueJSON(2, "01HBBBBBBBBBBBBBBBBBBBBBBB", "hub-project", "hbb1")
		issue["status"] = "closed"
		issue["closed_reason"] = "superseded"
		switch r.URL.Path {
		case "/api/v1/projects/2/issues/hbb1":
			writeJSON(w, map[string]any{"issue": issue, "labels": []any{}, "links": []any{}, "comments": []any{}})
		case "/api/v1/issues":
			writeJSON(w, map[string]any{"issues": []any{issue}, "complete": true})
		case "/api/v1/projects/2/search":
			writeJSON(w, map[string]any{"query": "parcel", "mode": "lexical", "complete": true, "results": []any{map[string]any{"issue": issue, "score": 1, "matched_in": []string{"title"}}}})
		case "/api/v1/projects/1/search":
			writeJSON(w, map[string]any{"query": "parcel", "mode": "lexical", "complete": true, "results": []any{}})
		default:
			return false
		}
		return true
	})
	for _, call := range []struct {
		name string
		args map[string]any
	}{
		{"kata_show", map[string]any{"ref": "hub-project#hbb1"}},
		{"kata_list", map[string]any{}},
		{"kata_search", map[string]any{"query": "parcel", "mode": "lexical"}},
	} {
		result, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: call.name, Arguments: call.args})
		require.NoError(t, err)
		require.False(t, result.IsError, "%s", mustJSON(t, result))
		out := result.StructuredContent.(map[string]any)
		var issue map[string]any
		switch call.name {
		case "kata_show":
			issue = out["issue"].(map[string]any)
		case "kata_list":
			issue = out["issues"].([]any)[0].(map[string]any)
		case "kata_search":
			issue = out["results"].([]any)[0].(map[string]any)["issue"].(map[string]any)
		}
		require.Equal(t, "superseded", issue["closed_reason"], call.name)
		require.NotContains(t, issue, "successor", call.name)
	}
}
