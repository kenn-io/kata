package syncapi_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/dbtest/syncfixture"
	"go.kenn.io/kata/internal/githubsync"
	"go.kenn.io/kata/internal/linearsync"
	"go.kenn.io/kata/internal/notionsync"
	"go.kenn.io/kata/internal/planesync"
	"go.kenn.io/kata/internal/tickticksync"
	"go.kenn.io/kata/internal/twentysync"
)

func TestGitHubStatusSyncEnablePreservesMode(t *testing.T) {
	h := newGitHubSyncHandlerHarness(t)
	body := map[string]any{"config": map[string]any{"owner": "example-owner", "repo": "example-repo"}, "status_sync": "two-way"}
	resp, raw := daemontest.PostJSON(t, h.server, githubSyncEndpoint(h.project.ID, "enable"), body)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	var out issueSyncResponseBody
	decodeJSON(t, raw, &out)
	require.Equal(t, "two-way", out.Binding.Config["status_sync"])
	delete(body, "status_sync")
	resp, raw = daemontest.PostJSON(t, h.server, githubSyncEndpoint(h.project.ID, "enable"), body)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	decodeJSON(t, raw, &out)
	require.Equal(t, "two-way", out.Binding.Config["status_sync"])
	body["status_sync"] = "one-way"
	resp, raw = daemontest.PostJSON(t, h.server, githubSyncEndpoint(h.project.ID, "enable"), body)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	decodeJSON(t, raw, &out)
	require.Equal(t, "one-way", out.Binding.Config["status_sync"])
}

func TestNotionStatusSyncGroupsAndOverrides(t *testing.T) {
	h := newNotionLifecycleHarness(t, nil)
	h.fetcher.source.Properties[1].Options = append(h.fetcher.source.Properties[1].Options, notionsync.Option{ID: "todo", Name: "Ready"})
	h.fetcher.source.Properties[1].Groups = []notionsync.Group{{ID: "complete", Name: "Complete", OptionIDs: []string{"done", "closed"}}, {ID: "todo-group", Name: "To-do", OptionIDs: []string{"todo"}}}
	out := h.enable(t, map[string]any{"status_sync": "two-way", "config": map[string]any{"data_source_id": notionSourceID, "closed_status": "Closed"}}, 200)
	require.Equal(t, "two-way", out.Binding.Config["status_sync"])
	require.Equal(t, "complete", out.Binding.Config["complete_group_id"])
	require.Equal(t, "closed", out.Binding.Config["closed_status_id"])
	h.fetcher.source.Properties[1].Groups[0].Name = "Renamed"
	out = h.enable(t, map[string]any{}, 200)
	require.Equal(t, "closed", out.Binding.Config["closed_status_id"])
	out = h.enable(t, map[string]any{"config": map[string]any{"closed_status": ""}}, 200)
	require.NotContains(t, out.Binding.Config, "closed_status_id")
	h.enable(t, map[string]any{"config": map[string]any{"done_statuses": []string{"Delivered"}}}, 400)
	stored, err := syncfixture.SingleIssueSyncBinding(t.Context(), h.store, h.project.ID)
	require.NoError(t, err)
	cfg, err := notionsync.DecodeConfig(stored.Config)
	require.NoError(t, err)
	require.Equal(t, "two-way", cfg.StatusSync)
}

func TestIssueStatusSyncCapabilityAndPrivateConfig(t *testing.T) {
	h := newGitHubSyncHandlerHarness(t)
	req, reqErr := http.NewRequestWithContext(t.Context(), http.MethodGet, h.server.URL+"/api/v1/instance", nil)
	require.NoError(t, reqErr)
	resp, err := h.server.Client().Do(req)
	require.NoError(t, err)
	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var instance map[string]any
	decodeJSON(t, raw, &instance)
	require.Equal(t, true, instance["issue_status_sync"])
	resp, raw = daemontest.PostJSON(t, h.server, githubSyncEndpoint(h.project.ID, "enable"), map[string]any{"config": map[string]any{"owner": "example-owner", "repo": "example-repo"}})
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	var out map[string]any
	decodeJSON(t, raw, &out)
	require.Equal(t, "one-way", out["status"].(map[string]any)["status_sync"])
	require.Equal(t, float64(0), out["status"].(map[string]any)["pending_count"])
}

