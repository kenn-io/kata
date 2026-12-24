package mcpserver

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
	kataclient "go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"
)

func TestDigestActorFiltersRoundTripAndAuditActorDisplay(t *testing.T) {
	f := newCronFixture(t)
	const first = "Ana [member:11111111-1111-4111-8111-111111111111; enrollment:11111111-1111-4111-8111-111111111111]"
	const second = "Ana [member:11111111-1111-4111-8111-111111111111; enrollment:22222222-2222-4222-8222-222222222222]"
	for _, actor := range []string{first, second, "Ana", "Bob"} {
		issue, _, err := f.store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: f.project.ID, Title: actor, Author: actor})
		require.NoError(t, err)
		if actor == first {
			_, _, _, err = f.store.CloseIssue(t.Context(), issue.ID, "done", actor, "Completed", nil)
			require.NoError(t, err)
		}
	}
	audit := callWorkflowTool(t, f.session, "kata_audit_closes", map[string]any{"project": f.project.Name})["rows"].([]any)
	require.Len(t, audit, 1)
	require.Equal(t, "Ana", audit[0].(map[string]any)["actor"])
	require.Equal(t, first, audit[0].(map[string]any)["actor_filter"])
	args := map[string]any{"project": f.project.Name, "since": "2020-01-01T00:00:00Z"}
	result := callAdministrationTool(t, f.session, "kata_digest", args)
	digest := result["digests"].([]any)[0].(map[string]any)["digest"].(map[string]any)
	actors := digest["actors"].([]any)
	require.Len(t, actors, 2)
	ana := actors[0].(map[string]any)
	require.Equal(t, "Ana", ana["actor"])
	filters := ana["actor_filters"].([]any)
	require.ElementsMatch(t, []any{first, second, "Ana"}, filters)
	args["actors"] = filters
	filtered := callAdministrationTool(t, f.session, "kata_digest", args)["digests"].([]any)[0].(map[string]any)["digest"].(map[string]any)["actors"].([]any)
	require.Len(t, filtered, 1)
	require.Equal(t, ana, filtered[0])
}

