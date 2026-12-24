package mcpserver

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
	"go.kenn.io/kata/internal/notification"
	kataclient "go.kenn.io/kata/pkg/client"
)

func TestNewSectionLoadersRegisterOnlyTheirTools(t *testing.T) {
	for _, test := range []struct {
		name, loader, section string
		tools                 []string
		events                bool
	}{
		{"coordination", "kata_load_coordination", "coordination", []string{"kata_assign", "kata_inbox", "kata_notify", "kata_status", "kata_unassign"}, false},
		{"coordination-events", "kata_load_coordination", "coordination", []string{"kata_assign", "kata_event_subscriptions", "kata_inbox", "kata_notify", "kata_status", "kata_unassign"}, true},
		{"docs", "kata_load_docs", "docs", []string{"kata_read_doc", "kata_search_docs"}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			session := connectRawTestServerWithOptions(t, Options{
				Client: inertTestClient(t), ProjectID: 42, ProjectName: "spoke-project",
				Actor: "example-agent", Version: "test-version", Events: test.events,
			})
			result, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: test.loader, Arguments: map[string]any{}})
			require.NoError(t, err)
			require.False(t, result.IsError)
			var output ToolSectionOutput
			require.NoError(t, json.Unmarshal(mustJSON(t, result.StructuredContent), &output))
			require.Equal(t, ToolSectionOutput{Section: test.section, Available: true, Loaded: true, Tools: test.tools}, output)

			listed, err := session.ListTools(t.Context(), nil)
			require.NoError(t, err)
			want := append(append([]string(nil), sectionLoaderNames...), append([]string{"kata_search_tools", "kata_skills"}, test.tools...)...)
			sort.Strings(want)
			require.Equal(t, want, toolNames(listed.Tools))
		})
	}
}

func newCoordinationSession(t *testing.T) (*sdkmcp.ClientSession, *sqlitestore.Store) {
	t.Helper()
	store, err := sqlitestore.Open(t.Context(), filepath.Join(t.TempDir(), "kata_db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	project, err := store.CreateProject(t.Context(), "spoke-project")
	require.NoError(t, err)
	_, err = store.CreateProject(t.Context(), "other-project")
	require.NoError(t, err)
	daemonServer := daemon.NewServer(httpd.Config{DB: store, StartedAt: time.Now().UTC()})
	t.Cleanup(func() { require.NoError(t, daemonServer.Close()) })
	httpServer := httptest.NewServer(daemonServer.Handler())
	t.Cleanup(httpServer.Close)
	client, err := kataclient.NewWithHTTPClient(httpServer.URL, httpServer.Client())
	require.NoError(t, err)
	session := connectTestServerWithOptions(t, Options{
		Client: client, ProjectID: project.ID, ProjectName: project.Name,
		Actor: "example-agent", Version: "test-version",
	})
	return session, store
}

type statusTestCredentials struct {
	config.FederationCredentialStore
	credential config.FederationCredential
}

func (c statusTestCredentials) FederationCredential(context.Context, string) (config.FederationCredential, bool, error) {
	return c.credential, true, nil
}

func TestStatusReportsHubTimedClaimActor(t *testing.T) {
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		require.NoError(t, json.NewEncoder(w).Encode(map[string]any{"held": false, "holder": map[string]any{}, "hub_now": time.Now().UTC(), "timed_claim_actor": "alice"}))
	}))
	t.Cleanup(hub.Close)
	store, err := sqlitestore.Open(t.Context(), filepath.Join(t.TempDir(), "kata_db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	project, err := store.CreateProject(t.Context(), "spoke-project")
	require.NoError(t, err)
	issue, _, err := store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "Claim work", Author: "bob"})
	require.NoError(t, err)
	_, err = store.UpsertFederationBinding(t.Context(), db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: hub.URL, HubProjectID: 42, HubProjectUID: "01HZNQ7VFPK1XGD8R5MABCD4AA", Actor: "charlie", Enabled: true, PushEnabled: true})
	require.NoError(t, err)
	credentials := statusTestCredentials{credential: config.FederationCredential{HubURL: hub.URL, HubProjectID: 42, Token: "test-token", Capabilities: "pull,push,claim"}}
	server := daemon.NewServer(httpd.Config{DB: store, FederationCredentials: credentials})
	t.Cleanup(func() { require.NoError(t, server.Close()) })
	httpServer := httptest.NewServer(server.Handler())
	t.Cleanup(httpServer.Close)
	client, err := kataclient.NewWithHTTPClient(httpServer.URL, httpServer.Client())
	require.NoError(t, err)
	session := connectTestServerWithOptions(t, Options{Client: client, ProjectID: project.ID, ProjectName: project.Name, Actor: "bob", Version: "test-version"})
	status := callAdministrationTool(t, session, "kata_status", map[string]any{"ref": issue.ShortID})
	require.Equal(t, "alice", status["timed_claim_actor"])
	require.Equal(t, "bob", status["actor"])
}

