package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
	"go.kenn.io/kata/internal/uid"
	kataclient "go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"
)

type cronFixture struct {
	session *sdkmcp.ClientSession
	store   *sqlitestore.Store
	project db.Project
	client  *kataclient.Client
	handler http.Handler
}

func newCronFixture(t *testing.T) cronFixture {
	t.Helper()
	store, err := sqlitestore.Open(t.Context(), filepath.Join(t.TempDir(), "fixture.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	project, err := store.CreateProject(t.Context(), "spoke-project")
	require.NoError(t, err)
	server := daemon.NewServer(httpd.Config{DB: store, StartedAt: time.Now().UTC()})
	t.Cleanup(func() { require.NoError(t, server.Close()) })
	httpServer := httptest.NewServer(server.Handler())
	t.Cleanup(httpServer.Close)
	client, err := kataclient.NewWithHTTPClient(httpServer.URL, httpServer.Client())
	require.NoError(t, err)
	session := connectTestServerWithOptions(t, Options{Client: client, ProjectID: project.ID, ProjectName: project.Name, Actor: "example-agent", Version: "test", Teammate: "default-worker"})
	return cronFixture{session, store, project, client, server.Handler()}
}

func cronCall(t *testing.T, s *sdkmcp.ClientSession, name string, args any) *sdkmcp.CallToolResult {
	t.Helper()
	result, err := s.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "kata_" + name, Arguments: args})
	require.NoError(t, err)
	return result
}
func cronOK(t *testing.T, s *sdkmcp.ClientSession, name string, args any) map[string]any {
	t.Helper()
	result := cronCall(t, s, name, args)
	require.False(t, result.IsError, "%s: %s", name, mustJSON(t, result))
	return result.StructuredContent.(map[string]any)
}
func cronRecord(t *testing.T, s *sdkmcp.ClientSession, name string, args any, key string) map[string]any {
	t.Helper()
	return cronOK(t, s, name, args)[key].(map[string]any)
}
func cronNewUID(t *testing.T, s *sdkmcp.ClientSession) string {
	t.Helper()
	return cronOK(t, s, "cron_new_uid", map[string]any{})["uid"].(string)
}
func cronDefinition() map[string]any {
	return map[string]any{"version": 1, "kind": "job", "enabled": false, "trigger": map[string]any{"kind": "manual"}, "action": map[string]any{"kind": "execute", "prompt": "Inspect fixture"}, "issue": map[string]any{"kind": "per-run", "title": "Inspect fixture"}, "overlap": "forbid", "catchup": "skip"}
}

func TestCronProgressiveDiscovery(t *testing.T) {
	s := connectRawTestServerWithOptions(t, Options{Client: inertTestClient(t), ProjectID: 42, ProjectName: "spoke-project", Actor: "example-agent", Version: "test"})
	loaded := cronOK(t, s, "load_cron", map[string]any{})
	require.Equal(t, true, loaded["loaded"])
	require.Contains(t, loaded["tools"], "kata_cron_job_pause")
	require.Contains(t, loaded["tools"], "kata_cron_job_resume")
	after, err := s.ListTools(t.Context(), nil)
	require.NoError(t, err)
	require.Contains(t, toolNames(after.Tools), "kata_cron_job_create")
	require.NotContains(t, toolNames(after.Tools), "kata_create")
	require.Equal(t, loaded, cronOK(t, s, "load_cron", map[string]any{}))
}
func TestCronUIDHelperHasNoDaemonMutation(t *testing.T) {
	s := connectRawTestServerWithOptions(t, Options{Client: inertTestClient(t), ProjectID: 42, ProjectName: "spoke-project", Actor: "example-agent", Version: "test"})
	cronOK(t, s, "load_cron", map[string]any{})
	first, second := cronNewUID(t, s), cronOK(t, s, "cron_new_uid", map[string]any{"project": "unbound-project"})["uid"].(string)
	require.True(t, uid.Valid(first))
	require.True(t, uid.Valid(second))
	require.NotEqual(t, first, second)
}
func TestCronJobLifecycle(t *testing.T) {
	f := newCronFixture(t)
	id := cronNewUID(t, f.session)
	args := map[string]any{"uid": strings.ToLower(id), "name": "Fixture job", "definition": cronDefinition()}
	job := cronRecord(t, f.session, "cron_job_create", args, "job")
	require.Equal(t, id, job["uid"])
	require.Equal(t, "example-agent", job["author"])
	shown := cronRecord(t, f.session, "cron_job", map[string]any{"uid": id}, "job")
	require.Equal(t, job, shown)
	require.True(t, cronCall(t, f.session, "cron_job_create", args).IsError, "create retry must retain daemon conflict")
	require.Len(t, cronOK(t, f.session, "cron_jobs", map[string]any{})["jobs"], 1)
	args["name"] = "Replacement"
	args["expected_event_uid"] = job["definition_event_uid"]
	updated := cronRecord(t, f.session, "cron_job_update", args, "job")
	require.Equal(t, "Replacement", updated["name"])
	deleted := cronRecord(t, f.session, "cron_job_delete", map[string]any{"uid": id, "expected_event_uid": updated["definition_event_uid"]}, "job")
	require.NotNil(t, deleted["deleted_at"])
	require.Empty(t, cronOK(t, f.session, "cron_jobs", map[string]any{})["jobs"])
	require.Len(t, cronOK(t, f.session, "cron_jobs", map[string]any{"include_deleted": true})["jobs"], 1)
	restored := cronRecord(t, f.session, "cron_job_restore", map[string]any{"uid": id, "expected_event_uid": deleted["definition_event_uid"]}, "job")
	require.Nil(t, restored["deleted_at"])
}

