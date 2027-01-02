package mcpserver

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
	kataclient "go.kenn.io/kata/pkg/client"
)

func TestClaimNextAtomicSelectionAndReplay(t *testing.T) {
	env := testenv.New(t)
	project, err := env.DB.CreateProject(t.Context(), "spoke-project")
	require.NoError(t, err)

	p1 := int64(1)
	p2 := int64(2)
	high, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: project.ID, Title: "High priority", Author: "setup", Priority: &p1,
	})
	require.NoError(t, err)
	_, err = env.DB.AddLabel(t.Context(), high.ID, "backend", "setup")
	require.NoError(t, err)

	low, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: project.ID, Title: "Lower priority", Author: "setup", Priority: &p2,
	})
	require.NoError(t, err)
	_, err = env.DB.AddLabel(t.Context(), low.ID, "frontend", "setup")
	require.NoError(t, err)

	connectActor := func(actor string, scope *Scope) *sdkmcp.ClientSession {
		client, clientErr := kataclient.NewWithHTTPClient(env.URL, env.HTTP)
		require.NoError(t, clientErr)
		return connectRawTestServerWithOptions(t, Options{
			Client:          client,
			Scope:           scope,
			Actor:           actor,
			Version:         "test",
			StartupSections: ServeStartupSections(),
		})
	}

	boundScope, err := NewBoundScope(ProjectIdentity{ID: project.ID, UID: project.UID, Name: project.Name})
	require.NoError(t, err)
	agentA := connectActor("agent-a", boundScope)
	agentB := connectActor("agent-b", NewAllScope())

	// First agent claims the highest-priority ready issue atomically with teammate attribution.
	first := callWorkflowTool(t, agentA, "kata_claim_next", map[string]any{
		"ttl_seconds":     3600,
		"idempotency_key": "run-a-1",
		"teammate":        "worker-a",
	})
	require.Equal(t, true, first["changed"])
	require.Equal(t, true, first["held"])
	require.Equal(t, high.UID, first["issue"].(map[string]any)["uid"])
	require.Equal(t, "agent-a", first["issue"].(map[string]any)["owner"])

	events, err := env.DB.EventsAfter(t.Context(), db.EventsAfterParams{
		IssueUID: high.UID, Types: []string{"issue.assigned"}, Limit: 10,
	})
	require.NoError(t, err)
	require.Len(t, events, 1)
	require.Contains(t, events[0].Payload, `"attributed_teammate":"worker-a"`)

	// Replaying with the same idempotency_key returns the same issue without re-claiming.
	replay := callWorkflowTool(t, agentA, "kata_claim_next", map[string]any{
		"ttl_seconds":     3600,
		"idempotency_key": "run-a-1",
	})
	require.Equal(t, false, replay["changed"])
	require.Equal(t, true, replay["held"])
	require.Equal(t, high.UID, replay["issue"].(map[string]any)["uid"])

	// Multi-project scope requires project; once supplied, agent-b claims the second issue.
	missingProject, err := agentB.CallTool(t.Context(), &sdkmcp.CallToolParams{
		Name:      "kata_claim_next",
		Arguments: map[string]any{"ttl_seconds": 3600},
	})
	require.NoError(t, err)
	require.True(t, missingProject.IsError)

	// Filtering out frontend leaves no ready unowned issue.
	empty := callWorkflowTool(t, agentB, "kata_claim_next", map[string]any{
		"project":        project.Name,
		"ttl_seconds":    3600,
		"exclude_labels": []string{"frontend"},
	})
	require.Equal(t, false, empty["changed"])
	require.Equal(t, false, empty["held"])
	require.Nil(t, empty["issue"])

	// Matching label claims the remaining issue for agent-b.
	second := callWorkflowTool(t, agentB, "kata_claim_next", map[string]any{
		"project":     project.Name,
		"ttl_seconds": 3600,
		"labels":      []string{"frontend"},
	})
	require.Equal(t, true, second["changed"])
	require.Equal(t, true, second["held"])
	require.Equal(t, low.UID, second["issue"].(map[string]any)["uid"])
	require.Equal(t, "agent-b", second["issue"].(map[string]any)["owner"])

	// Once high is closed, replaying run-a-1 reports held=false so the caller does not start work.
	_, _, _, err = env.DB.CloseIssue(t.Context(), high.ID, "done", "agent-a", "finished", nil)
	require.NoError(t, err)
	closedReplay := callWorkflowTool(t, agentA, "kata_claim_next", map[string]any{
		"ttl_seconds":     3600,
		"idempotency_key": "run-a-1",
	})
	require.Equal(t, false, closedReplay["changed"])
	require.Equal(t, false, closedReplay["held"])
	require.Equal(t, high.UID, closedReplay["issue"].(map[string]any)["uid"])
}

func TestClaimNextChecksDaemonAPIVersionAndInputBounds(t *testing.T) {
	oldDaemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v1/health" {
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "api_schema_version": "0.156.0"})
			return
		}
		t.Fatalf("unexpected request to old daemon: %s %s", r.Method, r.URL.Path)
	}))
	defer oldDaemon.Close()

	client, err := kataclient.NewWithHTTPClient(oldDaemon.URL, oldDaemon.Client())
	require.NoError(t, err)
	session := connectTestServerWithClient(t, client)

	res, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{
		Name:      "kata_claim_next",
		Arguments: map[string]any{"ttl_seconds": 300},
	})
	require.NoError(t, err)
	require.True(t, res.IsError)
	require.Contains(t, res.Content[0].(*sdkmcp.TextContent).Text, "0.157.0")

	for _, args := range []map[string]any{
		{"ttl_seconds": 30},
		{"ttl_seconds": 90000},
		{"ttl_seconds": 300, "idempotency_key": "   "},
	} {
		invalid, callErr := session.CallTool(t.Context(), &sdkmcp.CallToolParams{
			Name:      "kata_claim_next",
			Arguments: args,
		})
		require.NoError(t, callErr)
		require.True(t, invalid.IsError, "%v", args)
	}
}