func TestIssueStatusSyncInvalidModesDoNotEnable(t *testing.T) {
	for _, mode := range []any{"", "invalid", true, 17} {
		h := newGitHubSyncHandlerHarness(t)
		resp, raw := daemontest.PostJSON(t, h.server, githubSyncEndpoint(h.project.ID, "enable"), map[string]any{"status_sync": mode, "config": map[string]any{"owner": "example-owner", "repo": "example-repo"}})
		require.Equal(t, http.StatusBadRequest, resp.StatusCode, string(raw))
	}
}

func TestIssueStatusSyncConfigDoesNotExposeScanCheckpoint(t *testing.T) {
	h := newGitHubSyncHandlerHarness(t)
	resp, raw := daemontest.PostJSON(t, h.server, githubSyncEndpoint(h.project.ID, "enable"), map[string]any{"config": map[string]any{"owner": "example-owner", "repo": "example-repo"}})
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	binding, err := syncfixture.SingleIssueSyncBinding(t.Context(), h.store, h.project.ID)
	require.NoError(t, err)
	claimAt := time.Now().UTC().Truncate(time.Millisecond)
	_, ok, err := h.store.ClaimIssueSyncBinding(t.Context(), binding.ID, "github", claimAt, claimAt.Add(-time.Hour))
	require.NoError(t, err)
	require.True(t, ok)
	scanner := h.store.(db.IssueStatusScanStore)
	_, err = scanner.UpdateIssueStatusScan(t.Context(), db.IssueSyncImportGuard{BindingID: binding.ID, Provider: "github", StartedAt: claimAt}, db.IssueStatusScanState{Pending: db.IssueStatusScanCursor{Through: 7}})
	require.NoError(t, err)
	req, reqErr := http.NewRequestWithContext(t.Context(), http.MethodGet, h.server.URL+githubSyncEndpoint(h.project.ID, "status"), nil)
	require.NoError(t, reqErr)
	resp, err = h.server.Client().Do(req)
	require.NoError(t, err)
	raw, err = io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	require.NotContains(t, string(raw), "_status_sync")
}

func TestIssueStatusSyncPendingCountPersistsWhilePaused(t *testing.T) {
	h := newGitHubSyncHandlerHarness(t)
	body := map[string]any{"status_sync": "two-way", "config": map[string]any{"owner": "example-owner", "repo": "example-repo"}}
	resp, raw := daemontest.PostJSON(t, h.server, githubSyncEndpoint(h.project.ID, "enable"), body)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	binding, err := syncfixture.SingleIssueSyncBinding(t.Context(), h.store, h.project.ID)
	require.NoError(t, err)
	issue, _, err := h.store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: h.project.ID, Title: "Example task", Author: "worker"})
	require.NoError(t, err)
	_, err = h.store.UpsertImportMapping(t.Context(), db.ImportMappingParams{ProjectID: h.project.ID, Source: binding.SourceKey, ExternalID: "I_example", ObjectType: "issue", IssueID: &issue.ID})
	require.NoError(t, err)
	_, _, _, err = h.store.CloseIssue(t.Context(), issue.ID, "done", "worker", "Completed example task", nil)
	require.NoError(t, err)
	for _, action := range []string{"disable", "enable"} {
		request := map[string]any{}
		if action == "enable" {
			request = body
		}
		resp, raw = daemontest.PostJSON(t, h.server, githubSyncEndpoint(h.project.ID, action), request)
		require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
		var out map[string]any
		decodeJSON(t, raw, &out)
		require.Equal(t, float64(1), out["status"].(map[string]any)["pending_count"])
	}
	body["status_sync"] = "one-way"
	resp, raw = daemontest.PostJSON(t, h.server, githubSyncEndpoint(h.project.ID, "enable"), body)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	var out map[string]any
	decodeJSON(t, raw, &out)
	require.Equal(t, float64(0), out["status"].(map[string]any)["pending_count"])
}