func TestCronJobMutationsUseLongRunningClient(t *testing.T) {
	f := newCronFixture(t)
	const ordinaryTimeout = 100 * time.Millisecond
	const responseDelay = 3 * ordinaryTimeout

	// Let the daemon commit each write before delaying the response. This
	// reproduces a healthy forwarded mutation whose response takes longer than
	// the ordinary MCP client timeout.
	slowServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet || r.Method == http.MethodHead {
			f.handler.ServeHTTP(w, r)
			return
		}
		response := httptest.NewRecorder()
		f.handler.ServeHTTP(response, r)
		timer := time.NewTimer(responseDelay) //nolint:kennlint // deadlinetest: absence window; the fake holds the response past the ordinary client timeout, so only the long-running client waits for it
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-r.Context().Done():
			return
		}
		for key, values := range response.Header() {
			for _, value := range values {
				w.Header().Add(key, value)
			}
		}
		w.WriteHeader(response.Code)
		_, _ = w.Write(response.Body.Bytes())
	}))
	t.Cleanup(slowServer.Close)

	client, err := kataclient.NewWithHTTPClient(slowServer.URL, &http.Client{Timeout: ordinaryTimeout}) //nolint:kennlint // deadlinetest: the ordinary client must expire before the delayed response; mutations must not use it
	require.NoError(t, err)
	longRunningClient, err := kataclient.NewWithHTTPClient(slowServer.URL, &http.Client{})
	require.NoError(t, err)
	session := connectTestServerWithOptions(t, Options{
		Client: client, LongRunningClient: longRunningClient,
		ProjectID: f.project.ID, ProjectName: f.project.Name,
		Actor: "example-agent", Version: "test",
	})

	id := cronNewUID(t, f.session)
	args := map[string]any{"uid": id, "name": "Delayed job", "definition": cronDefinition()}
	created := cronRecord(t, session, "cron_job_create", args, "job")

	args["expected_event_uid"] = created["definition_event_uid"]
	args["name"] = "Updated delayed job"
	updated := cronRecord(t, session, "cron_job_update", args, "job")

	deleted := cronRecord(t, session, "cron_job_delete", map[string]any{
		"uid": id, "expected_event_uid": updated["definition_event_uid"],
	}, "job")
	cronRecord(t, session, "cron_job_restore", map[string]any{
		"uid": id, "expected_event_uid": deleted["definition_event_uid"],
	}, "job")
}

