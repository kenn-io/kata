package daemon_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

func TestRoamResearchSyncOperatorLifecycle(t *testing.T) {
	ctx := t.Context()
	d := openTestDB(t)
	p, err := d.db.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	issue, _, err := d.db.CreateIssue(ctx, db.CreateIssueParams{ProjectID: p.ID, Title: "Example", Author: "worker"})
	require.NoError(t, err)
	t.Setenv("TEST_ROAM_TOKEN", "fake-token")
	path := func(action string) string { return issueSyncEndpoint(p.ID, "roam-research", action) }
	unlink := map[string]any{"issue_ref": issue.ShortID, "actor": "operator"}
	var server *httptest.Server
	var calls, writes atomic.Int32
	var block atomic.Value
	block.Store("{{[[TODO]]}} Example")
	desktop := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		assert.Equal(t, "/api/notes", r.URL.Path)
		assert.Equal(t, "Bearer fake-token", r.Header.Get("Authorization"))
		var body struct {
			Action string
			Args   []json.RawMessage
		}
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		switch body.Action {
		case "q":
			assert.JSONEq(t, `"ab_C-12"`, string(body.Args[1]))
			_, _ = fmt.Fprintf(w, `{"success":true,"result":[[%q,10]]}`, block.Load())
		case "data.block.update":
			// The admitted remote write is still in flight. Reassignment must be refused.
			res, raw := postJSON(t, server, path("unlink"), unlink)
			assert.Equal(t, 409, res.StatusCode, string(raw))
			assert.Contains(t, string(raw), "issue_sync_already_running")
			var update struct{ Block struct{ UID, String string } }
			assert.NoError(t, json.Unmarshal(body.Args[0], &update))
			assert.Equal(t, "ab_C-12", update.Block.UID)
			writes.Add(1)
			block.Store(update.Block.String)
			_, _ = fmt.Fprint(w, `{"success":true}`)
		default:
			t.Errorf("unexpected action %q", body.Action)
		}
	}))
	t.Cleanup(desktop.Close)
	var wakes atomic.Int32
	server = startTestServer(t, daemon.ServerConfig{DB: d.db, StartedAt: d.now,
		RoamResearchSyncConfig: config.RoamResearchSyncConfig{Graph: "notes", Transport: "local", Endpoint: desktop.URL, TokenEnv: "TEST_ROAM_TOKEN"},
		RoamResearchSyncWake:   func() { wakes.Add(1) },
	})
	post := func(action string, body map[string]any, want int) []byte {
		t.Helper()
		res, raw := postJSON(t, server, path(action), body)
		require.Equal(t, want, res.StatusCode, string(raw))
		require.NotContains(t, string(raw), "fake-token")
		return raw
	}
	for _, bad := range []map[string]any{
		{"status_sync": "two-way"}, {"status_sync": "one-way"},
		{"config": map[string]any{"endpoint": "http://127.0.0.1:1"}},
		{"config": map[string]any{"transport": "mcp"}},
		{"config": map[string]any{"graph": "other"}},
		{"config": map[string]any{"token": "secret"}},
		{"config": map[string]any{"_status_sync": map[string]any{}}},
	} {
		post("enable", bad, 400)
	}
	var out issueSyncResponseBody
	decodeJSON(t, post("enable", map[string]any{}, 200), &out)
	require.Equal(t, "roam-research:notes", out.Binding.SourceKey)
	require.Equal(t, 60, out.Binding.IntervalSeconds)
	require.Equal(t, "outbound", out.Binding.Config["status_sync"])
	require.Equal(t, desktop.URL, out.Binding.Config["endpoint"])
	require.EqualValues(t, 1, wakes.Load())
	post("enable", map[string]any{"status_sync": "outbound", "config": map[string]any{"graph": "notes", "transport": "local", "endpoint": desktop.URL}}, 200)
	post("link", map[string]any{"issue_ref": issue.ShortID, "external_id": "../invalid", "actor": "operator"}, 400)
	link := map[string]any{"issue_ref": issue.ShortID, "external_id": "ab_C-12", "actor": "operator"}
	require.Contains(t, string(post("link", link, 200)), "ab_C-12")
	post("once", map[string]any{}, 200)
	require.Zero(t, calls.Load())
	_, _, _, err = d.db.CloseIssue(ctx, issue.ID, "done", "worker", "Completed task", nil)
	require.NoError(t, err)
	post("once", map[string]any{}, 200)
	require.Equal(t, "{{[[DONE]]}} Example", block.Load())
	_, _, _, err = d.db.ReopenIssue(ctx, issue.ID, "worker")
	require.NoError(t, err)
	post("once", map[string]any{}, 200)
	require.Equal(t, "{{[[TODO]]}} Example", block.Load())
	block.Store("No leading marker")
	_, _, _, err = d.db.CloseIssue(ctx, issue.ID, "done", "worker", "Completed task", nil)
	require.NoError(t, err)
	raw := post("once", map[string]any{}, 200)
	require.Contains(t, string(raw), `"pending_count":1`)
	require.Contains(t, string(raw), `"last_error"`)
	require.EqualValues(t, 2, writes.Load())
	require.Contains(t, string(post("unlink", unlink, 200)), "ab_C-12")
	post("once", map[string]any{}, 200)
	post("disable", map[string]any{}, 200)
}