type statusSyncEnableRaceFetcher struct {
	*fakeGitHubSyncFetcher
	beforeRepository func()
}

func (f statusSyncEnableRaceFetcher) Repository(ctx context.Context, host, owner, repo string) (githubsync.Repository, error) {
	f.beforeRepository()
	return f.fakeGitHubSyncFetcher.Repository(ctx, host, owner, repo)
}

func TestGitHubStatusSyncEnableRejectsConcurrentModeChange(t *testing.T) {
	h := newGitHubSyncHandlerHarness(t)
	body := map[string]any{"status_sync": "two-way", "config": map[string]any{"owner": "example-owner", "repo": "example-repo"}}
	resp, raw := daemontest.PostJSON(t, h.server, githubSyncEndpoint(h.project.ID, "enable"), body)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	binding, err := syncfixture.SingleIssueSyncBinding(t.Context(), h.store, h.project.ID)
	require.NoError(t, err)
	fetcher := statusSyncEnableRaceFetcher{fakeGitHubSyncFetcher: h.fetcher, beforeRepository: func() {
		cfg, err := githubsync.DecodeConfig(binding.Config)
		require.NoError(t, err)
		cfg.StatusSync = "one-way"
		config, err := githubsync.EncodeConfig(cfg)
		require.NoError(t, err)
		_, err = h.store.UpsertIssueSyncBinding(t.Context(), db.UpsertIssueSyncBindingParams{ProjectID: h.project.ID, Provider: binding.Provider, SourceKey: binding.SourceKey, RemoteID: binding.RemoteID, DisplayName: binding.DisplayName, Config: config, IntervalSeconds: binding.IntervalSeconds})
		require.NoError(t, err)
	}}
	server := daemontest.StartTestServer(t, httpd.Config{DB: h.store, GitHubSyncFetcher: fetcher})
	delete(body, "status_sync")
	resp, raw = daemontest.PostJSON(t, server, githubSyncEndpoint(h.project.ID, "enable"), body)
	require.Equal(t, http.StatusConflict, resp.StatusCode, string(raw))
	stored, err := syncfixture.SingleIssueSyncBinding(t.Context(), h.store, h.project.ID)
	require.NoError(t, err)
	cfg, err := githubsync.DecodeConfig(stored.Config)
	require.NoError(t, err)
	require.Equal(t, "one-way", cfg.StatusSync)
}

func TestNotionStatusSyncEmptyGroupRejected(t *testing.T) {
	for _, key := range []string{"complete_group", "todo_group"} {
		h := newNotionLifecycleHarness(t, nil)
		h.fetcher.source.Properties[1].Groups = []notionsync.Group{{ID: "complete", Name: "Complete", OptionIDs: []string{"done"}}, {ID: "todo-group", Name: "To-do", OptionIDs: []string{"closed"}}}
		h.enable(t, map[string]any{"config": map[string]any{"data_source_id": notionSourceID, key: ""}}, 400)
	}
}

