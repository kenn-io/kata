package daemontest

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

// ClaimResponseBody is the response to a claim request.
type ClaimResponseBody struct {
	Granted    bool           `json:"granted"`
	Pending    bool           `json:"pending"`
	RequestUID string         `json:"request_uid"`
	Holder     claimPrincipal `json:"holder"`
	Claim      *claimOut      `json:"claim"`
	Event      *struct {
		Type    string `json:"type"`
		Actor   string `json:"actor"`
		Payload string `json:"payload"`
	} `json:"event,omitempty"`
}

// ClaimStatusBody is the response to a claim status request.
type ClaimStatusBody struct {
	Held   bool           `json:"held"`
	Holder claimPrincipal `json:"holder"`
	Claim  *claimOut      `json:"claim"`
	HubNow time.Time      `json:"hub_now"`
}

type claimPrincipal struct {
	HolderInstanceUID string `json:"holder_instance_uid"`
	Holder            string `json:"holder"`
	ClientKind        string `json:"client_kind"`
}

type claimOut struct {
	ClaimUID          string     `json:"claim_uid"`
	IssueUID          string     `json:"issue_uid"`
	Holder            string     `json:"holder"`
	HolderInstanceUID string     `json:"holder_instance_uid"`
	ClientKind        string     `json:"client_kind"`
	Purpose           string     `json:"purpose"`
	ClaimKind         string     `json:"claim_kind"`
	ExpiresAt         *time.Time `json:"expires_at"`
	ReleasedAt        *time.Time `json:"released_at"`
	ReleaseReason     *string    `json:"release_reason"`
	Revision          int64      `json:"revision"`
	UpdatedAt         time.Time  `json:"updated_at"`
}

// CreateClaimHubIssue creates a federated project named hub with one issue.
func CreateClaimHubIssue(t *testing.T, env *testenv.Env) (db.Project, db.Issue) {
	t.Helper()
	return CreateClaimHubIssueNamed(t, env, "hub")
}

// CreateClaimHubIssueNamed creates a federated project with one issue.
func CreateClaimHubIssueNamed(t *testing.T, env *testenv.Env, name string) (db.Project, db.Issue) {
	t.Helper()
	ctx := t.Context()
	project := CreateFederatedHubProject(t, env, name)
	issue, _, err := env.DB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID,
		Title:     "claim target",
		Author:    "tester",
	})
	require.NoError(t, err)
	return project, issue
}

// CreateClaimEnrollment enrolls a spoke in the project.
func CreateClaimEnrollment(
	t *testing.T,
	env *testenv.Env,
	projectID int64,
	spokeUID string,
	capabilities string,
) db.CreatedFederationEnrollment {
	t.Helper()
	created, err := env.DB.CreateFederationEnrollment(t.Context(), db.CreateFederationEnrollmentParams{
		Token:            spokeUID + "-" + capabilities + "-token",
		SpokeInstanceUID: spokeUID,
		ProjectID:        &projectID,
		Capabilities:     capabilities,
		Actor:            "tester",
	})
	require.NoError(t, err)
	return created
}