func TestAdministrationToolsRoundTripAgainstDaemon(t *testing.T) {
	store, err := sqlitestore.Open(t.Context(), filepath.Join(t.TempDir(), "kata_db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	_, err = store.CreateProject(t.Context(), "initial-project")
	require.NoError(t, err)
	daemonServer := daemon.NewServer(httpd.Config{DB: store, StartedAt: time.Now().UTC()})
	t.Cleanup(func() { require.NoError(t, daemonServer.Close()) })
	httpServer := httptest.NewServer(daemonServer.Handler())
	t.Cleanup(httpServer.Close)
	client, err := kataclient.NewWithHTTPClient(httpServer.URL, httpServer.Client())
	require.NoError(t, err)
	session := connectTestServerWithOptions(t, Options{Client: client, Scope: NewAllScope(), EnableTokenAdmin: true, Actor: "example-agent", Version: "test-version"})

	created := callAdministrationTool(t, session, "kata_project_create", map[string]any{"name": "created-project"})
	require.Equal(t, "created-project", created["project"].(map[string]any)["name"])
	updated := callAdministrationTool(t, session, "kata_project_update", map[string]any{"project": "created-project", "action": "rename", "name": "renamed-project"})
	require.Equal(t, "renamed-project", updated["project"].(map[string]any)["name"])

	createRecurrence := map[string]any{
		"project": "renamed-project", "action": "create", "dtstart": "2026-09-01", "rrule": "FREQ=WEEKLY", "timezone": "UTC",
		"template": map[string]any{"title": "Weekly review", "owner": "example-agent"},
	}
	refused, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "kata_recurrence_update", Arguments: createRecurrence})
	require.NoError(t, err)
	require.True(t, refused.IsError)
	require.Contains(t, refused.Content[0].(*sdkmcp.TextContent).Text, "initial_issue_ref")
	require.Empty(t, callAdministrationTool(t, session, "kata_recurrences", map[string]any{"project": "renamed-project"})["recurrences"])

	first := callAdministrationTool(t, session, "kata_create", map[string]any{"project": "renamed-project", "title": "Weekly review", "idempotency_key": "first-review"})
	createRecurrence["initial_issue_ref"] = first["issue"].(map[string]any)["ref"]
	recurrence := callAdministrationTool(t, session, "kata_recurrence_update", createRecurrence)["recurrence"].(map[string]any)
	uid := recurrence["uid"].(string)
	require.Equal(t, "example-agent", recurrence["template_owner"])
	cleared := callAdministrationTool(t, session, "kata_recurrence_update", map[string]any{
		"project": "renamed-project", "action": "patch", "uid": uid, "revision": recurrence["revision"],
		"template_patch": map[string]any{"clear_owner": true},
	})["recurrence"].(map[string]any)
	require.NotContains(t, cleared, "template_owner", "template_patch clear_owner must reach the daemon")
	listed := callAdministrationTool(t, session, "kata_recurrences", map[string]any{"project": "renamed-project"})
	require.Len(t, listed["recurrences"], 1)
	callAdministrationTool(t, session, "kata_recurrence_delete", map[string]any{"project": "renamed-project", "uid": uid, "revision": cleared["revision"]})

	now := time.Now().UTC().Format(time.RFC3339)
	imported := callAdministrationTool(t, session, "kata_import_issues", map[string]any{
		"project": "renamed-project", "source": "example-source", "items": []any{map[string]any{
			"external_id": "example-1", "title": "Imported task", "author": "example-agent", "status": "open", "created_at": now, "updated_at": now,
		}},
	})
	require.Equal(t, json.Number("1"), imported["result"].(map[string]any)["created"])

	digest := callAdministrationTool(t, session, "kata_digest", map[string]any{"project": "renamed-project", "since": time.Now().Add(-24 * time.Hour).UTC().Format(time.RFC3339)})
	require.NotEmpty(t, digest["digests"])
	events := callAdministrationTool(t, session, "kata_events", map[string]any{"project": "renamed-project", "mode": "poll", "after": 0, "limit": 100})
	require.NotEmpty(t, events["events"])
	system := callAdministrationTool(t, session, "kata_system", map[string]any{})
	require.NotEmpty(t, system["instance_uid"])
	require.NotContains(t, system, "db_path")
	// Enrollment credentials are minted through the CLI/daemon, never MCP.
	renamed, err := store.ProjectByName(t.Context(), "renamed-project")
	require.NoError(t, err)
	actor := "example-agent"
	_, err = client.EnableProjectFederation(t.Context(), &generated.EnableProjectFederationRequestOptions{
		PathParams: &generated.EnableProjectFederationPath{ProjectID: renamed.ID},
		Body:       &generated.EnableProjectFederationBody{Actor: &actor},
	})
	require.NoError(t, err)
	enrolled, err := client.CreateFederationEnrollment(t.Context(), &generated.CreateFederationEnrollmentRequestOptions{Body: &generated.CreateFederationEnrollmentBody{
		Actor: &actor, ProjectID: renamed.ID,
		SpokeInstanceUID: system["instance_uid"].(string), Capabilities: "pull",
	}})
	require.NoError(t, err)
	enrollmentID := enrolled.ID
	spokeUID := system["instance_uid"].(string)
	named := callAdministrationTool(t, session, "kata_federation_spoke_name", map[string]any{"spoke_instance_uid": spokeUID, "name": "laptop"})
	require.Equal(t, "laptop", named["spoke_name"])
	federation := callAdministrationTool(t, session, "kata_federation_status", map[string]any{})
	require.NotEmpty(t, federation["enrollments"])
	require.NotContains(t, federation["enrollments"].([]any)[0].(map[string]any), "token")
	require.Equal(t, "laptop", federation["enrollments"].([]any)[0].(map[string]any)["spoke_name"])
	callAdministrationTool(t, session, "kata_federation_spoke_name", map[string]any{"spoke_instance_uid": spokeUID, "clear": true})
	federation = callAdministrationTool(t, session, "kata_federation_status", map[string]any{})
	require.NotContains(t, federation["enrollments"].([]any)[0].(map[string]any), "spoke_name")
	callAdministrationTool(t, session, "kata_federation_enrollment_revoke", map[string]any{"id": enrollmentID})
	token := callAdministrationTool(t, session, "kata_token_create", map[string]any{"token_actor": "automation-agent", "name": "automation"})
	require.NotEmpty(t, token["token"])
	tokenID := token["record"].(map[string]any)["id"]
	_, _, err = store.CreateAPIToken(t.Context(), db.CreateAPITokenParams{
		PlaintextToken: "viewer-token", Actor: "viewer", AdminActor: db.BootstrapActor, Access: db.APITokenAccessRead,
	})
	require.NoError(t, err)
	tokens := callAdministrationTool(t, session, "kata_tokens", map[string]any{})
	require.Len(t, tokens["tokens"], 2)
	access := map[string]any{}
	for _, record := range tokens["tokens"].([]any) {
		require.NotContains(t, record.(map[string]any), "token")
		access[record.(map[string]any)["actor"].(string)] = record.(map[string]any)["access"]
	}
	require.Equal(t, map[string]any{"automation-agent": "write", "viewer": "read"}, access)
	callAdministrationTool(t, session, "kata_token_revoke", map[string]any{"id": tokenID})
	callAdministrationTool(t, session, "kata_project_create", map[string]any{"name": "lifecycle-project"})
	callAdministrationTool(t, session, "kata_project_remove", map[string]any{"project": "lifecycle-project"})
	callAdministrationTool(t, session, "kata_project_restore", map[string]any{"project": "lifecycle-project"})
	callAdministrationTool(t, session, "kata_project_remove", map[string]any{"project": "lifecycle-project"})
	purged := callAdministrationTool(t, session, "kata_project_purge", map[string]any{"project": "lifecycle-project", "confirm": "PURGE lifecycle-project"})
	require.Equal(t, true, purged["purged"])
}