func callToolError(t *testing.T, session *sdkmcp.ClientSession, name string, arguments map[string]any) {
	t.Helper()
	result, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: name, Arguments: arguments})
	if err == nil {
		require.True(t, result.IsError, "%s: %s", name, mustJSON(t, result))
	}
}

func TestAssignWithRevisionRejectsStaleHandoff(t *testing.T) {
	session, store := newCoordinationSession(t)
	created := callAdministrationTool(t, session, "kata_create", map[string]any{"title": "Hand off review", "idempotency_key": "guarded-handoff"})
	issue := created["issue"].(map[string]any)
	ref := issue["ref"].(string)
	status := callAdministrationTool(t, session, "kata_status", map[string]any{"ref": ref})
	observedRevision := status["revision"]
	require.Equal(t, "unassigned", status["hold"])

	assigned := callAdministrationTool(t, session, "kata_assign", map[string]any{"ref": ref, "owner": "first-reviewer", "revision": observedRevision})
	require.Equal(t, true, assigned["changed"])
	assignedIssue := assigned["issue"].(map[string]any)
	require.Equal(t, "first-reviewer", assignedIssue["owner"])
	require.NotEqual(t, observedRevision, assignedIssue["revision"])

	eventQuery := db.EventsAfterParams{IssueUID: issue["uid"].(string), Limit: 10}
	events, err := store.EventsAfter(t.Context(), eventQuery)
	require.NoError(t, err)
	require.Len(t, events, 2)
	require.Equal(t, "issue.assigned", events[1].Type)
	require.Equal(t, "example-agent", events[1].Actor)

	result, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "kata_assign", Arguments: map[string]any{
		"ref": ref, "owner": "second-reviewer", "revision": observedRevision,
	}})
	require.NoError(t, err)
	require.True(t, result.IsError)
	require.Contains(t, result.Content[0].(*sdkmcp.TextContent).Text, "issue revision is")

	status = callAdministrationTool(t, session, "kata_status", map[string]any{"ref": ref})
	require.Equal(t, "first-reviewer", status["owner"])
	require.Equal(t, assignedIssue["revision"], status["revision"])
	afterConflict, err := store.EventsAfter(t.Context(), eventQuery)
	require.NoError(t, err)
	require.Equal(t, events, afterConflict)
}

func TestAssignRejectsNonpositiveRevision(t *testing.T) {
	session, _ := newCoordinationSession(t)
	created := callAdministrationTool(t, session, "kata_create", map[string]any{"title": "Hand off review", "idempotency_key": "invalid-handoff"})
	ref := created["issue"].(map[string]any)["ref"].(string)
	for _, revision := range []int{0, -1} {
		result, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "kata_assign", Arguments: map[string]any{
			"ref": ref, "owner": "reviewer-agent", "revision": revision,
		}})
		require.NoError(t, err)
		require.True(t, result.IsError, "revision %d", revision)
		require.Contains(t, result.Content[0].(*sdkmcp.TextContent).Text, "revision must be positive")
	}
	status := callAdministrationTool(t, session, "kata_status", map[string]any{"ref": ref})
	require.Equal(t, "unassigned", status["hold"])
}