func TestLinkOnlyEnable(t *testing.T) {
	d := daemontest.OpenTestDB(t)
	linear := newLifecycleLinearFetcher()
	linear.states = []linearsync.State{{ID: linearStateID, Type: "unstarted"}, {ID: linearItemID, Type: "completed"}}
	server := daemontest.StartTestServer(t, httpd.Config{DB: d.Db, GitHubSyncFetcher: &fakeGitHubSyncFetcher{repo: githubsync.Repository{NodeID: "R_exampleNode", ID: 12345, FullName: "example-owner/example-repo"}}, TodoistSyncFetcher: &lifecycleTodoist{}, LinearSyncFetcher: linear, PlaneSyncFetcher: newStatusLifecyclePlaneFetcher(), TwentySyncFetcher: newLifecycleTwentyFetcher(), TickTickSyncFetcher: &linkTickTick{lifecycleTickTick: &lifecycleTickTick{data: tickticksync.ProjectData{Project: tickticksync.Project{ID: "project-1", Name: "Example tasks", Kind: "TASK"}}}}})
	for provider, body := range map[string]map[string]any{
		"github":   {"config": map[string]any{"owner": "example-owner", "repo": "example-repo"}},
		"todoist":  {"config": map[string]any{"project_id": "project123", "history_since": "2026-09-01"}},
		"ticktick": {"config": map[string]any{"project_id": "project-1"}},
		"linear":   linearEnableBody(), "plane": planeEnableBody(), "twenty": {}, "gitlab": {},
	} {
		t.Run(provider, func(t *testing.T) {
			project, err := d.Db.CreateProject(t.Context(), "tasks-"+provider)
			require.NoError(t, err)
			enable := func(want int) {
				t.Helper()
				resp, raw := daemontest.PostJSON(t, server, issueSyncEndpoint(project.ID, provider, "enable"), body)
				require.Equal(t, want, resp.StatusCode, string(raw))
				if want == 200 {
					var out issueSyncResponseBody
					decodeJSON(t, raw, &out)
					require.Equal(t, true, out.Binding.Config["link_only"])
					require.Equal(t, "two-way", out.Binding.Config["status_sync"])
				}
			}
			body["link_only"] = true
			if provider == "gitlab" {
				enable(400)
				return
			}
			enable(200)
			delete(body, "link_only")
			enable(200)
			body["status_sync"] = "one-way"
			enable(400)
			delete(body, "status_sync")
			body["link_only"] = false
			enable(400)
		})
	}
}

func TestNotionLinkOnlyEnable(t *testing.T) {
	h := newNotionLifecycleHarness(t, nil)
	h.fetcher.source.Properties[1].Options = append(h.fetcher.source.Properties[1].Options, notionsync.Option{ID: "todo", Name: "Ready"})
	h.fetcher.source.Properties[1].Groups = []notionsync.Group{{ID: "complete", Name: "Complete", OptionIDs: []string{"done", "closed"}}, {ID: "todo-group", Name: "To-do", OptionIDs: []string{"todo"}}}
	body := map[string]any{"link_only": true, "config": map[string]any{"data_source_id": notionSourceID, "closed_status": "Closed"}}
	for range 2 {
		out := h.enable(t, body, 200)
		require.Equal(t, true, out.Binding.Config["link_only"])
		require.Equal(t, "two-way", out.Binding.Config["status_sync"])
		delete(body, "link_only")
	}
}

func TestIssueStatusLinkRequestRejections(t *testing.T) {
	d := daemontest.OpenTestDB(t)
	server := daemontest.StartTestServer(t, httpd.Config{DB: d.Db})
	p, err := d.Db.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	for _, remoteID := range []string{"", " "} {
		resp, raw := daemontest.PostJSON(t, server, issueSyncEndpoint(p.ID, "github", "unlink"), map[string]any{"actor": "worker", "issue_ref": "abc4", "remote_id": remoteID})
		daemontest.AssertAPIError(t, resp.StatusCode, raw, http.StatusBadRequest, "validation")
		require.Contains(t, string(raw), "unlink does not accept it")
	}
	for op, body := range map[string]map[string]any{
		"link":   {"actor": "worker", "issue_ref": "abc4", "remote_id": "7"},
		"unlink": {"actor": "worker", "issue_ref": "abc4"},
	} {
		resp, raw := daemontest.PostJSON(t, server, issueSyncEndpoint(p.ID, "gitlab", op), body)
		daemontest.AssertAPIError(t, resp.StatusCode, raw, http.StatusBadRequest, "validation")
		require.Contains(t, string(raw), "GitLab has no links")
	}
}

