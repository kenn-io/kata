package issueapi_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

func TestFederatedMovedIssueLeaseRoutesUseCurrentIdentity(t *testing.T) {
	for _, refKind := range []string{"short ID", "ULID"} {
		for _, action := range []string{"claim", "renew", "release", "status"} {
			t.Run(refKind+"/"+action, func(t *testing.T) {
				env := testenv.New(t)
				source, issue := daemontest.CreateClaimHubIssueNamed(t, env, "source-project")
				target, _ := daemontest.CreateClaimHubIssueNamed(t, env, "target-project")
				_, err := env.DB.MoveIssueProject(t.Context(), db.MoveIssueProjectIn{IssueID: issue.ID, FromProjectID: source.ID, ToProjectID: target.ID, IfMatchRev: issue.Revision, Actor: "worker"})
				require.NoError(t, err)
				body := map[string]any{"holder": "worker", "client_kind": "cli", "claim_kind": "timed", "ttl_seconds": 300}
				if action != "claim" {
					response := daemontest.ClaimPost(t, env, target.ID, issue.UID, "claim", body, nil, nil)
					require.Equal(t, http.StatusOK, response.StatusCode)
				}
				ref := issue.ShortID
				if refKind == "ULID" {
					ref = issue.UID
				}
				if action == "status" {
					response, raw := daemontest.EnvDoRaw(t, env, http.MethodGet, daemontest.ClaimStatusPath(source.ID, ref), nil, nil)
					require.Equal(t, http.StatusOK, response.StatusCode, string(raw))
					var result struct {
						Held bool `json:"held"`
					}
					require.NoError(t, json.Unmarshal(raw, &result))
					require.True(t, result.Held)
				} else {
					var result daemontest.ClaimResponseBody
					response := daemontest.ClaimPost(t, env, source.ID, ref, action, body, nil, &result)
					require.Equal(t, http.StatusOK, response.StatusCode)
					require.True(t, result.Granted)
				}
			})
		}
	}
}

func TestMoveIssueChecksEveryClaimAndKeepsPreviewReadOnly(t *testing.T) {
	for _, claimed := range []string{"root", "descendant"} {
		t.Run(claimed, func(t *testing.T) {
			env := testenv.New(t)
			source, root := daemontest.CreateClaimHubIssueNamed(t, env, "source-project")
			target, _ := daemontest.CreateClaimHubIssueNamed(t, env, "target-project")
			childProject, _ := daemontest.CreateClaimHubIssueNamed(t, env, "child-project")
			child, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: childProject.ID, Title: "child", Author: "worker", Links: []db.InitialLink{{Type: "parent", ToNumber: root.ID}}})
			require.NoError(t, err)
			root, err = env.DB.IssueByID(t.Context(), root.ID)
			require.NoError(t, err)
			claimProject, issue := source, root
			if claimed == "descendant" {
				claimProject, issue = childProject, child
			}
			daemontest.AcquireClaimGateIssue(t, env, claimProject, issue, "other")
			before, err := env.DB.MaxEventID(t.Context())
			require.NoError(t, err)
			path := daemontest.IssuePathRef(source.ID, root.ShortID, "actions/move")
			response, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, path, map[string]any{"actor": "worker", "to_project_uid": target.UID, "dry_run": true}, nil)
			daemontest.AssertAPIError(t, response.StatusCode, raw, http.StatusConflict, "claim_denied")
			after, err := env.DB.MaxEventID(t.Context())
			require.NoError(t, err)
			require.Equal(t, before, after, "preview must not mutate leases or events")
			response, raw = daemontest.EnvDoRaw(t, env, http.MethodPost, path, map[string]any{"actor": "worker", "to_project_uid": target.UID}, map[string]string{"If-Match": fmt.Sprintf(`"rev-%d"`, root.Revision)})
			daemontest.AssertAPIError(t, response.StatusCode, raw, http.StatusConflict, "claim_denied")
			for _, original := range []db.Issue{root, child} {
				stored, err := env.DB.IssueByID(t.Context(), original.ID)
				require.NoError(t, err)
				require.Equal(t, original.ProjectID, stored.ProjectID)
			}
		})
	}
}