func TestCronCreateLostResponseReadback(t *testing.T) {
	f := newCronFixture(t)
	id := cronNewUID(t, f.session)
	// Commit the PUT, then close the connection without returning any response bytes.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			captured := httptest.NewRecorder()
			f.handler.ServeHTTP(captured, r)
			require.Equal(t, http.StatusOK, captured.Code)
			conn, _, err := w.(http.Hijacker).Hijack()
			require.NoError(t, err)
			_ = conn.Close()
			return
		}
		f.handler.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	client, err := kataclient.NewWithHTTPClient(server.URL, server.Client())
	require.NoError(t, err)
	s := connectTestServerWithOptions(t, Options{Client: client, ProjectID: f.project.ID, ProjectName: f.project.Name, Actor: "example-agent", Version: "test"})
	require.True(t, cronCall(t, s, "cron_job_create", map[string]any{"uid": id, "name": "Recoverable", "definition": cronDefinition()}).IsError)

	recovered := cronRecord(t, f.session, "cron_job", map[string]any{"uid": id}, "job")
	require.Equal(t, id, recovered["uid"])
	require.Equal(t, "Recoverable", recovered["name"])
}
func TestCronJobStaleExpectedEvent(t *testing.T) {
	f := newCronFixture(t)
	id := cronNewUID(t, f.session)
	args := map[string]any{"uid": id, "name": "Fixture", "definition": cronDefinition()}
	first := cronRecord(t, f.session, "cron_job_create", args, "job")
	require.True(t, cronCall(t, f.session, "cron_job_update", args).IsError)
	args["expected_event_uid"] = first["definition_event_uid"]
	args["name"] = "Updated"
	latest := cronRecord(t, f.session, "cron_job_update", args, "job")
	args["name"] = "Stale"
	require.True(t, cronCall(t, f.session, "cron_job_update", args).IsError)
	require.True(t, cronCall(t, f.session, "cron_job_delete", map[string]any{"uid": id, "expected_event_uid": first["definition_event_uid"]}).IsError)
	require.Equal(t, latest, cronRecord(t, f.session, "cron_job", map[string]any{"uid": id}, "job"))
}
func TestCronParentScopeAndMismatch(t *testing.T) {
	f := newCronFixture(t)
	parent, _, err := f.store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: f.project.ID, Title: "Parent", Author: "example-agent"})
	require.NoError(t, err)
	other, err := f.store.CreateProject(t.Context(), "other-project")
	require.NoError(t, err)
	foreign, _, err := f.store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: other.ID, Title: "Foreign", Author: "example-agent"})
	require.NoError(t, err)
	definition := cronDefinition()
	definition["overlap"] = "allow"
	definition["catchup"] = "latest"
	definition["action"] = map[string]any{"kind": "notify", "recipient": "example-agent/worker"}
	definition["trigger"] = map[string]any{"kind": "interval", "interval_seconds": 60}
	args := map[string]any{"uid": cronNewUID(t, f.session), "name": "Native notify", "parent_ref": parent.UID, "definition": definition}
	created := cronRecord(t, f.session, "cron_job_create", args, "job")
	require.Equal(t, parent.UID, created["definition"].(map[string]any)["issue"].(map[string]any)["parent_uid"])
	args["uid"] = cronNewUID(t, f.session)
	for _, operation := range []string{"cron_job_create", "cron_job_validate"} {
		fail := func(want string) {
			t.Helper()
			result := cronCall(t, f.session, operation, args)
			require.True(t, result.IsError, operation)
			require.Contains(t, string(mustJSON(t, result.Content)), want, operation)
		}
		reset := func() {
			delete(args, "project")
			args["parent_ref"] = parent.UID
			delete(definition["issue"].(map[string]any), "parent_uid")
		}
		reset()
		args["project"] = "other-project"
		fail("is outside the MCP startup scope")
		reset()
		args["parent_ref"] = "other-project#" + foreign.ShortID
		fail("parent_ref must belong to the selected project")
		reset()
		definition["issue"].(map[string]any)["parent_uid"] = foreign.UID
		fail("parent_ref disagrees with definition.issue.parent_uid")
		reset()
		definition["issue"].(map[string]any)["parent_uid"] = foreign.UID
		args["parent_ref"] = ""
		if operation == "cron_job_validate" {
			result := cronOK(t, f.session, operation, args)
			require.Equal(t, false, result["valid"])
			require.Equal(t, "dependencies", result["errors"].([]any)[0].(map[string]any)["stage"])
		} else {
			require.True(t, cronCall(t, f.session, operation, args).IsError, "daemon rejects a cross-project parent UID")
		}
	}
}
func TestCronDefinitionOpaqueNumbers(t *testing.T) {
	f := newCronFixture(t)
	id := cronNewUID(t, f.session)
	definition := cronDefinition()
	definition["options"] = json.RawMessage(`{"integer":9007199254740993,"decimal":1.0000000000000000001}`)
	result := cronCall(t, f.session, "cron_job_create", map[string]any{"uid": id, "name": "Exact options", "definition": definition})
	require.False(t, result.IsError, "%s", mustJSON(t, result))

	shown, err := f.client.ShowCronJob(t.Context(), &generated.ShowCronJobRequestOptions{PathParams: &generated.ShowCronJobPath{ProjectID: f.project.ID, CronUID: id}})
	require.NoError(t, err)
	require.Equal(t, json.Number("9007199254740993"), shown.Job.Definition.Options["integer"])
	require.Equal(t, json.Number("1.0000000000000000001"), shown.Job.Definition.Options["decimal"])
	require.NotEmpty(t, result.Content)
	require.Contains(t, result.Content[0].(*sdkmcp.TextContent).Text, "9007199254740993")
	require.Contains(t, result.Content[0].(*sdkmcp.TextContent).Text, "1.0000000000000000001")
}
func TestCronAuthorityAndCapabilities(t *testing.T) {
	f := newCronFixture(t)
	caps := cronOK(t, f.session, "cron_capabilities", map[string]any{})
	require.Equal(t, f.project.UID, caps["project_uid"])
	require.Contains(t, caps["event_features"], "cron_v1")
	require.Equal(t, map[string]any{"replica": false, "mode": "all", "source": "local"}, caps["execution"])
	require.True(t, cronCall(t, f.session, "cron_capabilities", map[string]any{"project": "outside-project"}).IsError)
	// Preserve the daemon's authorization and capability failure, without upgrading it.
	for _, tc := range []struct {
		status        int
		code, message string
	}{
		{http.StatusForbidden, "forbidden", "cron access denied"},
		{http.StatusNotImplemented, "unsupported", "cron feature disabled"},
		{http.StatusServiceUnavailable, "unavailable", "cron backend offline"},
	} {
		t.Run(tc.code, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.URL.Path == "/api/v1/health" {
					writeJSON(w, map[string]any{"ok": true, "api_schema_version": api.CronDispatchAPIMinVersion})
					return
				}
				w.WriteHeader(tc.status)
				writeJSON(w, map[string]any{"status": tc.status, "error": map[string]any{"code": tc.code, "message": tc.message}})
			}))
			t.Cleanup(server.Close)
			client, err := kataclient.NewWithHTTPClient(server.URL, server.Client())
			require.NoError(t, err)
			s := connectTestServerWithClient(t, client)
			for _, call := range []struct {
				name string
				args map[string]any
			}{
				{"cron_capabilities", map[string]any{}},
				{"cron_runtimes", map[string]any{}},
				{"cron_job_dispatch", map[string]any{"uid": "01ARZ3NDEKTSV4RRFFQ69G5FAV"}},
				{"cron_job_create", map[string]any{"uid": cronNewUID(t, s), "name": "Denied", "definition": cronDefinition()}},
			} {
				result := cronCall(t, s, call.name, call.args)
				require.True(t, result.IsError)
				require.Len(t, result.Content, 1)
				text, ok := result.Content[0].(*sdkmcp.TextContent)
				require.True(t, ok)
				require.Contains(t, text.Text, tc.code, call.name)
				require.Contains(t, text.Text, tc.message, call.name)
			}
		})
	}
}
func TestCronInvalidDefinitionsAndUIDs(t *testing.T) {
	f := newCronFixture(t)
	for _, args := range []map[string]any{
		{"uid": "invalid", "name": "Invalid", "definition": cronDefinition()},
		{"uid": cronNewUID(t, f.session), "name": "Invalid", "definition": map[string]any{"version": 1}},
	} {
		require.True(t, cronCall(t, f.session, "cron_job_create", args).IsError)
	}
	definition := cronDefinition()
	definition["secret_refs"] = map[string]any{"TOKEN": "env:TOKEN"}
	require.True(t, cronCall(t, f.session, "cron_job_create", map[string]any{"uid": cronNewUID(t, f.session), "name": "Invalid secret", "definition": definition}).IsError)
	require.Empty(t, cronOK(t, f.session, "cron_jobs", map[string]any{})["jobs"])

}
func TestCronReadonlyAndIssueScopedCredentials(t *testing.T) {
	f := newCronFixture(t)
	readonly := daemon.NewServer(httpd.Config{DB: f.store, InsecureReadonly: true})
	t.Cleanup(func() { require.NoError(t, readonly.Close()) })
	httpServer := httptest.NewServer(readonly.Handler())
	t.Cleanup(httpServer.Close)
	client, err := kataclient.NewWithHTTPClient(httpServer.URL, httpServer.Client())
	require.NoError(t, err)
	s := connectTestServerWithOptions(t, Options{Client: client, ProjectID: f.project.ID, ProjectName: f.project.Name, Actor: "example-agent", Version: "test"})
	cronOK(t, s, "cron_capabilities", map[string]any{})
	require.True(t, cronCall(t, s, "cron_job_create", map[string]any{"uid": cronNewUID(t, s), "name": "Denied", "definition": cronDefinition()}).IsError)
	parent, _, err := f.store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: f.project.ID, Title: "Scoped root", Author: "example-agent"})
	require.NoError(t, err)
	expires := time.Now().UTC().Add(time.Hour)
	scopedToken := strings.Repeat("t", 32)
	_, _, err = f.store.CreateAPIToken(t.Context(), db.CreateAPITokenParams{PlaintextToken: scopedToken, Actor: "example-agent", AdminActor: db.BootstrapActor, ExpiresAt: &expires, Scope: &db.APITokenScope{Kind: db.APITokenScopeIssueSubtree, ProjectUID: f.project.UID, RootIssueUID: parent.UID}})
	require.NoError(t, err)
	authenticated := daemon.NewServer(httpd.Config{DB: f.store, Auth: config.AuthConfig{Token: "fixture-bootstrap-token", RequireTokenIdentity: true}})
	t.Cleanup(func() { require.NoError(t, authenticated.Close()) })
	tokenServer := httptest.NewServer(authenticated.Handler())
	t.Cleanup(tokenServer.Close)
	scopedClient, err := kataclient.NewWithHTTPClient(tokenServer.URL, tokenServer.Client(), kataclient.WithRequestEditor(func(_ context.Context, r *http.Request) error {
		r.Header.Set("Authorization", "Bearer "+scopedToken)
		return nil
	}))
	require.NoError(t, err)
	scoped := connectTestServerWithOptions(t, Options{Client: scopedClient, ProjectID: f.project.ID, ProjectName: f.project.Name, Actor: "example-agent", Version: "test"})
	for _, tc := range []struct {
		name      string
		arguments map[string]any
	}{
		{"cron_capabilities", map[string]any{}},
		{"cron_job_history", map[string]any{"uid": cronNewUID(t, scoped)}},
		{"cron_job_create", map[string]any{"uid": cronNewUID(t, scoped), "name": "Denied", "definition": cronDefinition()}},
	} {
		denied := cronCall(t, scoped, tc.name, tc.arguments)
		require.True(t, denied.IsError)
		require.Contains(t, string(mustJSON(t, denied)), "scoped_operation_forbidden")
	}
	require.Empty(t, cronOK(t, f.session, "cron_jobs", map[string]any{})["jobs"])
}

