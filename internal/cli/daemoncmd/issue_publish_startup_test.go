package daemoncmd

import (
	"net/http"
	"os"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/cli/realdaemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
	kataclient "go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"
)

func TestIssuePublishDaemonStartupAllProviders(t *testing.T) {
	upstream := testenv.InstallPublicationUpstream(t)
	_, record := readRuntimeRecordFromStartedDaemon(t, "127.0.0.1:0")
	env := &testenv.Env{URL: "http://" + record.Address}
	store := realdaemon.OpenKataTestDB(t, os.Getenv("KATA_DB"))
	t.Cleanup(func() { _ = store.Close() })
	client, err := kataclient.NewWithHTTPClient(env.URL, http.DefaultClient)
	require.NoError(t, err)
	clitest.InitBoundWorkspace(t, env.URL, "https://daemon.example/spoke-project.git")
	p, err := store.ProjectByName(t.Context(), "spoke-project")
	require.NoError(t, err)
	for _, provider := range []string{"github", "notion", "linear", "plane", "ticktick", "todoist", "twenty"} {
		t.Run(provider, func(t *testing.T) {
			t.Parallel() // Each provider spaces out its requests, for up to five seconds.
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
			response, err := client.PublishIssueWithResponse(t.Context(), &generated.PublishIssueRequestOptions{
				PathParams: &generated.PublishIssuePath{ProjectID: project.ID, Provider: provider},
				Body:       &generated.PublishIssueBody{IssueRef: i.ShortID, Actor: new("worker")},
			})
			require.NoError(t, err)
			require.Equal(t, http.StatusOK, response.StatusCode, string(response.Body))
			require.Equal(t, 1, upstream.Creates(provider))
			require.Equal(t, "created", response.JSON200.Result)
			require.NotNil(t, response.JSON200.ExternalID)
			require.NotEmpty(t, *response.JSON200.ExternalID)
		})
	}
}