func TestAssignStatusAndUnassignRoundTripAgainstDaemon(t *testing.T) {
	session, _ := newCoordinationSession(t)
	created := callAdministrationTool(t, session, "kata_create", map[string]any{"title": "Hand off review", "idempotency_key": "handoff-1"})
	ref := created["issue"].(map[string]any)["ref"].(string)

	status := callAdministrationTool(t, session, "kata_status", map[string]any{"ref": ref})
	require.Equal(t, "unassigned", status["hold"])
	require.Equal(t, "example-agent", status["actor"])
	require.Equal(t, "startup", status["actor_source"])
	require.Equal(t, "spoke-project#"+ref, status["qualified_ref"])

	assigned := callAdministrationTool(t, session, "kata_assign", map[string]any{"ref": ref, "owner": "reviewer-agent"})
	require.Equal(t, true, assigned["changed"])
	require.Equal(t, "reviewer-agent", assigned["issue"].(map[string]any)["owner"])
	status = callAdministrationTool(t, session, "kata_status", map[string]any{"ref": ref})
	require.Equal(t, "assigned", status["hold"])
	require.Equal(t, "reviewer-agent", status["owner"])

	callToolError(t, session, "kata_assign", map[string]any{"ref": ref, "owner": "   "})
	callToolError(t, session, "kata_unassign", map[string]any{"ref": ref, "expected_owner": "someone-else"})
	status = callAdministrationTool(t, session, "kata_status", map[string]any{"ref": ref})
	require.Equal(t, "reviewer-agent", status["owner"], "a failed guard must keep the owner")

	reassigned := callAdministrationTool(t, session, "kata_assign", map[string]any{"ref": ref, "owner": "next-reviewer"})
	require.Equal(t, true, reassigned["changed"])
	require.Equal(t, "next-reviewer", reassigned["issue"].(map[string]any)["owner"])

	cleared := callAdministrationTool(t, session, "kata_unassign", map[string]any{"ref": ref, "expected_owner": "next-reviewer"})
	require.Equal(t, true, cleared["changed"])
	require.NotContains(t, cleared["issue"].(map[string]any), "owner")
	status = callAdministrationTool(t, session, "kata_status", map[string]any{"ref": ref})
	require.Equal(t, "unassigned", status["hold"])

	outside, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{
		Name: "kata_status", Arguments: map[string]any{"ref": "other-project#abcd"},
	})
	require.NoError(t, err)
	require.True(t, outside.IsError)
	require.Contains(t, string(mustJSON(t, outside)), "outside the MCP startup scope")
}