func TestCronJobInputs(t *testing.T) {
	f := newCronFixture(t)
	id := cronNewUID(t, f.session)
	definition := cronDefinition()
	definition["options"] = map[string]any{"inputs": map[string]any{"empty_default": map[string]any{"type": "string", "default": ""}, "empty_fixed": map[string]any{"type": "string"}, "number": map[string]any{"type": "int", "default": 4}, "flag": map[string]any{"type": "bool", "default": true}, "unset": map[string]any{"type": "string"}}, "input_values": map[string]any{"empty_fixed": ""}}
	cronRecord(t, f.session, "cron_job_create", map[string]any{"uid": id, "name": "Fixture", "definition": definition}, "job")
	result := cronOK(t, f.session, "cron_job_inputs", map[string]any{"uid": id})
	require.Equal(t, id, result["job_uid"])
	require.Equal(t, "job", result["declared_by"])
	inputs := result["inputs"].([]any)
	require.Equal(t, "", inputs[0].(map[string]any)["value"])
	require.Equal(t, "", inputs[1].(map[string]any)["value"])
	require.Equal(t, true, inputs[2].(map[string]any)["value"])
	require.Equal(t, json.Number("4"), inputs[3].(map[string]any)["value"])
	require.NotContains(t, inputs[4].(map[string]any), "value")
}

