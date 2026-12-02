package mcpserver

import (
	"encoding/json"
	"regexp"
	"testing"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/storageadmin"
	"go.kenn.io/kata/internal/testenv"
	kataclient "go.kenn.io/kata/pkg/client"
)

func TestPublicToolNamesAndDottedCalls(t *testing.T) {
	admin, err := storageadmin.New(storageadmin.Config{Root: t.TempDir(), SourceDSN: "source.db"})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, admin.Close()) })
	session := connectTestServerWithOptions(t, Options{Client: inertTestClient(t), Scope: NewAllScope(), Actor: "agent", Version: "test", Events: true, EnableTokenAdmin: true, StorageAdmin: admin})
	listed, err := session.ListTools(t.Context(), nil)
	require.NoError(t, err)
	valid := regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)
	names := toolNames(listed.Tools)
	for _, name := range names {
		require.Regexp(t, valid, name)
	}
	for _, name := range []string{"kata_storage_export", "kata_token_create", "kata_team_create", "kata_event_subscriptions", "kata_cron_jobs"} {
		require.Contains(t, names, name)
	}
	for _, pair := range [][2]string{{"kata.load_issue_discovery", "kata_load_issue_discovery"}, {"kata.skills", "kata_skills"}} {
		var results [2]json.RawMessage
		for i, name := range pair {
			result, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: name, Arguments: map[string]any{}})
			require.NoError(t, err)
			require.False(t, result.IsError)
			results[i] = mustJSON(t, result.StructuredContent)
		}
		require.JSONEq(t, string(results[0]), string(results[1]))
	}
	for _, query := range []string{"kata.search", "kata_search"} {
		output := searchToolSession(t, session, query, 1)
		require.Equal(t, "kata_search", output.Results[0].Name)
		require.Equal(t, "kata_load_issue_discovery", output.Results[0].Loader)
	}
}

func TestDottedDataCallMatchesPublicName(t *testing.T) {
	env := testenv.New(t)
	_, err := env.DB.CreateProject(t.Context(), "spoke-project")
	require.NoError(t, err)
	client, err := kataclient.NewWithHTTPClient(env.URL, env.HTTP)
	require.NoError(t, err)
	session := connectTestServerWithOptions(t, Options{Client: client, Scope: NewAllScope(), Actor: "agent", Version: "test"})
	var results [2]json.RawMessage
	for i, name := range []string{"kata.search", "kata_search"} {
		result, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: name, Arguments: map[string]any{"query": "example", "project": "spoke-project"}})
		require.NoError(t, err)
		require.False(t, result.IsError)
		results[i] = mustJSON(t, result.StructuredContent)
	}
	require.JSONEq(t, string(results[0]), string(results[1]))
}
