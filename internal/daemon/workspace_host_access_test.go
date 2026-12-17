package daemon

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

type workspaceFederationHost struct {
	allowed    bool
	projectID  int64
	projectUID string
}

func (h workspaceFederationHost) Authorize(_ context.Context, req HostAccessRequest) (HostAccessDecision, error) {
	op := req.Operation
	policy, _ := hostOperationPolicy("getProjectFederationStatus")
	if h.allowed && op.ID == "getProjectFederationStatus" && op.Method == "GET" && op.Path == "/api/v1/projects/{project_id}/federation/status" && op.Policy == policy && op.PathParams["project_id"] == "42" && !op.AllProjects && len(op.ProjectIDs) == 1 && op.ProjectIDs[0] == h.projectID && len(op.ProjectUIDs) == 1 && op.ProjectUIDs[0] == h.projectUID {
		return HostAccessDecision{}, nil
	}
	return HostAccessDecision{}, ErrHostAccessDenied
}

func TestWorkspaceFederationHostProjectScope(t *testing.T) {
	for _, allowed := range []bool{true, false} {
		state := &hostAccessState{controller: workspaceFederationHost{allowed: allowed, projectID: 42, projectUID: "project-uid"}, authorized: true}
		ctx := context.WithValue(t.Context(), hostAccessStateContextKey{}, state)
		require.Equal(t, allowed, hostAllowsFederationStatus(ctx, 42, "project-uid"))
	}
}