func TestCronJobInputsRequiresDaemonVersion(t *testing.T) {
	_, wrapped, session, _, _, _, _ := mcpFixedScopeFixture(t)
	wrapped.requestsMu.Lock()
	wrapped.healthAPIVersion = "0.75.0"
	wrapped.requestsMu.Unlock()
	result := cronCall(t, session, "cron_job_inputs", map[string]any{"uid": "01J00000000000000000000010"})
	require.True(t, result.IsError)
	require.Contains(t, string(mustJSON(t, result)), "requires daemon API 0.76.0 or newer")
}

func TestCronFederatedAuthors(t *testing.T) {
	f := newCronFixture(t)
	const actor = "Ana [member:11111111-1111-4111-8111-111111111111; enrollment:11111111-1111-4111-8111-111111111111]"
	s := connectTestServerWithOptions(t, Options{Client: f.client, ProjectID: f.project.ID, ProjectName: f.project.Name, Actor: actor, Version: "test"})
	assertResult := func(out map[string]any, key, field string) map[string]any {
		t.Helper()
		record := out[key].(map[string]any)
		require.Equal(t, "Ana", record[field])
		if events, ok := out["events"].([]any); ok {
			for _, event := range events {
				require.Equal(t, "Ana", event.(map[string]any)["actor"])
			}
		}
		return record
	}
	for _, kind := range []string{"job", "workflow"} {
		definition := cronDefinition()
		if kind == "workflow" {
			definition = cronWorkflowDefinition()
		}
		id := cronNewUID(t, s)
		args := map[string]any{"uid": id, "name": "Fixture", "definition": definition}
		record := assertResult(cronOK(t, s, "cron_"+kind+"_create", args), kind, "author")
		assertResult(cronOK(t, s, "cron_"+kind, map[string]any{"uid": id}), kind, "author")
		list := cronOK(t, s, "cron_"+kind+"s", map[string]any{})[kind+"s"].([]any)
		require.Len(t, list, 1)
		require.Equal(t, "Ana", list[0].(map[string]any)["author"])
		if kind == "job" {
			stored, err := f.client.ShowCronJob(t.Context(), &generated.ShowCronJobRequestOptions{PathParams: &generated.ShowCronJobPath{ProjectID: f.project.ID, CronUID: id}})
			require.NoError(t, err)
			require.Equal(t, actor, stored.Job.Author)
			runID := cronNewUID(t, s)
			observe := cronObservation(runID, record)
			observe["definition_event_uid"] = record["definition_event_uid"]
			assertResult(cronOK(t, s, "cron_run_observe", observe), "run", "actor")
			assertResult(cronOK(t, s, "cron_run", map[string]any{"uid": runID}), "run", "actor")
			runs := cronOK(t, s, "cron_runs", map[string]any{})["runs"].([]any)
			require.Len(t, runs, 1)
			require.Equal(t, "Ana", runs[0].(map[string]any)["actor"])
			raw, err := f.store.CronRun(t.Context(), f.project.ID, runID)
			require.NoError(t, err)
			require.Equal(t, actor, raw.Actor)
		} else {
			stored, err := f.client.ShowCronWorkflow(t.Context(), &generated.ShowCronWorkflowRequestOptions{PathParams: &generated.ShowCronWorkflowPath{ProjectID: f.project.ID, CronUID: id}})
			require.NoError(t, err)
			require.Equal(t, actor, stored.Workflow.Author)
		}
	}
	runtimeID := cronNewUID(t, s)
	runtimeActor := actor
	_, err := f.client.BeatCronRuntime(t.Context(), &generated.BeatCronRuntimeRequestOptions{
		PathParams: &generated.BeatCronRuntimePath{ProjectID: f.project.ID, RuntimeUID: runtimeID},
		Body:       &generated.BeatCronRuntimeBody{Actor: &runtimeActor, Label: "example-worker", Adapter: "example"},
	})
	require.NoError(t, err)
	runtimes := cronOK(t, s, "cron_runtimes", map[string]any{})["runtimes"].([]any)
	require.Len(t, runtimes, 1)
	require.Equal(t, "Ana", runtimes[0].(map[string]any)["actor"])
	stored, err := f.client.ListCronRuntimes(t.Context(), &generated.ListCronRuntimesRequestOptions{PathParams: &generated.ListCronRuntimesPath{ProjectID: f.project.ID}})
	require.NoError(t, err)
	require.Len(t, stored.Runtimes, 1)
	require.Equal(t, actor, stored.Runtimes[0].Actor)
}

