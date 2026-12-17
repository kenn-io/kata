package daemon

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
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
