package daemon_test

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/embedding"
	mcpserver "go.kenn.io/kata/internal/mcp"
	"go.kenn.io/kata/internal/testenv"
	"go.kenn.io/kata/internal/vector"
	kataclient "go.kenn.io/kata/pkg/client"
)

func connectSearchMCP(t *testing.T, cfg httpd.Config) *sdkmcp.ClientSession {
	t.Helper()
	server := daemontest.StartTestServer(t, cfg)
	client, err := kataclient.NewWithHTTPClient(server.URL, server.Client())
	require.NoError(t, err)
	mcp, err := mcpserver.New(mcpserver.Options{Client: client, Actor: "tester", Version: "test", Scope: mcpserver.NewAllScope(), StartupSections: []string{"issue_discovery"}})
	require.NoError(t, err)
	serverTransport, clientTransport := sdkmcp.NewInMemoryTransports()
	serverSession, err := mcp.Connect(t.Context(), serverTransport, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = serverSession.Close() })
	session, err := sdkmcp.NewClient(&sdkmcp.Implementation{Name: "test", Version: "1"}, nil).Connect(t.Context(), clientTransport, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = session.Close() })
	return session
}

func TestDirectSpokeSearchUnpulledReferenceCannotResolveCollision(t *testing.T) {
	ctx := t.Context()
	hub, _, project, issue, _ := daemontest.NewFederationSearchHub(t)
	spoke := testenv.New(t)
	replica, err := spoke.DB.CreateProjectWithUID(ctx, project.Name, project.UID)
	require.NoError(t, err)
	local, _, err := spoke.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: replica.ID, UID: "1" + issue.UID[1:], Title: "unrelated local issue", Author: "tester"})
	require.NoError(t, err)
	require.Equal(t, issue.ShortID, local.ShortID)
	_, err = spoke.DB.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: replica.ID, Role: db.FederationRoleSpoke, HubURL: hub.URL, HubProjectID: project.ID, HubProjectUID: project.UID, Actor: "tester", Enabled: true})
	require.NoError(t, err)
	grant := daemontest.CreateClaimEnrollment(t, hub, project.ID, spoke.DB.InstanceUID(), "pull")
	require.NoError(t, config.WriteFederationCredential(replica.UID, config.FederationCredential{HubURL: hub.URL, HubProjectID: project.ID, Token: grant.Token}))
	resp, raw := daemontest.EnvGetRaw(t, spoke, fmt.Sprintf("/api/v1/projects/%d/search?q=concept&mode=semantic", replica.ID))
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	var result struct {
		Results []struct {
			Issue db.Issue `json:"issue"`
		} `json:"results"`
	}
	require.NoError(t, json.Unmarshal(raw, &result))
	require.Len(t, result.Results, 1)
	require.Zero(t, result.Results[0].Issue.ID)
	require.Equal(t, issue.UID, result.Results[0].Issue.ShortID)
	session := connectSearchMCP(t, httpd.Config{DB: spoke.DB})
	shown, err := session.CallTool(ctx, &sdkmcp.CallToolParams{Name: "kata_show", Arguments: map[string]any{"ref": replica.Name + "#" + result.Results[0].Issue.ShortID}})
	require.NoError(t, err)
	require.True(t, shown.IsError, "%+v", shown.Content)
}

func TestDirectSpokeSearchMCPMissingEmbeddings(t *testing.T) {
	ctx := t.Context()
	spoke, _, _, unpulled := daemontest.NewDirectSpokeSearchFixture(t)
	_, err := spoke.DB.CreateProject(ctx, "local-only")
	require.NoError(t, err)
	session := connectSearchMCP(t, httpd.Config{DB: spoke.DB})
	result, err := session.CallTool(ctx, &sdkmcp.CallToolParams{Name: "kata_search", Arguments: map[string]any{"query": "concept", "mode": "semantic"}})
	require.NoError(t, err)
	require.False(t, result.IsError, "%+v", result.Content)
	output := result.StructuredContent.(map[string]any)
	require.Equal(t, true, output["degraded"])
	require.Contains(t, output["degraded_reason"], `local-only: mode "semantic" is unavailable: embeddings are not configured`)
	hits := output["results"].([]any)
	require.Len(t, hits, 2)
	foundRemote := false
	for _, hit := range hits {
		resultIssue := hit.(map[string]any)["issue"].(map[string]any)
		if resultIssue["uid"] == unpulled.UID {
			foundRemote = true
			require.Equal(t, "https://tasks.example/kata?issue="+unpulled.UID+"#direct=1", resultIssue["web_url"])
		}
	}
	require.True(t, foundRemote)
}

func TestDirectSpokeSearchMCPLocalAndHubSemantic(t *testing.T) {
	ctx := t.Context()
	spoke, _, issue, unpulled := daemontest.NewDirectSpokeSearchFixture(t)
	localProject, err := spoke.DB.CreateProject(ctx, "local-only")
	require.NoError(t, err)
	localIssue, _, err := spoke.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: localProject.ID, Title: "local concept", Author: "tester"})
	require.NoError(t, err)
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var input struct {
			Input []string `json:"input"`
		}
		require.NoError(t, json.UnmarshalRead(r.Body, &input))
		require.Equal(t, []string{"concept"}, input.Input)
		require.NoError(t, json.MarshalWrite(w, map[string]any{"data": []any{map[string]any{"embedding": []float32{1, 0}}}}))
	}))
	t.Cleanup(provider.Close)
	localEmbedder, err := embedding.New(embedding.Config{BaseURL: provider.URL, Model: "example", Dims: 2})
	require.NoError(t, err)
	localIndex, err := vector.Open(ctx, filepath.Join(t.TempDir(), "local-vectors.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, localIndex.Close()) })
	_, err = localIndex.RefreshMirror(ctx, spoke.DB, nil)
	require.NoError(t, err)
	localKey := localEmbedder.Generation().Fingerprint()
	require.NoError(t, localIndex.EnsureBuilding(ctx, localKey, localEmbedder.Generation()))
	var inputs []string
	_, err = localIndex.Fill(ctx, localKey, func(_ context.Context, texts []string) ([][]float32, error) {
		inputs = append(inputs, texts...)
		vectors := make([][]float32, len(texts))
		for i := range vectors {
			vectors[i] = []float32{1, 0}
		}
		return vectors, nil
	}, 64, nil, nil)
	require.NoError(t, err)
	require.Len(t, inputs, 1)
	require.Contains(t, inputs[0], "local concept")
	require.NoError(t, localIndex.CutOver(ctx, localKey))
	configuredSession := connectSearchMCP(t, httpd.Config{DB: spoke.DB, Embedder: localEmbedder, VectorIndex: localIndex})
	result, err := configuredSession.CallTool(ctx, &sdkmcp.CallToolParams{Name: "kata_search", Arguments: map[string]any{"query": "concept", "mode": "semantic"}})
	require.NoError(t, err)
	require.False(t, result.IsError, "%+v", result.Content)
	hits := result.StructuredContent.(map[string]any)["results"].([]any)
	require.Len(t, hits, 3)
	foundUIDs := make(map[string]bool)
	for _, hit := range hits {
		foundUIDs[hit.(map[string]any)["issue"].(map[string]any)["uid"].(string)] = true
	}
	require.True(t, foundUIDs[issue.UID])
	require.True(t, foundUIDs[unpulled.UID])
	require.True(t, foundUIDs[localIssue.UID])
}