func TestCronJobDispatchRoute(t *testing.T) {
	const id = "01ARZ3NDEKTSV4RRFFQ69G5FAV"
	for _, tc := range []struct {
		name     string
		observed bool
	}{
		{name: "unobserved"},
		{name: "observed", observed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			payload := map[string]any{
				"observing_since": "2026-11-10T10:00:00Z", "job_uid": id, "evaluated_at": "2026-11-10T12:00:00Z",
				"gate": map[string]any{"reason": "schedule_invalid", "detail": "The recurring definition or schedule is invalid."},
				"last": nil, "last_non_idle": nil,
			}
			if tc.observed {
				payload["last"] = map[string]any{
					"at": "2026-11-10T11:00:00Z", "definition_event_uid": "01ARZ3NDEKTSV4RRFFQ69G5FAW",
					"reason": "skipped", "delivered": 0, "more": false,
				}
				payload["last_non_idle"] = payload["last"]
			}
			var calls, healthCalls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.URL.Path == "/api/v1/health" {
					healthCalls.Add(1)
					writeJSON(w, map[string]any{"ok": true, "api_schema_version": api.CronDispatchAPIMinVersion})
					return
				}
				calls.Add(1)
				assert.Equal(t, http.MethodGet, r.Method)
				assert.Equal(t, "/api/v1/projects/42/cron/jobs/"+id+"/dispatch", r.URL.Path)
				writeJSON(w, payload)
			}))
			t.Cleanup(server.Close)
			client, err := kataclient.NewWithHTTPClient(server.URL, server.Client())
			require.NoError(t, err)
			s := connectTestServerWithOptions(t, Options{Client: client, ProjectID: 42, ProjectName: "spoke-project", Actor: "example-agent", Version: "test"})
			result := cronCall(t, s, "cron_job_dispatch", map[string]any{"uid": "  " + strings.ToLower(id) + "  "})
			require.False(t, result.IsError, "%s", mustJSON(t, result))
			want, err := json.Marshal(payload)
			require.NoError(t, err)
			require.JSONEq(t, string(want), result.Content[0].(*sdkmcp.TextContent).Text)
			require.JSONEq(t, string(want), string(mustJSON(t, result.StructuredContent)))
			require.EqualValues(t, 1, calls.Load())
			require.EqualValues(t, 1, healthCalls.Load())
			if tc.observed {
				tools, err := s.ListTools(t.Context(), nil)
				require.NoError(t, err)
				var dispatchTool *sdkmcp.Tool
				for _, tool := range tools.Tools {
					if tool.Name == "kata_cron_job_dispatch" {
						dispatchTool = tool
						break
					}
				}
				require.NotNil(t, dispatchTool)
				var schema jsonschema.Schema
				require.NoError(t, json.Unmarshal(mustJSON(t, dispatchTool.OutputSchema), &schema))
				require.Equal(t, "object", schema.Type)
				require.Contains(t, schema.Required, "last")
				require.Contains(t, schema.Required, "last_non_idle")
				resolved, err := schema.Resolve(nil)
				require.NoError(t, err)
				// The schema validator expects native JSON numbers, not json.Number.
				var instance any
				require.NoError(t, json.Unmarshal(mustJSON(t, result.StructuredContent), &instance))
				require.NoError(t, resolved.Validate(instance))
			}
		})
	}

	t.Run("old-daemon", func(t *testing.T) {
		var calls, healthCalls atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/v1/health" {
				healthCalls.Add(1)
				w.Header().Set("Content-Type", "application/json")
				writeJSON(w, map[string]any{"ok": true, "api_schema_version": "0.117.0"})
				return
			}
			calls.Add(1)
			http.NotFound(w, r)
		}))
		t.Cleanup(server.Close)
		client, err := kataclient.NewWithHTTPClient(server.URL, server.Client())
		require.NoError(t, err)
		s := connectTestServerWithOptions(t, Options{Client: client, ProjectID: 42, ProjectName: "spoke-project", Actor: "example-agent", Version: "test"})
		result := cronCall(t, s, "cron_job_dispatch", map[string]any{"uid": "  " + strings.ToLower(id) + "  "})
		require.True(t, result.IsError)
		require.Contains(t, result.Content[0].(*sdkmcp.TextContent).Text, "requires daemon API "+api.CronDispatchAPIMinVersion+" or newer")
		require.Zero(t, calls.Load(), "older daemons must not receive the unsupported route")
		require.EqualValues(t, 1, healthCalls.Load())
	})

	t.Run("invalid identity and scope", func(t *testing.T) {
		var calls atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			calls.Add(1)
			http.Error(w, "unexpected request", http.StatusInternalServerError)
		}))
		t.Cleanup(server.Close)
		client, err := kataclient.NewWithHTTPClient(server.URL, server.Client())
		require.NoError(t, err)
		s := connectTestServerWithOptions(t, Options{Client: client, ProjectID: 42, ProjectName: "spoke-project", Actor: "example-agent", Version: "test"})
		invalid := cronCall(t, s, "cron_job_dispatch", map[string]any{"uid": "short"})
		require.True(t, invalid.IsError)
		require.Contains(t, invalid.Content[0].(*sdkmcp.TextContent).Text, "cron UID must be a full ULID")
		require.True(t, cronCall(t, s, "cron_job_dispatch", map[string]any{"uid": id, "project": "outside-project"}).IsError)
		require.Zero(t, calls.Load(), "validate identity and scope before any health or dispatch request")
	})
}