func TestInboxReadsAttentionRequestsAgainstDaemon(t *testing.T) {
	session, _ := newCoordinationSession(t)
	key := notification.MetadataKey("reviewer-agent")
	actor := "Ana [member:11111111-1111-4111-8111-111111111111; enrollment:11111111-1111-4111-8111-111111111111]"
	requests := []map[string]any{
		{"from": actor, "message": "Please review", "kind": "reply"},
		{"from": "example-agent", "teammate": "planner", "message": "Second look", "broadcast": true},
		{"from": "", "message": "Malformed request"},
	}
	var linkedUID, linkedHandle string
	for i, value := range requests {
		created := callAdministrationTool(t, session, "kata_create", map[string]any{
			"title": "Attention issue " + string(rune('a'+i)), "idempotency_key": "attention-" + string(rune('a'+i)),
		})
		ref := created["issue"].(map[string]any)["ref"].(string)
		if i == 0 {
			comment := callAdministrationTool(t, session, "kata_comment", map[string]any{"ref": ref, "body": "Finding", "idempotency_key": "attention-finding"})
			linkedUID = comment["comment"].(map[string]any)["uid"].(string)
			linkedHandle = "c:" + strings.ToLower(linkedUID[len(linkedUID)-6:])
			value["re"] = linkedUID
			value["message"] = "latest: reply " + linkedHandle + " by " + actor + ": Please review"
		}
		callAdministrationTool(t, session, "kata_set_metadata", map[string]any{"ref": ref, "patch": map[string]any{key: value}})
	}
	quiet := callAdministrationTool(t, session, "kata_create", map[string]any{"title": "Quiet issue", "idempotency_key": "quiet"})
	blocker := quiet["issue"].(map[string]any)
	blocked := callAdministrationTool(t, session, "kata_create", map[string]any{"title": "Blocked issue", "idempotency_key": "blocked", "blocked_by": []any{blocker["ref"]}})
	notice, err := notification.MarshalSystem(notification.Unblocked, blocker["uid"].(string))
	require.NoError(t, err)
	callAdministrationTool(t, session, "kata_set_metadata", map[string]any{"ref": blocked["issue"].(map[string]any)["ref"], "patch": map[string]any{key: notice}})

	inbox := callAdministrationTool(t, session, "kata_inbox", map[string]any{"for": " reviewer-agent "})
	require.Equal(t, "reviewer-agent", inbox["recipient"])
	require.Equal(t, false, inbox["truncated"])
	listed := inbox["requests"].([]any)
	require.Len(t, listed, 2, "malformed and unrelated issues must not appear")
	messages := map[string]map[string]any{}
	for _, item := range listed {
		request := item.(map[string]any)
		messages[request["message"].(string)] = request
		if request["message"] == "Second look" {
			require.Equal(t, "example-agent", request["from"])
			require.Equal(t, "example-agent/planner", request["from_address"])
		} else {
			require.Equal(t, "Ana", request["from"])
			require.Equal(t, actor, request["from_address"])
		}
		require.NotEmpty(t, request["qualified_ref"])
	}
	require.Equal(t, "planner", messages["Second look"]["teammate"])
	replyMessage := "latest: reply " + linkedHandle + " by Ana: Please review"
	require.Contains(t, messages, replyMessage)
	require.Equal(t, linkedUID, messages[replyMessage]["re"])
	require.Equal(t, "reply", messages[replyMessage]["kind"])
	require.Equal(t, true, messages["Second look"]["broadcast"])
	require.NotContains(t, messages[replyMessage], "teammate")

	limited := callAdministrationTool(t, session, "kata_inbox", map[string]any{"for": "reviewer-agent", "limit": 1})
	require.Equal(t, true, limited["truncated"])
	require.LessOrEqual(t, len(limited["requests"].([]any)), 1)

	again := callAdministrationTool(t, session, "kata_inbox", map[string]any{"for": "reviewer-agent"})
	require.Len(t, again["requests"], 2, "reading must not clear requests")
	empty := callAdministrationTool(t, session, "kata_inbox", map[string]any{"for": "nobody"})
	require.Empty(t, empty["requests"])
	callToolError(t, session, "kata_inbox", map[string]any{"for": "   "})
}

func TestInboxPreservesStoredReplyMessage(t *testing.T) {
	session, _ := newCoordinationSession(t)
	created := callAdministrationTool(t, session, "kata_create", map[string]any{"title": "Reply", "idempotency_key": "stored-reply"})
	ref := created["issue"].(map[string]any)["ref"].(string)
	comment := callAdministrationTool(t, session, "kata_comment", map[string]any{"ref": ref, "body": "Finding", "idempotency_key": "stored-comment"})
	uid := comment["comment"].(map[string]any)["uid"].(string)
	callAdministrationTool(t, session, "kata_set_metadata", map[string]any{"ref": ref, "patch": map[string]any{notification.MetadataKey("reader"): map[string]any{"from": "sender", "message": "Stored message", "kind": "reply", "re": uid}}})
	inbox := callAdministrationTool(t, session, "kata_inbox", map[string]any{"for": "reader"})
	requests := inbox["requests"].([]any)
	require.Len(t, requests, 1)
	require.Equal(t, "Stored message", requests[0].(map[string]any)["message"])
	require.Equal(t, uid, requests[0].(map[string]any)["re"])
}

func TestProjectShowReturnsProjectAndAliasesAgainstDaemon(t *testing.T) {
	session, store := newCoordinationSession(t)
	project, err := store.ProjectByName(t.Context(), "spoke-project")
	require.NoError(t, err)
	_, err = store.AttachAlias(t.Context(), project.ID, "host-a.example/repository", "git")
	require.NoError(t, err)

	shown := callAdministrationTool(t, session, "kata_project_show", map[string]any{})
	require.Equal(t, "spoke-project", shown["project"].(map[string]any)["name"])
	aliases := shown["aliases"].([]any)
	require.Len(t, aliases, 1)
	require.Equal(t, "host-a.example/repository", aliases[0].(map[string]any)["identity"])
	require.Equal(t, "git", aliases[0].(map[string]any)["kind"])

	callToolError(t, session, "kata_project_show", map[string]any{"project": "other-project"})
}
