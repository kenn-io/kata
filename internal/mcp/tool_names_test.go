package mcpserver

import (
	"regexp"
	"testing"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/storageadmin"
	"go.kenn.io/kata/internal/testenv"
	kataclient "go.kenn.io/kata/pkg/client"
)

func TestPublicToolNames(t *testing.T) {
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
	output := searchToolSession(t, session, "kata_search", 1)
	require.Equal(t, "kata_search", output.Results[0].Name)
	require.Equal(t, "kata_load_issue_discovery", output.Results[0].Loader)
}

func TestPublicDataCall(t *testing.T) {
	env := testenv.New(t)
	_, err := env.DB.CreateProject(t.Context(), "spoke-project")
	require.NoError(t, err)
	client, err := kataclient.NewWithHTTPClient(env.URL, env.HTTP)
	require.NoError(t, err)
	session := connectRawTestServerWithOptions(t, Options{Client: client, Scope: NewAllScope(), Actor: "agent", Version: "test"})
	loader, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "kata_load_issue_discovery", Arguments: map[string]any{}})
	require.NoError(t, err)
	require.False(t, loader.IsError)
	result, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "kata_search", Arguments: map[string]any{"query": "example", "project": "spoke-project"}})
	require.NoError(t, err)
	require.False(t, result.IsError)
	require.NotNil(t, result.StructuredContent)
}