func TestCronJobEnabledTools(t *testing.T) {
	f := newCronFixture(t)
	id := cronNewUID(t, f.session)
	job := cronRecord(t, f.session, "cron_job_create", map[string]any{"uid": id, "name": "Inspect", "definition": cronDefinition()}, "job")
	// A malformed supplied revision must never become an unconditional action.
	rejected := cronCall(t, f.session, "cron_job_resume", map[string]any{"uid": id, "expected_event_uid": " \t"})
	require.True(t, rejected.IsError)
	require.Contains(t, string(mustJSON(t, rejected)), "expected_event_uid")
	current, err := f.store.CronJob(t.Context(), f.project.ID, id)
	require.NoError(t, err)
	require.Equal(t, job["definition_event_uid"], current.DefinitionEventUID)
	// These booleans prove each tool chooses its matching generated operation.
	resumed := cronRecord(t, f.session, "cron_job_resume", map[string]any{"uid": id}, "job")
	require.Equal(t, true, resumed["definition"].(map[string]any)["enabled"])
	require.True(t, cronCall(t, f.session, "cron_job_pause", map[string]any{"uid": id, "expected_event_uid": job["definition_event_uid"]}).IsError)
	paused := cronRecord(t, f.session, "cron_job_pause", map[string]any{"uid": id, "expected_event_uid": resumed["definition_event_uid"]}, "job")
	require.Equal(t, false, paused["definition"].(map[string]any)["enabled"])
	cronOK(t, f.session, "cron_job_pause", map[string]any{"uid": id, "expected_event_uid": ""})
}