func TestProjectUpdateActionsReturnCompleteProjectSummary(t *testing.T) {
	store, err := sqlitestore.Open(t.Context(), filepath.Join(t.TempDir(), "kata_db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	project, err := store.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	alias, err := store.AttachAlias(t.Context(), project.ID, "host-a.example/repository", "git")
	require.NoError(t, err)

	daemonServer := daemon.NewServer(httpd.Config{DB: store, StartedAt: time.Now().UTC()})
	t.Cleanup(func() { require.NoError(t, daemonServer.Close()) })
	httpServer := httptest.NewServer(daemonServer.Handler())
	t.Cleanup(httpServer.Close)
	client, err := kataclient.NewWithHTTPClient(httpServer.URL, httpServer.Client())
	require.NoError(t, err)
	session := connectTestServerWithOptions(t, Options{
		Client: client, Scope: NewAllScope(), Actor: "example-agent", Version: "test-version",
	})

	requireCompleteProject := func(output map[string]any) {
		t.Helper()
		summary := output["project"].(map[string]any)
		require.Equal(t, json.Number(strconv.FormatInt(project.ID, 10)), summary["id"])
		require.Equal(t, project.UID, summary["uid"])
		require.Equal(t, project.Name, summary["name"])
		require.Equal(t, json.Number(strconv.FormatInt(project.Revision, 10)), summary["revision"])
		require.Equal(t, formatTime(project.CreatedAt), summary["created_at"])
		require.Equal(t, false, summary["archived"])
	}

	rewritten := callAdministrationTool(t, session, "kata_project_update", map[string]any{
		"project": project.Name, "action": "rewrite_author", "from": "user-a", "to": "user-b",
	})
	requireCompleteProject(rewritten)

	detached := callAdministrationTool(t, session, "kata_project_update", map[string]any{
		"project": project.Name, "action": "detach_alias", "alias_id": alias.ID, "force": true,
	})
	requireCompleteProject(detached)
}

func TestProjectUpdateDetachAliasReturnsArchivedProjectSummary(t *testing.T) {
	store, err := sqlitestore.Open(t.Context(), filepath.Join(t.TempDir(), "kata_db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	project, err := store.CreateProject(t.Context(), "archived-project")
	require.NoError(t, err)
	archived, _, err := store.RemoveProject(t.Context(), db.RemoveProjectParams{
		ProjectID: project.ID, Actor: "example-agent",
	})
	require.NoError(t, err)
	alias, err := store.AttachAlias(t.Context(), project.ID, "host-a.example/archived-repository", "git")
	require.NoError(t, err)

	daemonServer := daemon.NewServer(httpd.Config{DB: store, StartedAt: time.Now().UTC()})
	t.Cleanup(func() { require.NoError(t, daemonServer.Close()) })
	httpServer := httptest.NewServer(daemonServer.Handler())
	t.Cleanup(httpServer.Close)
	client, err := kataclient.NewWithHTTPClient(httpServer.URL, httpServer.Client())
	require.NoError(t, err)
	session := connectTestServerWithOptions(t, Options{
		Client: client, Scope: NewAllScope(), Actor: "example-agent", Version: "test-version",
	})

	detached := callAdministrationTool(t, session, "kata_project_update", map[string]any{
		"project": archived.Name, "action": "detach_alias", "alias_id": alias.ID, "force": true,
	})
	summary := detached["project"].(map[string]any)
	require.Equal(t, json.Number(strconv.FormatInt(archived.ID, 10)), summary["id"])
	require.Equal(t, archived.UID, summary["uid"])
	require.Equal(t, archived.Name, summary["name"])
	require.Equal(t, json.Number(strconv.FormatInt(archived.Revision, 10)), summary["revision"])
	require.Equal(t, formatTime(archived.CreatedAt), summary["created_at"])
	require.Equal(t, true, summary["archived"])
	require.Equal(t, formatTime(*archived.DeletedAt), summary["deleted_at"])
}

func TestProjectUpdateDoesNotReadProjectAfterMutationCommit(t *testing.T) {
	for _, action := range []string{"rewrite_author", "detach_alias"} {
		t.Run(action, func(t *testing.T) {
			store, err := sqlitestore.Open(t.Context(), filepath.Join(t.TempDir(), "kata_db"))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, store.Close()) })
			project, err := store.CreateProject(t.Context(), "example-project")
			require.NoError(t, err)
			issue, _, err := store.CreateIssue(t.Context(), db.CreateIssueParams{
				ProjectID: project.ID, Title: "Example issue", Author: "user-a",
			})
			require.NoError(t, err)
			alias, err := store.AttachAlias(t.Context(), project.ID, "host-a.example/repository", "git")
			require.NoError(t, err)

			daemonServer := daemon.NewServer(httpd.Config{DB: store, StartedAt: time.Now().UTC()})
			t.Cleanup(func() { require.NoError(t, daemonServer.Close()) })
			var mutationCommitted atomic.Bool
			var postMutationReads atomic.Int32
			daemonHandler := daemonServer.Handler()
			httpServer := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				if mutationCommitted.Load() && request.Method == http.MethodGet && request.URL.Path == "/api/v1/projects" {
					postMutationReads.Add(1)
					http.Error(writer, "project catalog unavailable", http.StatusInternalServerError)
					return
				}
				daemonHandler.ServeHTTP(writer, request)
				if request.Method == http.MethodPost || request.Method == http.MethodDelete {
					mutationCommitted.Store(true)
				}
			}))
			t.Cleanup(httpServer.Close)
			client, err := kataclient.NewWithHTTPClient(httpServer.URL, httpServer.Client())
			require.NoError(t, err)
			session := connectTestServerWithOptions(t, Options{
				Client: client, Scope: NewAllScope(), Actor: "example-agent", Version: "test-version",
			})

			arguments := map[string]any{"project": project.Name, "action": action}
			if action == "rewrite_author" {
				arguments["from"] = "user-a"
				arguments["to"] = "user-b"
			} else {
				arguments["alias_id"] = alias.ID
				arguments["force"] = true
			}
			output := callAdministrationTool(t, session, "kata_project_update", arguments)
			require.True(t, mutationCommitted.Load())
			require.Zero(t, postMutationReads.Load())
			summary := output["project"].(map[string]any)
			require.Equal(t, json.Number(strconv.FormatInt(project.ID, 10)), summary["id"])
			require.Equal(t, project.UID, summary["uid"])
			require.Equal(t, json.Number(strconv.FormatInt(project.Revision, 10)), summary["revision"])
			require.Equal(t, formatTime(project.CreatedAt), summary["created_at"])
			if action == "rewrite_author" {
				require.Equal(t, true, output["changed"])
				updated, showErr := store.IssueByID(t.Context(), issue.ID)
				require.NoError(t, showErr)
				require.Equal(t, "user-b", updated.Author)
			} else {
				_, aliasErr := store.AliasByID(t.Context(), alias.ID)
				require.ErrorIs(t, aliasErr, db.ErrNotFound)
			}
		})
	}
}

func callAdministrationTool(t *testing.T, session *sdkmcp.ClientSession, name string, arguments map[string]any) map[string]any {
	t.Helper()
	result, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: name, Arguments: arguments})
	require.NoError(t, err)
	require.False(t, result.IsError, "%s: %s", name, mustJSON(t, result))
	return result.StructuredContent.(map[string]any)
}
