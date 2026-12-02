package mcpserver

import (
	"regexp"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/storageadmin"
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