func TestCronProjectPauseTools(t *testing.T) {
	f := newCronFixture(t)
	paused := cronOK(t, f.session, "cron_project_pause", map[string]any{"reason": "Maintenance"})
	require.Equal(t, true, paused["changed"])
	state := paused["project_pause"].(map[string]any)
	require.Equal(t, "example-agent", state["paused_by"])
	require.Equal(t, "Maintenance", state["reason"])
	resumed := cronOK(t, f.session, "cron_project_resume", map[string]any{})
	require.Equal(t, true, resumed["changed"])
	require.Nil(t, resumed["project_pause"])
}

func TestCronJobsOlderDaemonOmitsLastRuns(t *testing.T) {
	f := newCronFixture(t)
	id := cronNewUID(t, f.session)
	cronRecord(t, f.session, "cron_job_create", map[string]any{"uid": id, "name": "Fixture", "definition": cronDefinition()}, "job")
	current := cronOK(t, f.session, "cron_job", map[string]any{"uid": id})
	require.Contains(t, current, "last_run")
	require.Nil(t, current["last_run"])
	require.Contains(t, cronOK(t, f.session, "cron_jobs", map[string]any{}), "last_runs")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		recorder := httptest.NewRecorder()
		f.handler.ServeHTTP(recorder, r)
		maps.Copy(w.Header(), recorder.Header())
		path := r.URL.Path
		jobs := fmt.Sprintf("/api/v1/projects/%d/cron/jobs", f.project.ID)
		if path != "/api/v1/health" && path != jobs && path != jobs+"/"+id && path != "/api/v1/cron/jobs" {
			w.WriteHeader(recorder.Code)
			_, _ = w.Write(recorder.Body.Bytes())
			return
		}
		var body map[string]any
		if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if path == "/api/v1/health" {
			body["api_schema_version"] = "0.116.0"
		} else {
			delete(body, "last_run")
			delete(body, "last_runs")
		}
		encoded, err := json.Marshal(body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Del("Content-Length")
		w.WriteHeader(recorder.Code)
		_, _ = w.Write(encoded)
	}))
	t.Cleanup(server.Close)
	client, err := kataclient.NewWithHTTPClient(server.URL, server.Client())
	require.NoError(t, err)
	bound := connectTestServerWithOptions(t, Options{Client: client, ProjectID: f.project.ID, ProjectName: f.project.Name, Actor: "worker", Version: "test"})
	shown := cronOK(t, bound, "cron_job", map[string]any{"uid": id})
	assert.NotContains(t, shown, "last_run")
	listed := cronOK(t, bound, "cron_jobs", map[string]any{})
	assert.NotContains(t, listed, "last_runs")
	fleet := connectTestServerWithOptions(t, Options{Client: client, Scope: NewAllScope(), Actor: "worker", Version: "test"})
	fleetListed := cronOK(t, fleet, "cron_jobs", map[string]any{})
	assert.NotContains(t, fleetListed, "last_runs")
}

func TestCronJobDeliveryExposed(t *testing.T) {
	f := newCronFixture(t)
	parent, _, err := f.store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: f.project.ID, Title: "Recurring parent", Author: "example-agent"})
	require.NoError(t, err)
	id := cronNewUID(t, f.session)
	def := map[string]any{
		"version": 1, "kind": "job", "enabled": true,
		"trigger": map[string]any{"kind": "interval", "interval_seconds": 7200},
		"action":  map[string]any{"kind": "notify", "recipient": "current-owner-or-author"},
		"issue":   map[string]any{"kind": "per-run", "parent_uid": parent.UID, "title": "Recurring check"},
		"overlap": "allow", "catchup": "latest",
	}
	cronRecord(t, f.session, "cron_job_create", map[string]any{"uid": id, "name": "Recurring check", "definition": def}, "job")
	shown := cronRecord(t, f.session, "cron_job", map[string]any{"uid": id}, "job")
	require.NotNil(t, shown["delivery"])
	listed := cronOK(t, f.session, "cron_jobs", map[string]any{})
	jobs := listed["jobs"].([]any)
	require.Len(t, jobs, 1)
	require.NotNil(t, jobs[0].(map[string]any)["delivery"])
}
