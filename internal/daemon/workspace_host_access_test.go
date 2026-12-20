package daemon

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
	"go.kenn.io/kata/internal/testfix"
)

type workspaceFederationHost struct {
	allowed    bool
	projectID  int64
	projectUID string
	err        error
}

func (h workspaceFederationHost) Authorize(_ context.Context, req HostAccessRequest) (HostAccessDecision, error) {
	op := req.Operation
	policy, _ := hostOperationPolicy("getProjectFederationStatus")
	if h.allowed && op.ID == "getProjectFederationStatus" && op.Method == "GET" && op.Path == "/api/v1/projects/{project_id}/federation/status" && op.Policy == policy && op.PathParams["project_id"] == "42" && !op.AllProjects && len(op.ProjectIDs) == 1 && op.ProjectIDs[0] == h.projectID && len(op.ProjectUIDs) == 1 && op.ProjectUIDs[0] == h.projectUID {
		return HostAccessDecision{}, h.err
	}
	return HostAccessDecision{}, ErrHostAccessDenied
}

func TestWorkspaceFederationHostProjectScope(t *testing.T) {
	for _, tc := range []struct {
		name   string
		err    error
		status int
		code   string
	}{
		{name: "allowed"},
		{name: "denied", err: ErrHostAccessDenied, status: http.StatusNotFound, code: "not_found"},
		{name: "unavailable", err: errors.New("controller unavailable"), status: http.StatusServiceUnavailable, code: "access_unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := &hostAccessState{controller: workspaceFederationHost{allowed: true, projectID: 42, projectUID: "project-uid", err: tc.err}, authorized: true}
			ctx := context.WithValue(t.Context(), hostAccessStateContextKey{}, state)
			err := hostAllowsFederationStatus(ctx, 42, "project-uid")
			if tc.status == 0 {
				require.NoError(t, err)
				return
			}
			var apiErr *api.APIError
			require.ErrorAs(t, err, &apiErr)
			require.Equal(t, tc.status, apiErr.Status)
			require.Equal(t, tc.code, apiErr.Code)
		})
	}
}

type mountedWorkspaceAccess struct {
	failureOperation string
	err              error
}

func (h mountedWorkspaceAccess) Authorize(_ context.Context, req HostAccessRequest) (HostAccessDecision, error) {
	if req.Operation.ID == h.failureOperation {
		return HostAccessDecision{}, h.err
	}
	return HostAccessDecision{}, nil
}

func TestWorkspaceMountedHostRecordedAuthority(t *testing.T) {
	store, err := sqlitestore.Open(t.Context(), filepath.Join(t.TempDir(), "kata.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	project, err := store.CreateProject(t.Context(), "relay-project")
	require.NoError(t, err)
	_, err = store.UpsertFederationBinding(t.Context(), db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: "https://daemon.example", HubProjectID: 7, HubProjectUID: project.UID, Actor: "member", Enabled: true, PushEnabled: true, ReplayHorizonEventID: 1})
	require.NoError(t, err)
	root, hop := testfix.RecordRelayAuthority(t, store, project)
	require.NotEqual(t, root, hop)
	for _, tc := range []struct {
		name, failureOperation string
		err                    error
		status                 int
	}{
		{name: "allowed", status: http.StatusOK},
		{name: "workspace denied", failureOperation: "readWorkspaceProject", err: ErrHostAccessDenied, status: http.StatusNotFound},
		{name: "federation denied", failureOperation: "getProjectFederationStatus", err: ErrHostAccessDenied, status: http.StatusNotFound},
		{name: "controller unavailable", failureOperation: "getProjectFederationStatus", err: errors.New("unavailable"), status: http.StatusServiceUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			credentials := &unavailableWorkspaceCredentials{}
			server := NewServer(ServerConfig{DB: store, HostAccess: mountedWorkspaceAccess{failureOperation: tc.failureOperation, err: tc.err}, FederationCredentials: credentials})
			t.Cleanup(func() { require.NoError(t, server.Close()) })
			ctx := WithPrincipal(t.Context(), Principal{Kind: PrincipalHost, Subject: "member", Actor: "member"})
			req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/v1/projects/workspace?name=relay-project", nil)
			response := httptest.NewRecorder()
			server.Handler().ServeHTTP(response, req)
			require.Equal(t, tc.status, response.Code, response.Body.String())
			require.NotContains(t, response.Body.String(), root)
			require.NotContains(t, response.Body.String(), hop)
			require.Zero(t, credentials.reads)
			if tc.status == http.StatusOK {
				require.Contains(t, response.Body.String(), project.UID)
				require.Contains(t, response.Body.String(), `"role":"leaf"`)
			} else {
				require.NotContains(t, response.Body.String(), project.UID)
				require.NotContains(t, response.Body.String(), `"federation"`)
			}
		})
	}
}
