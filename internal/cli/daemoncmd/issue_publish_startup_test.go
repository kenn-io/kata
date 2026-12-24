package daemoncmd

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

func TestIssuePublishDaemonStartupAllProviders(t *testing.T) {
	upstream := testenv.InstallPublicationUpstream(t)
	_, record := readRuntimeRecordFromStartedDaemon(t, "127.0.0.1:0")
	env := &testenv.Env{URL: "http://" + record.Address}
	store := clitest.OpenKataTestDB(t, os.Getenv("KATA_DB"))
	defer func() { _ = store.Close() }()
	dir := clitest.InitBoundWorkspace(t, env.URL, "https://daemon.example/spoke-project.git")
	p, err := store.ProjectByName(t.Context(), "spoke-project")
	require.NoError(t, err)
	for _, provider := range []string{"github", "notion", "linear", "plane", "ticktick", "todoist", "twenty"} {
		t.Run(provider, func(t *testing.T) {
			// Each provider has its own project because a project binds one source.
			project := p
			if provider != "github" {
				var e error
				project, e = store.CreateProject(t.Context(), "example-"+provider)
				require.NoError(t, e)
			}
			i, _, err := store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "Native issue", Author: "worker"})
			require.NoError(t, err)
			_, err = store.UpsertIssueSyncBinding(t.Context(), upstream.Binding(t, project.ID, provider))
			require.NoError(t, err)
			out := clitest.RunCLI(t, env, dir, "sync", provider, "publish", project.Name+"#"+i.ShortID, "--json")
			require.Contains(t, out, "created")
			require.Equal(t, 1, upstream.Creates(provider))
			var result struct {
				ExternalID string `json:"external_id"`
			}
			require.NoError(t, json.Unmarshal([]byte(out), &result))
			require.NotEmpty(t, result.ExternalID)
		})
	}
}
