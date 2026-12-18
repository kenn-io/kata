package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

func publishCLIHTTP(t *testing.T, supported bool, handler http.HandlerFunc) (*testenv.Env, string) {
	t.Helper()
	env := testenv.New(t)
	dir := initBoundWorkspace(t, env.URL, "https://daemon.example/spoke-project.git")
	target, err := url.Parse(env.URL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/instance" {
			require.NoError(t, json.NewEncoder(w).Encode(map[string]any{"issue_publish": supported}))
			return
		}
		if strings.Contains(r.URL.Path, "/issue-sync/") {
			handler(w, r)
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(s.Close)
	return &testenv.Env{URL: s.URL}, dir
}
func TestIssuePublishCLI(t *testing.T) {
	const provider = "notion"
	calls := 0
	env, dir := publishCLIHTTP(t, true, func(w http.ResponseWriter, r *http.Request) {
		calls++
		require.Equal(t, http.MethodPost, r.Method)
		require.True(t, strings.HasSuffix(r.URL.Path, "/issue-sync/"+provider+"/publish"))
		var body map[string]any
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		require.Equal(t, "abc4", body["issue_ref"])
		require.NotEmpty(t, body["actor"])
		require.NotContains(t, body, "adopt")
		require.NoError(t, json.NewEncoder(w).Encode(map[string]any{"provider": provider, "issue_uid": "example-uid", "issue_ref": "abc4", "source_key": provider + ":source", "external_id": "page:11111111-1111-4111-8111-111111111111", "result": "created", "url": "https://tracker.example/task/42"}))
	})
	runCLI(t, env, dir, "sync", provider, "publish", "abc4")
	runCLI(t, env, dir, "sync", provider, "publish", "spoke-project#abc4")
	require.Equal(t, 2, calls)
}

func TestIssuePublishCLISourceKeyQuery(t *testing.T) {
	calls := 0
	env, dir := publishCLIHTTP(t, true, func(w http.ResponseWriter, r *http.Request) {
		calls++
		require.Equal(t, "notion:second", r.URL.Query().Get("source_key"))
		require.NoError(t, json.NewEncoder(w).Encode(map[string]any{"provider": "notion", "issue_ref": "abc4", "source_key": "notion:second", "result": "created"}))
	})
	runCLI(t, env, dir, "sync", "notion", "publish", "abc4", "--source-key", "notion:second")
	require.Equal(t, 1, calls)
}

func TestIssuePublishCLIReadableOutcomes(t *testing.T) {
	for _, tc := range []struct {
		result, human, externalID, url string
	}{
		{"created", "created", "page:11111111-1111-4111-8111-111111111111", "https://tracker.example/task/42"},
		{"already_published", "already published", "page:11111111-1111-4111-8111-111111111111", "https://tracker.example/task/42"},
		{"recovered", "recovered", "page:11111111-1111-4111-8111-111111111111", "https://tracker.example/task/42"},
		{"resolved_not_created", "confirmed not created", "", ""},
	} {
		for _, mode := range []string{"human", "json", "agent"} {
			if tc.result != "created" && mode != "human" {
				continue
			}
			t.Run(tc.result+"/"+mode, func(t *testing.T) {
				env, dir := publishCLIHTTP(t, true, func(w http.ResponseWriter, r *http.Request) {
					require.Equal(t, http.MethodPost, r.Method)
					require.NoError(t, json.NewEncoder(w).Encode(map[string]any{
						"provider": "notion", "issue_uid": "example-uid", "issue_ref": "abc4",
						"source_key": "notion:source", "external_id": tc.externalID,
						"result": tc.result, "url": tc.url,
					}))
				})
				args := []string{"sync", "notion", "publish", "abc4"}
				if mode != "human" {
					args = append(args, "--"+mode)
				}
				out := runCLI(t, env, dir, args...)
				switch mode {
				case "human":
					require.Contains(t, out, "abc4: "+tc.human)
					if tc.result != tc.human {
						require.NotContains(t, out, tc.result)
					}
					if tc.externalID == "" {
						require.NotContains(t, out, "()")
					} else {
						require.Contains(t, out, "("+tc.externalID+")")
					}
					if tc.url != "" {
						require.Contains(t, out, tc.url)
					}
				case "json":
					var result map[string]any
					require.NoError(t, json.Unmarshal([]byte(out), &result))
					require.Equal(t, tc.result, result["result"])
					require.Equal(t, tc.externalID, result["external_id"])
				default:
					fields := map[string]string{}
					for field := range strings.FieldsSeq(out) {
						name, value, ok := strings.Cut(field, "=")
						require.True(t, ok, "agent output must contain key-value fields: %q", out)
						fields[name] = value
					}
					require.Equal(t, tc.result, fields["result"])
					require.Equal(t, agentValue(tc.externalID), fields["external_id"])
				}
			})
		}
	}
}

func TestIssuePublishCLIAbsentCapability(t *testing.T) {
	env, dir := publishCLIHTTP(t, false, func(http.ResponseWriter, *http.Request) { t.Error("unsupported publish reached daemon") })
	_, _, err := runCLIWithErr(t, env, dir, "sync", "notion", "publish", "abc4")
	require.Error(t, err)
	require.Contains(t, err.Error(), "upgrade")
}

func TestIssuePublishDaemonStartupAllProviders(t *testing.T) {
	upstream := testenv.InstallPublicationUpstream(t)
	_, record := readRuntimeRecordFromStartedDaemon(t, "127.0.0.1:0")
	env := &testenv.Env{URL: "http://" + record.Address}
	store := openKataTestDB(t, os.Getenv("KATA_DB"))
	defer func() { _ = store.Close() }()
	dir := initBoundWorkspace(t, env.URL, "https://daemon.example/spoke-project.git")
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
			out := runCLI(t, env, dir, "sync", provider, "publish", project.Name+"#"+i.ShortID, "--json")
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
func TestIssuePublishCLIStatusRecoveryIdentity(t *testing.T) {
	for _, tc := range []struct{ provider, pendingProvider string }{
		{"notion", "notion"},
		{"github", "github"},
		{"todoist", "github"},
		{"github", "todoist"},
	} {
		for _, mode := range []string{"human", "agent"} {
			t.Run(tc.provider+"/"+tc.pendingProvider+"/"+mode, func(t *testing.T) {
				env, dir := publishCLIHTTP(t, true, func(w http.ResponseWriter, _ *http.Request) {
					response := cliNotionResponse()
					if tc.provider == "todoist" {
						response = cliTodoistResponse()
					}
					response["status"].(map[string]any)["provider"] = tc.provider
					if tc.provider == "github" {
						response["binding"] = map[string]any{"provider": "github", "source_key": "github:github.com:12345", "display_name": "example-owner/example-repo", "enabled": true, "interval_seconds": 300, "config": map[string]any{"host": "github.com", "owner": "example-owner", "repo": "example-repo"}}
					}
					response["status"].(map[string]any)["pending_publication"] = map[string]any{"attempt_uid": "attempt-example", "provider": tc.pendingProvider, "source_key": "source-example", "issue_uid": "issue-example", "phase": "dispatching"}
					require.NoError(t, json.NewEncoder(w).Encode(response))
				})
				args := []string{"sync", tc.provider, "status"}
				if mode == "agent" {
					args = append(args, "--agent")
				}
				out := runCLI(t, env, dir, args...)
				require.Contains(t, out, "attempt-example")
				require.Contains(t, out, "issue-example")
				require.Contains(t, out, "dispatching")
				require.Contains(t, out, "source-example")
				if mode == "agent" {
					require.Contains(t, out, "publication_provider="+tc.pendingProvider)
				} else {
					require.Contains(t, out, "provider "+tc.pendingProvider)
				}
			})
		}
	}
}

func TestIssuePublishCLIRecoveryValidation(t *testing.T) {
	env, dir := publishCLIHTTP(t, true, func(http.ResponseWriter, *http.Request) { t.Error("invalid recovery reached daemon") })
	for _, extra := range [][]string{{"--adopt", "7", "--resolve-not-created"}, {"--adopt", ""}, {"--adopt", "  "}, {"--resolve-not-created"}, {"--attempt", "attempt-example"}, {"--message", "inspection"}} {
		args := append([]string{"sync", "github", "publish", "abc4"}, extra...)
		_, _, err := runCLIWithErr(t, env, dir, args...)
		require.Error(t, err)
	}
}

func TestIssueStatusLinkCLI(t *testing.T) {
	calls := 0
	env, dir := publishCLIHTTP(t, true, func(w http.ResponseWriter, r *http.Request) {
		calls++
		require.Equal(t, "notion:second", r.URL.Query().Get("source_key"))
		var body map[string]any
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		require.NotEmpty(t, body["actor"])
		if calls == 1 {
			require.True(t, strings.HasSuffix(r.URL.Path, "/issue-sync/notion/issues/abc4/link"))
			require.Equal(t, "page-42", body["remote_id"])
		} else {
			require.True(t, strings.HasSuffix(r.URL.Path, "/issue-sync/notion/issues/abc4/unlink"))
		}
		require.NoError(t, json.NewEncoder(w).Encode(map[string]any{"mapping": map[string]any{"id": 1, "external_id": "page-42", "source": "notion:second", "status": "open"}}))
	})
	runCLI(t, env, dir, "sync", "notion", "link", "abc4", "page-42", "--source-key", "notion:second", "--json")
	runCLI(t, env, dir, "sync", "notion", "unlink", "abc4", "--source-key", "notion:second", "--json")
	require.Equal(t, 2, calls)
}