// Fake fetchers enable each binding; real clients then open publish sessions,
// which refuse a malformed ID before any request.
func TestIssueStatusLinkMalformedID(t *testing.T) {
	d := daemontest.OpenTestDB(t)
	linear := newLifecycleLinearFetcher()
	linear.states = []linearsync.State{{ID: linearStateID, Type: "unstarted"}, {ID: linearItemID, Type: "completed"}}
	enabler := daemontest.StartTestServer(t, httpd.Config{DB: d.Db, LinearSyncFetcher: linear, PlaneSyncFetcher: newStatusLifecyclePlaneFetcher(), TwentySyncFetcher: newLifecycleTwentyFetcher()})
	token := func(string) (string, bool) { return "example-key", true }
	offline := roundTripFunc(func(*http.Request) (*http.Response, error) { return nil, errors.New("no requests expected") })
	notion := newNotionLifecycleHarness(t, nil)
	notion.fetcher.source.Properties[1].Options = append(notion.fetcher.source.Properties[1].Options, notionsync.Option{ID: "todo", Name: "Ready"})
	notion.fetcher.source.Properties[1].Groups = []notionsync.Group{{ID: "complete", Name: "Complete", OptionIDs: []string{"done", "closed"}}, {ID: "todo-group", Name: "To-do", OptionIDs: []string{"todo"}}}
	notion.enable(t, map[string]any{"link_only": true, "config": map[string]any{"data_source_id": notionSourceID, "closed_status": "Closed"}}, 200)
	reject := func(store db.Storage, projectID int64, provider, message string, cfg httpd.Config) {
		t.Helper()
		cfg.DB = store
		server := daemontest.StartTestServer(t, cfg)
		issue, _, err := store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: projectID, Title: "Local", Author: "worker"})
		require.NoError(t, err)
		resp, raw := daemontest.PostJSON(t, server, issueSyncEndpoint(projectID, provider, "link"), map[string]any{"actor": "worker", "issue_ref": issue.ShortID, "remote_id": "not-a-uuid"})
		daemontest.AssertAPIError(t, resp.StatusCode, raw, http.StatusBadRequest, "publication_adoption_id_invalid")
		require.Contains(t, string(raw), message)
	}
	reject(notion.store, notion.project.ID, "notion", "Notion requires a page ID.", httpd.Config{NotionSyncFetcher: notionsync.NewClient(notionsync.ClientConfig{LookupEnv: token, Transport: offline})})
	for provider, tc := range map[string]struct {
		body    map[string]any
		message string
	}{
		"linear": {linearEnableBody(), "Linear requires an issue UUID."},
		"plane":  {planeEnableBody(), "Plane requires a work item UUID."},
		"twenty": {map[string]any{}, "Twenty requires a task UUID."},
	} {
		project, err := d.Db.CreateProject(t.Context(), "tasks-"+provider)
		require.NoError(t, err)
		tc.body["link_only"] = true
		resp, raw := daemontest.PostJSON(t, enabler, issueSyncEndpoint(project.ID, provider, "enable"), tc.body)
		require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
		binding, err := d.Db.IssueSyncBindingByProjectProvider(t.Context(), project.ID, provider)
		require.NoError(t, err)
		var source struct {
			APIOrigin string `json:"api_origin"`
		}
		decodeJSON(t, binding.Config, &source)
		reject(d.Db, project.ID, provider, tc.message, httpd.Config{
			LinearSyncFetcher: linearsync.NewClient(linearsync.ClientConfig{LookupEnv: token, Transport: offline}),
			PlaneSyncFetcher:  planesync.NewClient(planesync.ClientConfig{Daemon: config.PlaneSyncConfig{APIOrigin: source.APIOrigin}, LookupEnv: token, Transport: offline}),
			TwentySyncFetcher: twentysync.NewClient(twentysync.ClientConfig{Daemon: config.TwentySyncConfig{APIOrigin: source.APIOrigin}, LookupEnv: token, Transport: offline}),
		})
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type linkTransport struct{}

func (linkTransport) Transport(_ context.Context, _ githubsync.Binding, base http.RoundTripper) (http.RoundTripper, error) {
	return base, nil
}

func TestIssueStatusLinkHTTP(t *testing.T) {
	var state atomic.Value
	state.Store("open")
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/example-owner/example-repo":
			_, _ = io.WriteString(w, `{"id":123,"node_id":"R_example","full_name":"example-owner/example-repo","has_issues":true}`)
		case "/repos/example-owner/example-repo/issues/7":
			if r.Method == http.MethodPatch {
				var patch struct{ State string }
				if err := json.NewDecoder(r.Body).Decode(&patch); err != nil {
					http.Error(w, err.Error(), 400)
					return
				}
				state.Store(patch.State)
			}
			_, _ = io.WriteString(w, `{"id":456,"node_id":"I_example","number":7,"url":"https://api.github.com/repos/example-owner/example-repo/issues/7","html_url":"https://github.com/example-owner/example-repo/issues/7","title":"Remote","state":"`+state.Load().(string)+`","created_at":"2026-09-01T00:00:00Z","updated_at":"2026-09-02T00:00:00Z","user":{"login":"example-user"}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer remote.Close()
	d := daemontest.OpenTestDB(t)
	ctx := t.Context()
	p, err := d.Db.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	issue, _, err := d.Db.CreateIssue(ctx, db.CreateIssueParams{ProjectID: p.ID, Title: "Local", Author: "worker"})
	require.NoError(t, err)
	f := githubsync.NewHTTPFetcher(githubsync.HTTPFetcherConfig{Client: remote.Client(), CredentialResolver: linkTransport{}, RESTBaseURLOverride: remote.URL, GraphQLURLOverride: remote.URL + "/graphql"})
	server := daemontest.StartTestServer(t, httpd.Config{DB: d.Db, GitHubSyncFetcher: f})
	_, err = d.Db.UpsertIssueSyncBinding(ctx, db.UpsertIssueSyncBindingParams{ProjectID: p.ID, Provider: "github", SourceKey: "github:R_example", RemoteID: "R_example", DisplayName: "Example", Config: []byte(`{"link_only":true,"status_sync":"two-way","host":"github.com","owner":"example-owner","repo":"example-repo","repo_id":123,"title_prefix":true}`), IntervalSeconds: 300})
	require.NoError(t, err)
	body := map[string]any{"actor": "worker", "issue_ref": issue.ShortID, "remote_id": "7"}
	post := func(op string, payload map[string]any) string {
		t.Helper()
		resp, raw := daemontest.PostJSON(t, server, issueSyncEndpoint(p.ID, "github", op), payload)
		require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
		return string(raw)
	}
	resp, raw := daemontest.PostJSON(t, server, issueSyncEndpoint(p.ID, "github", "link"), map[string]any{"actor": "worker", "issue_ref": issue.ShortID, "remote_id": "999"})
	daemontest.AssertAPIError(t, resp.StatusCode, raw, http.StatusConflict, "remote_read_failed")
	require.Contains(t, string(raw), "any task ID you gave")
	linked := post("link", body)
	require.Contains(t, linked, "linked")
	require.Contains(t, linked, "issue-id:456")
	_, _, _, err = d.Db.CloseIssue(ctx, issue.ID, "done", "worker", "Completed example task", nil)
	require.NoError(t, err)
	post("once", map[string]any{})
	require.Equal(t, "closed", state.Load())
	state.Store("open")
	post("once", map[string]any{})
	reopened, err := d.Db.IssueByID(ctx, issue.ID)
	require.NoError(t, err)
	require.Equal(t, "open", reopened.Status)
	_, _, _, err = d.Db.SoftDeleteIssue(ctx, issue.ID, "worker", "Duplicate")
	require.NoError(t, err)
	unlinked := post("unlink", map[string]any{"actor": "worker", "issue_ref": issue.ShortID})
	require.Contains(t, unlinked, "unlinked")
	require.Contains(t, unlinked, "issue-id:456")
	replacement, _, err := d.Db.CreateIssue(ctx, db.CreateIssueParams{ProjectID: p.ID, Title: "Replacement", Author: "worker"})
	require.NoError(t, err)
	body["issue_ref"] = replacement.ShortID
	require.Contains(t, post("link", body), "issue-id:456")
}

type linkTickTick struct {
	*lifecycleTickTick
	tickticksync.StatusSession
}

func (f *linkTickTick) ForRun(context.Context, tickticksync.Config) (tickticksync.Session, error) {
	return f, nil
}
