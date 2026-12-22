package daemon

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/danielgtaylor/huma/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
)

// Contract: a read-only token reaches no operation tagged Mutation in the host
// operation policy except the two named exceptions, so a write operation tagged
// with read capability fails here. MCP event subscription POSTs are tagged
// non-mutating (hostCapabilityRead) in host_operation_policy_tasks.go because
// they store only daemon-owned delivery state, so they are allowed without
// appearing in allowedMutations. A read-only token is refused only the reads
// that need administrator or federation authority, so a new read an ordinary
// identity token may call, tagged with another capability, fails here too.
func TestReadOnlyTokenOperationPolicy(t *testing.T) {
	srv := NewServer(ServerConfig{})
	t.Cleanup(func() { _ = srv.Close() })

	var allowedMutations, refusedReads []string
	for _, pathItem := range srv.API().OpenAPI().Paths {
		for _, operation := range []*huma.Operation{
			pathItem.Get, pathItem.Put, pathItem.Post, pathItem.Delete,
			pathItem.Options, pathItem.Head, pathItem.Patch, pathItem.Trace,
		} {
			if operation == nil {
				continue
			}
			policy, ok := hostOperationPolicy(operation.OperationID)
			require.True(t, ok, operation.OperationID)
			allowed := readOnlyTokenOperationAllowed(operation.OperationID)
			if allowed && policy.Mutation {
				allowedMutations = append(allowedMutations, operation.OperationID)
			}
			if !allowed && !policy.Mutation {
				refusedReads = append(refusedReads, operation.OperationID)
			}
		}
	}
	assert.ElementsMatch(t, []string{"resolveProject", "captureTelemetryEvent"}, allowedMutations)
	assert.ElementsMatch(t, []string{
		// Token, team, project-access and cron-access administration.
		"listTokens", "listTeams", "showTeam", "getProjectAccess", "getCronAccess",
		// Connector administration and operator diagnostics.
		"doctor", "listConnectors", "listConnectorFields", "getConnectorStatus", "getExternalRootBridge",
		// Federation transport and administration, authorized by enrollment.
		"federatedDocbankCapabilities", "federatedDocbankContent", "getFederationProjectMetadata",
		"pollFederationProjectEvents", "searchFederationProject", "watchFederationProjectEvents",
		"listFederationEnrollments",
	}, refusedReads)
	assert.False(t, readOnlyTokenOperationAllowed("noSuchOperation"))
}

func TestBrowserSessionReadOnlyTokenCannotWrite(t *testing.T) {
	store, err := sqlitestore.Open(t.Context(), filepath.Join(t.TempDir(), "kata.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	token, _, err := store.CreateAPIToken(t.Context(), db.CreateAPITokenParams{
		PlaintextToken: "viewer-token", Actor: "viewer", AdminActor: db.BootstrapActor,
		Access: db.APITokenAccessRead,
	})
	require.NoError(t, err)
	manager, err := NewWebSessionManager(WebSessionManagerConfig{
		Origin: "http://127.0.0.1:27123", InstanceID: "instance_a",
		Writable: true, Updates: "sse", DB: store,
	})
	require.NoError(t, err)
	issued, err := manager.IssueSession(principalFromAPIToken(token), "/views/inbox")
	require.NoError(t, err)
	assert.False(t, issued.Writable)

	policy := ListenerPolicy{
		Kind: ListenerBrowser, Origin: "http://127.0.0.1:27123", RequireBrowserSession: true,
	}
	handler, err := ApplyListenerPolicy(requireBrowserSession(manager, policy,
		http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
			t.Error("read-only browser mutation reached the API")
		})), policy)
	require.NoError(t, err)
	request := httptest.NewRequestWithContext(t.Context(), http.MethodPost,
		"http://127.0.0.1:27123/api/v1/projects/1/issues", nil)
	request.AddCookie(manager.Cookie(issued.Cookie))
	request.Header.Set("Origin", policy.Origin)
	request.Header.Set(webSessionHeader, issued.Session)
	request.Header.Set(webCSRFHeader, issued.CSRF)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	assert.Equal(t, http.StatusForbidden, response.Code)
	assert.Contains(t, response.Body.String(), `"read_only"`)
}