func TestRoamResearchLinkRefusesBootstrapToken(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("bootstrap-token"), testenv.WithRequireTokenIdentity())
	projectID := mkProject(t, env, "github.com/example/project", "example-project")
	for _, action := range []string{"link", "unlink"} {
		body := map[string]string{"issue_ref": "abc4", "actor": "operator"}
		if action == "link" {
			body["external_id"] = "ab_C-12"
		}
		resp, raw := envDoRaw(t, env, http.MethodPost, issueSyncEndpoint(projectID, "roam-research", action), body, map[string]string{"Authorization": "Bearer bootstrap-token"})
		assertAPIError(t, resp.StatusCode, raw, http.StatusForbidden, "bootstrap_token_write_forbidden")
	}
}

func TestRoamResearchSyncWithoutPin(t *testing.T) {
	d := openTestDB(t)
	p, err := d.db.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	server := startTestServer(t, daemon.ServerConfig{DB: d.db, StartedAt: d.now})
	resp, raw := postJSON(t, server, issueSyncEndpoint(p.ID, "roam-research", "enable"), map[string]any{"config": map[string]any{"graph": "notes"}})
	assertAPIError(t, resp.StatusCode, raw, http.StatusBadRequest, "roam_research_not_configured")
	resp, raw = postJSON(t, server, issueSyncEndpoint(p.ID, "github", "link"), map[string]any{"issue_ref": "abc4", "external_id": "ab_C-12", "actor": "operator"})
	assertAPIError(t, resp.StatusCode, raw, http.StatusBadRequest, "link_unsupported")
}

func TestRoamResearchEnableValidatesPublicConfig(t *testing.T) {
	ctx := t.Context()
	d := openTestDB(t)
	p, err := d.db.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	server := startTestServer(t, daemon.ServerConfig{DB: d.db, StartedAt: d.now, RoamResearchSyncConfig: config.RoamResearchSyncConfig{Graph: "notes", Transport: "mcp", Endpoint: "http://127.0.0.1/mcp"}})
	path := issueSyncEndpoint(p.ID, "roam-research", "enable")
	_, raw := getStatusBody(t, server, issueSyncEndpoint(p.ID, "roam-research", "status"))
	assert.Contains(t, string(raw), `"status_sync":"outbound"`)
	resp, raw := postJSON(t, server, path, map[string]any{"config": map[string]string{"endpoint": "http://127.0.0.1:80/mcp/"}})
	assert.Equal(t, 200, resp.StatusCode, string(raw))
	resp, raw = postJSON(t, server, path, map[string]any{"config": map[string]string{"endpoint": "http://127.0.0.1:/mcp"}})
	assert.Equal(t, 400, resp.StatusCode, string(raw))
	_, err = d.db.UpsertIssueSyncBinding(ctx, db.UpsertIssueSyncBindingParams{ProjectID: p.ID, Provider: "roam-research", SourceKey: "roam-research:notes", RemoteID: "notes", DisplayName: "Notes", Config: []byte(`{"graph":"notes","transport":"mcp","endpoint":"http://127.0.0.1/mcp","status_sync":"outbound","future_setting":true}`), IntervalSeconds: 60})
	require.NoError(t, err)
	resp, raw = postJSON(t, server, path, map[string]any{})
	assert.Equal(t, 400, resp.StatusCode, string(raw))
	b, err := d.db.IssueSyncBindingByProject(ctx, p.ID)
	require.NoError(t, err)
	require.Contains(t, string(b.Config), "future_setting")
}