func TestMoveIssuePreviewDoesNotExpireClaims(t *testing.T) {
	env := testenv.New(t)
	source, issue := daemontest.CreateClaimHubIssueNamed(t, env, "source-project")
	target, _ := daemontest.CreateClaimHubIssueNamed(t, env, "target-project")
	_, err := env.DB.AcquireClaim(t.Context(), db.AcquireClaimParams{ProjectID: source.ID, IssueRef: issue.UID, Principal: daemontest.ClaimGatePrincipal(env, "worker"), ClaimKind: "timed", TTL: time.Minute, Now: time.Now().Add(-2 * time.Minute)})
	require.NoError(t, err)
	before, err := env.DB.MaxEventID(t.Context())
	require.NoError(t, err)
	response, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, daemontest.IssuePathRef(source.ID, issue.ShortID, "actions/move"), map[string]any{"actor": "worker", "to_project_uid": target.UID, "dry_run": true}, nil)
	require.Equal(t, http.StatusOK, response.StatusCode, string(raw))
	after, err := env.DB.MaxEventID(t.Context())
	require.NoError(t, err)
	require.Equal(t, before, after)
}

func TestFederatedMovedIssueLeaseRejectsFormerProjectEnrollment(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("owner-token"))
	source, issue := daemontest.CreateClaimHubIssueNamed(t, env, "source-project")
	target, _ := daemontest.CreateClaimHubIssueNamed(t, env, "target-project")
	enrollment := daemontest.CreateClaimEnrollment(t, env, source.ID, daemontest.FederationTestSpokeUID, "claim")
	_, err := env.DB.MoveIssueProject(t.Context(), db.MoveIssueProjectIn{IssueID: issue.ID, FromProjectID: source.ID, ToProjectID: target.ID, IfMatchRev: issue.Revision, Actor: "worker"})
	require.NoError(t, err)
	for _, action := range []string{"claim", "renew", "release", "status"} {
		t.Run(action, func(t *testing.T) {
			method, path := http.MethodPost, daemontest.ClaimActionPath(source.ID, issue.ShortID, action)
			var body any = map[string]any{"holder": "worker", "claim_kind": "hard"}
			if action == "status" {
				method, path, body = http.MethodGet, daemontest.ClaimStatusPath(source.ID, issue.ShortID), nil
			}
			response, raw := daemontest.EnvDoRaw(t, env, method, path, body, daemontest.Bearer(enrollment.Token))
			require.Equal(t, http.StatusForbidden, response.StatusCode, string(raw))
		})
	}
	status, err := env.DB.ClaimStatusReadOnly(t.Context(), target.ID, issue.UID, time.Now())
	require.NoError(t, err)
	require.False(t, status.Held)
}

func TestFederatedMovedIssueLeaseAllowsEnrollmentAuthorizedForBothProjects(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("owner-token"))
	source, issue := daemontest.CreateClaimHubIssueNamed(t, env, "source-project")
	target, _ := daemontest.CreateClaimHubIssueNamed(t, env, "target-project")
	enrollment, err := env.DB.CreateFederationEnrollment(t.Context(), db.CreateFederationEnrollmentParams{Token: "example-enrollment-token", SpokeInstanceUID: daemontest.FederationTestSpokeUID, Capabilities: "claim", Actor: "tester"})
	require.NoError(t, err)
	_, err = env.DB.MoveIssueProject(t.Context(), db.MoveIssueProjectIn{IssueID: issue.ID, FromProjectID: source.ID, ToProjectID: target.ID, IfMatchRev: issue.Revision, Actor: "worker"})
	require.NoError(t, err)
	var result daemontest.ClaimResponseBody
	response := daemontest.ClaimPost(t, env, source.ID, issue.ShortID, "claim", map[string]any{"holder": "ignored", "claim_kind": "hard"}, daemontest.Bearer(enrollment.Token), &result)
	require.Equal(t, http.StatusOK, response.StatusCode)
	require.True(t, result.Granted)
	require.Equal(t, "tester", result.Holder.Holder)
	require.Equal(t, daemontest.FederationTestSpokeUID, result.Holder.HolderInstanceUID)
	status, raw := daemontest.EnvDoRaw(t, env, http.MethodGet, daemontest.ClaimStatusPath(source.ID, issue.ShortID), nil, daemontest.Bearer(enrollment.Token))
	require.Equal(t, http.StatusOK, status.StatusCode, string(raw))
}
