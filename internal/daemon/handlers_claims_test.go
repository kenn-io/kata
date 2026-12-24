package daemon_test

import (
	"crypto/ed25519"
	"encoding/json"
	"encoding/json/jsontext"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
	"go.kenn.io/kata/internal/testenv"
	katauid "go.kenn.io/kata/internal/uid"
)

const claimTestOtherSpokeUID = "01HZNQ7VFPK1XGD8R5MABCD4EY"

func TestClaimAuthLocalDaemonBearerCanClaimHubProject(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("admin-token"))
	project, issue := daemontest.CreateClaimHubIssue(t, env)
	team, _, err := env.DB.CreateTeam(t.Context(), "claim-private-team", "admin")
	require.NoError(t, err)
	_, err = env.DB.SetTeamMembership(t.Context(), team.UID, "different-member", true, "admin")
	require.NoError(t, err)
	_, _, err = env.DB.SetProjectAccessPolicy(t.Context(), db.ProjectAccessPolicy{
		ProjectUID: project.UID, Visibility: "teams", TeamUIDs: []string{team.UID},
	}, "admin")
	require.NoError(t, err)

	var out daemontest.ClaimResponseBody
	resp := claimPost(t, env, project.ID, issue.ShortID, "claim", map[string]any{
		"holder":      "local-cli",
		"client_kind": "cli",
		"claim_kind":  "hard",
	}, daemontest.Bearer("admin-token"), &out)

	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.True(t, out.Granted)
	require.NotNil(t, out.Claim)
	assert.Equal(t, env.DB.InstanceUID(), out.Holder.HolderInstanceUID)
	assert.Equal(t, "local-cli", out.Holder.Holder)
}

func TestClaimAuthLocalDaemonMissingBearerRedactsPlaceholder(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("admin-token"))
	project, issue := daemontest.CreateClaimHubIssue(t, env)

	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodGet, claimStatusPath(project.ID, issue.ShortID), nil, nil)

	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode, string(raw))
	assert.Contains(t, string(raw), "auth_required")
	assert.Contains(t, string(raw), "Authorization bearer required")
	assert.NotContains(t, string(raw), "Bearer <token>")
}

// TestInsecureReadonlyRejectsLeaseMutation pins the rule the
// requireMutationLocal parameter encodes. The lease routes bypass the bearer
// middleware, so this 401 can only come from the claim principal resolver's own
// insecure-readonly guard.
func TestInsecureReadonlyRejectsLeaseMutation(t *testing.T) {
	env := testenv.New(t, testenv.WithInsecureReadonly())
	project, issue := daemontest.CreateClaimHubIssue(t, env)

	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost,
		issuePath(project.ID, issue.ID, "lease/actions/acquire"),
		map[string]any{"holder": "tester"}, nil)

	require.Equal(t, http.StatusUnauthorized, resp.StatusCode, "acquire response: %s", raw)
	assert.Contains(t, string(raw), "insecure-readonly")
}

func TestClaimRoutesRejectArchivedFederatedProject(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("admin-token"))
	project, issue := daemontest.CreateClaimHubIssue(t, env)
	_, _, err := env.DB.RemoveProject(t.Context(), db.RemoveProjectParams{
		ProjectID: project.ID,
		Actor:     "tester",
		Force:     true,
	})
	require.NoError(t, err)

	headers := daemontest.Bearer("admin-token")
	resp := claimPost(t, env, project.ID, issue.ShortID, "claim", map[string]any{
		"holder":      "local-cli",
		"client_kind": "cli",
		"claim_kind":  "hard",
	}, headers, nil)
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)

	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodGet, claimStatusPath(project.ID, issue.ShortID), nil, headers)
	assert.Equal(t, http.StatusNotFound, resp.StatusCode, string(raw))
}

func TestClaimAuthIdentityTokenCanUseLocalLeaseRoutes(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("bootstrap-token"), testenv.WithRequireTokenIdentity())
	project, issue := daemontest.CreateClaimHubIssue(t, env)
	_, _, err := env.DB.CreateAPIToken(t.Context(), db.CreateAPITokenParams{
		PlaintextToken: "alice-token",
		Actor:          "alice",
		AdminActor:     db.BootstrapActor,
	})
	require.NoError(t, err)

	headers := daemontest.Bearer("alice-token")
	body := map[string]any{
		"holder":      "alice-cli",
		"client_kind": "cli",
		"claim_kind":  "hard",
	}
	var acquired daemontest.ClaimResponseBody
	resp := claimPost(t, env, project.ID, issue.ShortID, "claim", body, headers, &acquired)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.True(t, acquired.Granted)
	assert.Equal(t, env.DB.InstanceUID(), acquired.Holder.HolderInstanceUID)
	assert.Equal(t, "alice", acquired.Holder.Holder)

	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodGet, claimStatusPath(project.ID, issue.ShortID), nil, headers)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))

	var released daemontest.ClaimResponseBody
	resp = claimPost(t, env, project.ID, issue.ShortID, "release", body, headers, &released)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.True(t, released.Granted)

	resp = claimPost(t, env, project.ID, issue.ShortID, "claim", body, headers, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var forced daemontest.ClaimResponseBody
	resp = claimPost(t, env, project.ID, issue.ShortID, "force_release",
		map[string]any{"actor": "alice", "reason": "operator"}, headers, &forced)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.True(t, forced.Granted)
}

func TestClaimAuthIdentityModeBootstrapTokenCannotMutateLeases(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("bootstrap-token"), testenv.WithRequireTokenIdentity())
	project, issue := daemontest.CreateClaimHubIssue(t, env)
	headers := daemontest.Bearer("bootstrap-token")

	for _, action := range []string{"claim", "renew", "release", "force_release"} {
		t.Run(action, func(t *testing.T) {
			resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, claimActionPath(project.ID, issue.ShortID, action),
				map[string]any{
					"holder":      "bootstrap-cli",
					"client_kind": "cli",
					"claim_kind":  "hard",
					"actor":       "bootstrap",
				}, headers)
			daemontest.AssertAPIError(t, resp.StatusCode, raw, http.StatusForbidden, "bootstrap_token_write_forbidden")
		})
	}
}

func TestClaimAuthEnrollmentTokenWithClaimCanClaimHubProject(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("admin-token"))
	project, issue := daemontest.CreateClaimHubIssue(t, env)
	created := daemontest.CreateClaimEnrollment(t, env, project.ID, daemontest.FederationTestSpokeUID, "claim")

	var out daemontest.ClaimResponseBody
	resp := claimPost(t, env, project.ID, issue.ShortID, "claim", map[string]any{
		"holder":      "spoke-cli",
		"client_kind": "cli",
		"claim_kind":  "hard",
	}, daemontest.Bearer(created.Token), &out)

	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.True(t, out.Granted)
	require.NotNil(t, out.Claim)
	assert.Equal(t, daemontest.FederationTestSpokeUID, out.Holder.HolderInstanceUID)
	assert.Equal(t, "tester", out.Holder.Holder)
}

func TestClaimAuthEnrollmentTokenWinsBeforeAuthDisabledLocalFallback(t *testing.T) {
	env := testenv.New(t)
	project, issue := daemontest.CreateClaimHubIssue(t, env)
	created := daemontest.CreateClaimEnrollment(t, env, project.ID, daemontest.FederationTestSpokeUID, "claim")

	var out daemontest.ClaimResponseBody
	resp := claimPost(t, env, project.ID, issue.ShortID, "claim", map[string]any{
		"holder":      "spoke-cli",
		"client_kind": "cli",
		"claim_kind":  "hard",
	}, daemontest.Bearer(created.Token), &out)

	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.True(t, out.Granted)
	assert.Equal(t, daemontest.FederationTestSpokeUID, out.Holder.HolderInstanceUID)
	assert.Equal(t, "tester", out.Holder.Holder)
	assert.NotEqual(t, env.DB.InstanceUID(), out.Holder.HolderInstanceUID)
}

func TestClaimAuthInsecureReadonlyEnrollmentTokenCanClaimHubProject(t *testing.T) {
	env := testenv.New(t, testenv.WithInsecureReadonly())
	project, issue := daemontest.CreateClaimHubIssue(t, env)
	created := daemontest.CreateClaimEnrollment(t, env, project.ID, daemontest.FederationTestSpokeUID, "claim")

	var out daemontest.ClaimResponseBody
	resp := claimPost(t, env, project.ID, issue.ShortID, "claim", map[string]any{
		"holder":      "spoke-cli",
		"client_kind": "cli",
		"claim_kind":  "hard",
	}, daemontest.Bearer(created.Token), &out)

	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.True(t, out.Granted)
	assert.Equal(t, daemontest.FederationTestSpokeUID, out.Holder.HolderInstanceUID)
	assert.Equal(t, "tester", out.Holder.Holder)
}

func TestClaimAuthEnrollmentTokenWithoutClaimIsForbidden(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("admin-token"))
	project, issue := daemontest.CreateClaimHubIssue(t, env)
	created := daemontest.CreateClaimEnrollment(t, env, project.ID, daemontest.FederationTestSpokeUID, "pull")

	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, claimActionPath(project.ID, issue.ShortID, "claim"),
		map[string]any{"holder": "spoke-cli", "client_kind": "cli", "claim_kind": "hard"}, daemontest.Bearer(created.Token))

	assert.Equal(t, http.StatusForbidden, resp.StatusCode, string(raw))
	assert.Contains(t, string(raw), "auth_invalid")
}

func TestClaimAuthCallerSuppliedHolderInstanceUIDIsIgnored(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("admin-token"))
	project, issue := daemontest.CreateClaimHubIssue(t, env)

	var out daemontest.ClaimResponseBody
	resp := claimPost(t, env, project.ID, issue.ShortID, "claim", map[string]any{
		"holder":              "local-cli",
		"holder_instance_uid": claimTestOtherSpokeUID,
		"client_kind":         "cli",
		"claim_kind":          "hard",
	}, daemontest.Bearer("admin-token"), &out)

	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, env.DB.InstanceUID(), out.Holder.HolderInstanceUID)
	assert.NotEqual(t, claimTestOtherSpokeUID, out.Holder.HolderInstanceUID)
}

func TestClaimAuthInsecureReadonlyRejectsUnauthenticatedClaimPost(t *testing.T) {
	env := testenv.New(t, testenv.WithInsecureReadonly())
	project, issue := daemontest.CreateClaimHubIssue(t, env)

	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, claimActionPath(project.ID, issue.ShortID, "claim"),
		map[string]any{"holder": "local-cli", "client_kind": "cli", "claim_kind": "hard"}, nil)

	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode, string(raw))
	assert.Contains(t, string(raw), "auth_required")
}

func TestClaimAuthInsecureReadonlyRejectsUnauthenticatedClaimStatusRead(t *testing.T) {
	env := testenv.New(t, testenv.WithInsecureReadonly())
	project, issue := daemontest.CreateClaimHubIssue(t, env)
	_, err := env.DB.AcquireClaim(t.Context(), db.AcquireClaimParams{
		ProjectID: project.ID,
		IssueRef:  issue.ShortID,
		Principal: db.ClaimPrincipal{
			HolderInstanceUID: env.DB.InstanceUID(),
			Holder:            "local-cli",
			ClientKind:        "cli",
		},
		ClaimKind: "hard",
		Now:       time.Now().UTC(),
	})
	require.NoError(t, err)

	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodGet, claimStatusPath(project.ID, issue.ShortID), nil, nil)
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode, string(raw))
	assert.Contains(t, string(raw), "auth_required")
}

func TestClaimAuthInsecureReadonlyClaimStatusRejectsStaleAuthorizationHeader(t *testing.T) {
	env := testenv.New(t, testenv.WithInsecureReadonly())
	project, issue := daemontest.CreateClaimHubIssue(t, env)
	_, err := env.DB.AcquireClaim(t.Context(), db.AcquireClaimParams{
		ProjectID: project.ID,
		IssueRef:  issue.ShortID,
		Principal: db.ClaimPrincipal{
			HolderInstanceUID: env.DB.InstanceUID(),
			Holder:            "local-cli",
			ClientKind:        "cli",
		},
		ClaimKind: "hard",
		Now:       time.Now().UTC(),
	})
	require.NoError(t, err)

	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodGet, claimStatusPath(project.ID, issue.ShortID), nil, daemontest.Bearer("stale-token"))
	assert.Equal(t, http.StatusForbidden, resp.StatusCode, string(raw))
	assert.Contains(t, string(raw), "auth_invalid")
}

func TestClaimAuthStatusEndpointReturnsLiveClaimAndHubNow(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("admin-token"))
	project, issue := daemontest.CreateClaimHubIssue(t, env)
	claimPost(t, env, project.ID, issue.ShortID, "claim", map[string]any{
		"holder":      "local-cli",
		"client_kind": "cli",
		"claim_kind":  "hard",
	}, daemontest.Bearer("admin-token"), nil)

	var out daemontest.ClaimStatusBody
	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodGet, claimStatusPath(project.ID, issue.ShortID), nil, daemontest.Bearer("admin-token"))
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	require.NoError(t, json.Unmarshal(raw, &out))

	assert.True(t, out.Held)
	assert.Equal(t, "local-cli", out.Holder.Holder)
	assert.Equal(t, env.DB.InstanceUID(), out.Holder.HolderInstanceUID)
	assert.False(t, out.HubNow.IsZero())
	require.NotNil(t, out.Claim)
	assert.Equal(t, issue.UID, out.Claim.IssueUID)
}

func TestClaimAuthForceReleaseRejectsEnrollmentAndUsesAdminAuth(t *testing.T) {
	ctx := t.Context()

	t.Run("local no-token deployment may force release", func(t *testing.T) {
		env := testenv.New(t)
		project, issue := daemontest.CreateClaimHubIssue(t, env)
		created := daemontest.CreateClaimEnrollment(t, env, project.ID, daemontest.FederationTestSpokeUID, "claim")
		_, err := env.DB.AcquireClaim(ctx, db.AcquireClaimParams{
			ProjectID: project.ID,
			IssueRef:  issue.ShortID,
			Principal: db.ClaimPrincipal{
				HolderInstanceUID: daemontest.FederationTestSpokeUID,
				Holder:            "spoke-cli",
				ClientKind:        "cli",
			},
			ClaimKind: "hard",
			Now:       time.Now().UTC(),
		})
		require.NoError(t, err)

		resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, claimActionPath(project.ID, issue.ShortID, "force_release"),
			map[string]any{"actor": "admin"}, nil)
		assert.Equal(t, http.StatusOK, resp.StatusCode, string(raw))

		resp, raw = daemontest.EnvDoRaw(t, env, http.MethodPost, claimActionPath(project.ID, issue.ShortID, "force_release"),
			map[string]any{"actor": "admin"}, daemontest.Bearer(created.Token))
		assert.Equal(t, http.StatusConflict, resp.StatusCode, "after release should reach handler, not auth: %s", raw)
	})

	t.Run("token deployment requires admin bearer and rejects enrollment", func(t *testing.T) {
		env := testenv.New(t, testenv.WithAuthToken("admin-token"))
		project, issue := daemontest.CreateClaimHubIssue(t, env)
		created := daemontest.CreateClaimEnrollment(t, env, project.ID, daemontest.FederationTestSpokeUID, "claim")
		_, err := env.DB.AcquireClaim(ctx, db.AcquireClaimParams{
			ProjectID: project.ID,
			IssueRef:  issue.ShortID,
			Principal: db.ClaimPrincipal{
				HolderInstanceUID: daemontest.FederationTestSpokeUID,
				Holder:            "spoke-cli",
				ClientKind:        "cli",
			},
			ClaimKind: "hard",
			Now:       time.Now().UTC(),
		})
		require.NoError(t, err)

		resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, claimActionPath(project.ID, issue.ShortID, "force_release"),
			map[string]any{"actor": "admin"}, nil)
		assert.Equal(t, http.StatusUnauthorized, resp.StatusCode, string(raw))

		resp, raw = daemontest.EnvDoRaw(t, env, http.MethodPost, claimActionPath(project.ID, issue.ShortID, "force_release"),
			map[string]any{"actor": "admin"}, daemontest.Bearer(created.Token))
		assert.Equal(t, http.StatusForbidden, resp.StatusCode, string(raw))

		resp, raw = daemontest.EnvDoRaw(t, env, http.MethodPost, claimActionPath(project.ID, issue.ShortID, "force_release"),
			map[string]any{"actor": "admin"}, daemontest.Bearer("admin-token"))
		assert.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	})
}

func TestClaimStatusForSpokeRestoreAfterSoftDelete(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("admin-token"))
	project, issue := daemontest.CreateClaimHubIssue(t, env)
	token := daemontest.CreateClaimEnrollment(t, env, project.ID, daemontest.FederationTestSpokeUID, "claim")
	_, _, _, err := env.DB.SoftDeleteIssue(t.Context(), issue.ID, "tester", "")
	require.NoError(t, err)

	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodGet, claimStatusPath(project.ID, issue.UID), nil, daemontest.Bearer(token.Token))
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
}

func TestClaimAuthStatusReadsStillRequireAuthPolicyOrClaimEnrollment(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("admin-token"))
	project, issue := daemontest.CreateClaimHubIssue(t, env)
	claimToken := daemontest.CreateClaimEnrollment(t, env, project.ID, daemontest.FederationTestSpokeUID, "claim")
	pullToken := daemontest.CreateClaimEnrollment(t, env, project.ID, claimTestOtherSpokeUID, "pull")
	otherProject := daemontest.CreateFederatedHubProject(t, env, "other")
	otherToken := daemontest.CreateClaimEnrollment(t, env, otherProject.ID, claimTestOtherSpokeUID, "claim")

	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodGet, claimStatusPath(project.ID, issue.ShortID), nil, nil)
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode, string(raw))

	resp, raw = daemontest.EnvDoRaw(t, env, http.MethodGet, claimStatusPath(project.ID, issue.ShortID), nil, daemontest.Bearer(pullToken.Token))
	assert.Equal(t, http.StatusForbidden, resp.StatusCode, string(raw))

	resp, raw = daemontest.EnvDoRaw(t, env, http.MethodGet, claimStatusPath(project.ID, issue.ShortID), nil, daemontest.Bearer(otherToken.Token))
	assert.Equal(t, http.StatusForbidden, resp.StatusCode, string(raw))

	resp, raw = daemontest.EnvDoRaw(t, env, http.MethodGet, claimStatusPath(project.ID, issue.ShortID), nil, daemontest.Bearer(claimToken.Token))
	assert.Equal(t, http.StatusOK, resp.StatusCode, string(raw))

	resp, raw = daemontest.EnvDoRaw(t, env, http.MethodGet, claimStatusPath(project.ID, issue.ShortID), nil, daemontest.Bearer("admin-token"))
	assert.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
}

func TestClaimAuthEnrollmentTokenDoesNotAuthorizeNonClaimRoutes(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("admin-token"))
	project := daemontest.CreateFederatedHubProject(t, env, "hub")
	created := daemontest.CreateClaimEnrollment(t, env, project.ID, daemontest.FederationTestSpokeUID, "claim")

	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodGet, "/api/v1/projects", nil, daemontest.Bearer(created.Token))
	assert.Equal(t, http.StatusForbidden, resp.StatusCode, string(raw))

	resp, raw = daemontest.EnvDoRaw(t, env, http.MethodGet, "/api/v1/projects", nil, daemontest.Bearer("admin-token"))
	assert.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
}

func TestClaimActionGrantDenyRenewReleaseAndStatus(t *testing.T) {
	env := testenv.New(t)
	project, issue := daemontest.CreateClaimHubIssue(t, env)

	var acquired daemontest.ClaimResponseBody
	resp := claimPost(t, env, project.ID, issue.ShortID, "claim", map[string]any{
		"holder":      "agent-a",
		"client_kind": "cli",
		"claim_kind":  "timed",
		"ttl_seconds": int64(120),
		"purpose":     "edit",
	}, nil, &acquired)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.True(t, acquired.Granted)
	require.NotNil(t, acquired.Claim)
	assert.Equal(t, "timed", acquired.Claim.ClaimKind)
	assert.Equal(t, "edit", acquired.Claim.Purpose)
	require.NotNil(t, acquired.Claim.ExpiresAt)
	require.NotNil(t, acquired.Event)
	assert.Equal(t, "claim.acquired", acquired.Event.Type)

	var denied daemontest.ClaimResponseBody
	resp = claimPost(t, env, project.ID, issue.ShortID, "claim",
		map[string]any{"holder": "agent-b", "client_kind": "cli", "claim_kind": "hard"}, nil, &denied)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.False(t, denied.Granted)
	assert.Equal(t, "agent-a", denied.Holder.Holder)
	require.NotNil(t, denied.Claim)
	assert.Equal(t, acquired.Claim.ClaimUID, denied.Claim.ClaimUID)

	var status daemontest.ClaimStatusBody
	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodGet, claimStatusPath(project.ID, issue.ShortID), nil, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	require.NoError(t, json.Unmarshal(raw, &status))
	assert.True(t, status.Held)
	assert.Equal(t, "agent-a", status.Holder.Holder)
	assert.False(t, status.HubNow.IsZero())

	resp, raw = daemontest.EnvDoRaw(t, env, http.MethodPost, claimActionPath(project.ID, issue.ShortID, "renew"),
		map[string]any{"holder": "agent-b", "client_kind": "cli", "ttl_seconds": int64(300)}, nil)
	daemontest.AssertAPIError(t, resp.StatusCode, raw, http.StatusConflict, "claim_not_held")

	var renewed daemontest.ClaimResponseBody
	resp = claimPost(t, env, project.ID, issue.ShortID, "renew", map[string]any{
		"holder":      "agent-a",
		"client_kind": "cli",
		"ttl_seconds": int64(300),
	}, nil, &renewed)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.NotNil(t, renewed.Claim)
	assert.Equal(t, acquired.Claim.ClaimUID, renewed.Claim.ClaimUID)
	require.NotNil(t, renewed.Claim.ExpiresAt)
	assert.True(t, renewed.Claim.ExpiresAt.After(*acquired.Claim.ExpiresAt))
	assert.Nil(t, renewed.Event, "renew is response-only state and intentionally does not emit claim.renewed")

	resp, raw = daemontest.EnvDoRaw(t, env, http.MethodPost, claimActionPath(project.ID, issue.ShortID, "release"),
		map[string]any{"holder": "agent-b", "client_kind": "cli"}, nil)
	daemontest.AssertAPIError(t, resp.StatusCode, raw, http.StatusConflict, "claim_not_held")

	var released daemontest.ClaimResponseBody
	resp = claimPost(t, env, project.ID, issue.ShortID, "release", map[string]any{
		"holder":      "agent-a",
		"client_kind": "cli",
		"reason":      "done",
	}, nil, &released)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.NotNil(t, released.Claim)
	assert.NotNil(t, released.Claim.ReleasedAt)
	require.NotNil(t, released.Event)
	assert.Equal(t, "claim.released", released.Event.Type)

	resp, raw = daemontest.EnvDoRaw(t, env, http.MethodGet, claimStatusPath(project.ID, issue.ShortID), nil, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	status = daemontest.ClaimStatusBody{}
	require.NoError(t, json.Unmarshal(raw, &status))
	assert.False(t, status.Held)
	assert.Nil(t, status.Claim)
	assert.False(t, status.HubNow.IsZero())
}

func TestClaimActionValidationAndExpiredErrors(t *testing.T) {
	env := testenv.New(t)
	project, issue := daemontest.CreateClaimHubIssue(t, env)

	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, claimActionPath(project.ID, issue.ShortID, "claim"),
		map[string]any{"holder": "agent-a", "client_kind": "cli", "claim_kind": "timed", "ttl_seconds": int64(59)}, nil)
	daemontest.AssertAPIError(t, resp.StatusCode, raw, http.StatusBadRequest, "validation")

	_, err := env.DB.AcquireClaim(t.Context(), db.AcquireClaimParams{
		ProjectID: project.ID,
		IssueRef:  issue.ShortID,
		Principal: db.ClaimPrincipal{
			HolderInstanceUID: env.DB.InstanceUID(),
			Holder:            "agent-a",
			ClientKind:        "cli",
		},
		ClaimKind: "timed",
		TTL:       time.Minute,
		Now:       time.Now().Add(-2 * time.Minute),
	})
	require.NoError(t, err)

	resp, raw = daemontest.EnvDoRaw(t, env, http.MethodPost, claimActionPath(project.ID, issue.ShortID, "renew"),
		map[string]any{"holder": "agent-a", "client_kind": "cli", "ttl_seconds": int64(300)}, nil)
	daemontest.AssertAPIError(t, resp.StatusCode, raw, http.StatusConflict, "claim_expired")
}

func TestClaimActionAcquireBroadcastsOpportunisticExpiryBeforeAcquire(t *testing.T) {
	env := testenv.New(t)
	project, issue := daemontest.CreateClaimHubIssue(t, env)
	sub := env.Broadcaster.Subscribe(httpd.SubFilter{ProjectID: project.ID})
	defer sub.Unsub()
	_, err := env.DB.AcquireClaim(t.Context(), db.AcquireClaimParams{
		ProjectID: project.ID,
		IssueRef:  issue.ShortID,
		Principal: db.ClaimPrincipal{
			HolderInstanceUID: env.DB.InstanceUID(),
			Holder:            "agent-a",
			ClientKind:        "cli",
		},
		ClaimKind: "timed",
		TTL:       time.Minute,
		Now:       time.Now().Add(-2 * time.Minute),
	})
	require.NoError(t, err)

	var out daemontest.ClaimResponseBody
	resp := claimPost(t, env, project.ID, issue.ShortID, "claim",
		map[string]any{"holder": "agent-b", "client_kind": "cli", "claim_kind": "hard"}, nil, &out)

	require.Equal(t, http.StatusOK, resp.StatusCode)
	first := daemontest.ReceiveMsg(t, sub.Ch, time.Second, "claim expired broadcast")
	second := daemontest.ReceiveMsg(t, sub.Ch, time.Second, "claim acquired broadcast")
	require.NotNil(t, first.Event)
	require.NotNil(t, second.Event)
	assert.Equal(t, "claim.expired", first.Event.Type)
	assert.Equal(t, "claim.acquired", second.Event.Type)
	assert.Less(t, first.Event.ID, second.Event.ID)
}

func TestClaimActionBroadcastsOpportunisticExpiryOnExpiredClaimProject(t *testing.T) {
	env := testenv.New(t)
	projectA, issueA := daemontest.CreateClaimHubIssue(t, env)
	projectB, issueB := daemontest.CreateClaimHubIssueNamed(t, env, "hub-b")
	subA := env.Broadcaster.Subscribe(httpd.SubFilter{ProjectID: projectA.ID})
	defer subA.Unsub()
	subB := env.Broadcaster.Subscribe(httpd.SubFilter{ProjectID: projectB.ID})
	defer subB.Unsub()
	_, err := env.DB.AcquireClaim(t.Context(), db.AcquireClaimParams{
		ProjectID: projectB.ID,
		IssueRef:  issueB.ShortID,
		Principal: db.ClaimPrincipal{
			HolderInstanceUID: env.DB.InstanceUID(),
			Holder:            "agent-b",
			ClientKind:        "cli",
		},
		ClaimKind: "timed",
		TTL:       time.Minute,
		Now:       time.Now().Add(-2 * time.Minute),
	})
	require.NoError(t, err)

	var out daemontest.ClaimResponseBody
	resp := claimPost(t, env, projectA.ID, issueA.ShortID, "claim",
		map[string]any{"holder": "agent-a", "client_kind": "cli", "claim_kind": "hard"}, nil, &out)

	require.Equal(t, http.StatusOK, resp.StatusCode)
	expired := daemontest.ReceiveMsg(t, subB.Ch, time.Second, "other project claim expired broadcast")
	require.NotNil(t, expired.Event)
	assert.Equal(t, "claim.expired", expired.Event.Type)
	assert.Equal(t, projectB.ID, expired.ProjectID)
	acquired := daemontest.ReceiveMsg(t, subA.Ch, time.Second, "current project claim acquired broadcast")
	require.NotNil(t, acquired.Event)
	assert.Equal(t, "claim.acquired", acquired.Event.Type)
	assert.Equal(t, projectA.ID, acquired.ProjectID)
}

func TestClaimActionDoesNotBroadcastRolledBackOpportunisticExpiry(t *testing.T) {
	env := testenv.New(t)
	projectA, issueA := daemontest.CreateClaimHubIssue(t, env)
	projectB, issueB := daemontest.CreateClaimHubIssueNamed(t, env, "hub-b")
	subA := env.Broadcaster.Subscribe(httpd.SubFilter{ProjectID: projectA.ID})
	defer subA.Unsub()
	subB := env.Broadcaster.Subscribe(httpd.SubFilter{ProjectID: projectB.ID})
	defer subB.Unsub()
	_, err := env.DB.AcquireClaim(t.Context(), db.AcquireClaimParams{
		ProjectID: projectA.ID,
		IssueRef:  issueA.ShortID,
		Principal: db.ClaimPrincipal{
			HolderInstanceUID: env.DB.InstanceUID(),
			Holder:            "agent-owner",
			ClientKind:        "cli",
		},
		ClaimKind: "hard",
		Now:       time.Now(),
	})
	require.NoError(t, err)
	_, err = env.DB.AcquireClaim(t.Context(), db.AcquireClaimParams{
		ProjectID: projectB.ID,
		IssueRef:  issueB.ShortID,
		Principal: db.ClaimPrincipal{
			HolderInstanceUID: env.DB.InstanceUID(),
			Holder:            "agent-b",
			ClientKind:        "cli",
		},
		ClaimKind: "timed",
		TTL:       time.Minute,
		Now:       time.Now().Add(-2 * time.Minute),
	})
	require.NoError(t, err)

	resp := claimPost(t, env, projectA.ID, issueA.ShortID, "claim",
		map[string]any{"holder": "agent-denied", "client_kind": "cli", "claim_kind": "hard"}, nil, nil)

	require.Equal(t, http.StatusOK, resp.StatusCode)
	daemontest.AssertNoReceive(t, subA.Ch, 100*time.Millisecond, "denied claim should not broadcast rolled-back expiration") //nolint:kennlint // deadlinetest: bounded absence checks that denied claim should not broadcast rolled-back expiration
	daemontest.AssertNoReceive(t, subB.Ch, 100*time.Millisecond, "denied claim should not broadcast rolled-back expiration") //nolint:kennlint // deadlinetest: bounded absence checks that denied claim should not broadcast rolled-back expiration
}

func TestClaimStatusBroadcastsOpportunisticExpiry(t *testing.T) {
	env := testenv.New(t)
	project, issue := daemontest.CreateClaimHubIssue(t, env)
	sub := env.Broadcaster.Subscribe(httpd.SubFilter{ProjectID: project.ID})
	defer sub.Unsub()
	_, err := env.DB.AcquireClaim(t.Context(), db.AcquireClaimParams{
		ProjectID: project.ID,
		IssueRef:  issue.ShortID,
		Principal: db.ClaimPrincipal{
			HolderInstanceUID: env.DB.InstanceUID(),
			Holder:            "agent-a",
			ClientKind:        "cli",
		},
		ClaimKind: "timed",
		TTL:       time.Minute,
		Now:       time.Now().Add(-2 * time.Minute),
	})
	require.NoError(t, err)

	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodGet, claimStatusPath(project.ID, issue.ShortID), nil, nil)

	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	msg := daemontest.ReceiveMsg(t, sub.Ch, time.Second, "claim expired broadcast")
	require.NotNil(t, msg.Event)
	assert.Equal(t, "claim.expired", msg.Event.Type)
	daemontest.AssertNoReceive(t, sub.Ch, 100*time.Millisecond, "status should emit only one expiry") //nolint:kennlint // deadlinetest: bounded absence checks that status should emit only one expiry
}

func TestClaimActionForceReleaseDefaultAndExplicitReasons(t *testing.T) {
	for _, tc := range []struct {
		name       string
		body       map[string]any
		wantReason string
	}{
		{
			name:       "default",
			body:       map[string]any{"actor": "admin"},
			wantReason: "admin_force_release",
		},
		{
			name:       "explicit",
			body:       map[string]any{"actor": "admin", "reason": "stale holder"},
			wantReason: "stale holder",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := testenv.New(t)
			project, issue := daemontest.CreateClaimHubIssue(t, env)
			_, err := env.DB.AcquireClaim(t.Context(), db.AcquireClaimParams{
				ProjectID: project.ID,
				IssueRef:  issue.ShortID,
				Principal: db.ClaimPrincipal{
					HolderInstanceUID: daemontest.FederationTestSpokeUID,
					Holder:            "agent-a",
					ClientKind:        "cli",
				},
				ClaimKind: "hard",
				Now:       time.Now().UTC(),
			})
			require.NoError(t, err)

			var out daemontest.ClaimResponseBody
			resp := claimPost(t, env, project.ID, issue.ShortID, "force_release", tc.body, nil, &out)
			require.Equal(t, http.StatusOK, resp.StatusCode)
			require.NotNil(t, out.Claim)
			assert.NotNil(t, out.Claim.ReleasedAt)
			require.NotNil(t, out.Claim.ReleaseReason)
			assert.Equal(t, tc.wantReason, *out.Claim.ReleaseReason)
			require.NotNil(t, out.Event)
			assert.Equal(t, "claim.force_released", out.Event.Type)

			var payload struct {
				Reason string `json:"reason"`
			}
			require.NoError(t, json.Unmarshal([]byte(out.Event.Payload), &payload))
			assert.Equal(t, tc.wantReason, payload.Reason)
		})
	}
}

func TestClaimActionEmittedEventsBroadcastAndEnqueueHooks(t *testing.T) {
	hooksSink := &recordingSink{}
	bcast := httpd.NewEventBroadcaster()
	d := openTestDB(t)
	ts := daemontest.StartTestServer(t, httpd.Config{
		DB:          d.db,
		StartedAt:   d.now,
		Broadcaster: bcast,
		Hooks:       hooksSink,
	})
	project, issue := createClaimHubIssueInDB(t, d.db)
	sub := bcast.Subscribe(httpd.SubFilter{ProjectID: project.ID})
	defer sub.Unsub()

	resp, raw := daemontest.DoReq(t, ts, http.MethodPost, claimActionPath(project.ID, issue.ShortID, "claim"),
		map[string]any{"holder": "agent-a", "client_kind": "cli", "claim_kind": "hard"}, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))

	msg := daemontest.ReceiveMsg(t, sub.Ch, time.Second, "claim acquired broadcast")
	require.NotNil(t, msg.Event)
	assert.Equal(t, "claim.acquired", msg.Event.Type)
	assert.Equal(t, project.ID, msg.ProjectID)

	captured := hooksSink.snapshot()
	require.Len(t, captured, 1)
	assert.Equal(t, "claim.acquired", captured[0].Type)

	resp, raw = daemontest.DoReq(t, ts, http.MethodPost, claimActionPath(project.ID, issue.ShortID, "release"),
		map[string]any{"holder": "agent-a", "client_kind": "cli", "reason": "done"}, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))

	msg = daemontest.ReceiveMsg(t, sub.Ch, time.Second, "claim released broadcast")
	require.NotNil(t, msg.Event)
	assert.Equal(t, "claim.released", msg.Event.Type)
	captured = hooksSink.snapshot()
	require.Len(t, captured, 2)
	assert.Equal(t, "claim.released", captured[1].Type)
}

func TestClaimForwardAcquireAndReleaseUpdatesSpokeCache(t *testing.T) {
	ctx := t.Context()
	hub, spoke, hubProject, spokeProject, issue, token := createClaimForwardingPair(t, "claim")

	require.NoError(t, config.WriteFederationCredential(spokeProject.UID, config.FederationCredential{
		HubURL:       hub.URL,
		HubProjectID: hubProject.ID,
		Token:        token,
		Capabilities: "claim",
	}))

	var acquired daemontest.ClaimResponseBody
	resp := claimPost(t, spoke, spokeProject.ID, issue.ShortID, "claim", map[string]any{
		"holder":      "spoke-cli",
		"client_kind": "cli",
		"claim_kind":  "hard",
		"purpose":     "edit",
	}, nil, &acquired)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.True(t, acquired.Granted)
	require.NotNil(t, acquired.Claim)

	cached, err := spoke.DB.ClaimStatus(ctx, spokeProject.ID, issue.ShortID, time.Now().UTC())
	require.NoError(t, err)
	require.True(t, cached.Held)
	assert.Equal(t, "tester", cached.Holder.Holder)
	assert.Equal(t, spoke.DB.InstanceUID(), cached.Holder.HolderInstanceUID)

	var released daemontest.ClaimResponseBody
	resp = claimPost(t, spoke, spokeProject.ID, issue.ShortID, "release", map[string]any{
		"holder":      "spoke-cli",
		"client_kind": "cli",
		"reason":      "done",
	}, nil, &released)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.True(t, released.Granted)

	cached, err = spoke.DB.ClaimStatus(ctx, spokeProject.ID, issue.ShortID, time.Now().UTC())
	require.NoError(t, err)
	assert.False(t, cached.Held)
}

func TestClaimStatusForwardRefreshesSpokeCache(t *testing.T) {
	ctx := t.Context()
	hub, spoke, hubProject, spokeProject, issue, token := createClaimForwardingPair(t, "claim")
	require.NoError(t, config.WriteFederationCredential(spokeProject.UID, config.FederationCredential{
		HubURL:       hub.URL,
		HubProjectID: hubProject.ID,
		Token:        token,
		Capabilities: "claim",
	}))
	_, err := hub.DB.AcquireClaim(ctx, db.AcquireClaimParams{
		ProjectID: hubProject.ID,
		IssueRef:  issue.ShortID,
		Principal: db.ClaimPrincipal{
			HolderInstanceUID: claimTestOtherSpokeUID,
			Holder:            "other-spoke",
			ClientKind:        "cli",
		},
		ClaimKind: "hard",
		Now:       time.Now().UTC(),
	})
	require.NoError(t, err)

	var status daemontest.ClaimStatusBody
	resp, raw := daemontest.EnvDoRaw(t, spoke, http.MethodGet, claimStatusPath(spokeProject.ID, issue.ShortID), nil, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	require.NoError(t, json.Unmarshal(raw, &status))
	require.True(t, status.Held)
	assert.Equal(t, "other-spoke", status.Holder.Holder)

	cached, err := spoke.DB.ClaimStatus(ctx, spokeProject.ID, issue.ShortID, time.Now().UTC())
	require.NoError(t, err)
	require.True(t, cached.Held)
	assert.Equal(t, "other-spoke", cached.Holder.Holder)
	assert.Equal(t, claimTestOtherSpokeUID, cached.Holder.HolderInstanceUID)
}

func TestClaimStatusForwardDoesNotExpireLocallyStaleLeaseBeforeApplyingRenewal(t *testing.T) {
	ctx := t.Context()
	_, spoke, hubProject, spokeProject, issue, token := createClaimForwardingPair(t, "claim")
	now := time.Now().UTC()
	claimUID, err := katauid.New()
	require.NoError(t, err)
	oldHubNow := now.Add(-2 * time.Minute)
	expiredAt := now.Add(-time.Minute)
	localClaim := showIssueCachedClaim(issue, "remote-holder", oldHubNow.Add(-time.Minute))
	localClaim.ClaimUID = claimUID
	localClaim.ClaimKind = "timed"
	localClaim.HolderInstanceUID = claimTestOtherSpokeUID
	localClaim.ExpiresAt = &expiredAt
	require.NoError(t, spoke.DB.ApplyClaimStatus(ctx, spokeProject.ID, issue.UID, db.ClaimStatus{
		Held: true,
		Holder: db.ClaimPrincipal{
			HolderInstanceUID: claimTestOtherSpokeUID,
			Holder:            "remote-holder",
			ClientKind:        "cli",
		},
		Claim:  localClaim,
		HubNow: oldHubNow,
	}))
	remoteHubNow := now.Add(-time.Second)
	freshExpiresAt := now.Add(10 * time.Minute)
	hubMock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		require.NoError(t, json.NewEncoder(w).Encode(api.ClaimStatusBody{
			Held: true,
			Holder: api.ClaimPrincipalOut{
				HolderInstanceUID: claimTestOtherSpokeUID,
				Holder:            "remote-holder",
				ClientKind:        "cli",
			},
			Claim: &api.IssueClaimOut{
				ClaimUID: claimUID, ProjectID: hubProject.ID, IssueUID: issue.UID,
				Holder: "remote-holder", HolderInstanceUID: claimTestOtherSpokeUID,
				ClientKind: "cli", ClaimKind: "timed", AcquiredAt: oldHubNow.Add(-time.Minute),
				ExpiresAt: &freshExpiresAt, Revision: 2, UpdatedAt: remoteHubNow,
			},
			HubNow: remoteHubNow,
		}))
	}))
	t.Cleanup(hubMock.Close)
	require.NoError(t, config.WriteFederationCredential(spokeProject.UID, config.FederationCredential{
		HubURL: hubMock.URL, HubProjectID: hubProject.ID, Token: token, Capabilities: "claim",
	}))
	setClaimBindingHubURL(t, spoke, spokeProject.ID, hubMock.URL)

	resp, raw := daemontest.EnvDoRaw(t, spoke, http.MethodGet, claimStatusPath(spokeProject.ID, issue.ShortID), nil, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	cached, err := spoke.DB.ClaimStatusReadOnly(ctx, spokeProject.ID, issue.UID, time.Now().UTC())
	require.NoError(t, err)
	require.True(t, cached.Held, "the renewed root lease must replace an expired local cache row")
	require.NotNil(t, cached.Claim)
	assert.Equal(t, claimUID, cached.Claim.ClaimUID)
	assert.True(t, cached.Claim.ExpiresAt.After(time.Now().UTC()))
	var expiredEvents int
	require.NoError(t, spoke.DB.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM events WHERE project_id=? AND issue_uid=? AND type='claim.expired'`,
		spokeProject.ID, issue.UID).Scan(&expiredEvents))
	assert.Zero(t, expiredEvents, "forwarding status must not publish a local expiry for a root lease that was renewed")
}

func TestShowIssueClaimRefreshPreservesDownstreamHolder(t *testing.T) {
	hub, spoke, hubProject, spokeProject, issue, token := createClaimForwardingPair(t, "claim")
	claimUID, err := katauid.New()
	require.NoError(t, err)
	leafUID, err := katauid.New()
	require.NoError(t, err)
	cachedAt := time.Now().UTC().Add(-time.Minute)
	cachedExpiresAt := cachedAt.Add(10 * time.Minute)
	leafHolder := db.ClaimPrincipal{HolderInstanceUID: leafUID, Holder: "leaf-agent", ClientKind: "cli"}
	localClaim := showIssueCachedClaim(issue, leafHolder.Holder, cachedAt)
	localClaim.ClaimUID = claimUID
	localClaim.ClaimKind = "timed"
	localClaim.ExpiresAt = &cachedExpiresAt
	localClaim.HolderInstanceUID = leafHolder.HolderInstanceUID
	localClaim.ClientKind = leafHolder.ClientKind
	require.NoError(t, spoke.DB.ApplyClaimStatus(t.Context(), spokeProject.ID, issue.UID, db.ClaimStatus{
		Held: true, Holder: leafHolder, Claim: localClaim, HubNow: cachedAt,
	}))
	upstreamNow := time.Now().UTC()
	expiresAt := upstreamNow.Add(10 * time.Minute)
	rootHolder := api.ClaimPrincipalOut{
		HolderInstanceUID: spoke.DB.InstanceUID(), Holder: "tester", ClientKind: "relay:v1:upstream",
	}
	rootLease := &api.IssueClaimOut{
		ClaimUID: claimUID, ProjectID: hubProject.ID, IssueUID: issue.UID,
		Holder: rootHolder.Holder, HolderInstanceUID: rootHolder.HolderInstanceUID,
		ClientKind: rootHolder.ClientKind, ClaimKind: "timed", AcquiredAt: cachedAt.Add(-time.Minute),
		ExpiresAt: &expiresAt, Revision: 2, UpdatedAt: upstreamNow,
	}
	hubMock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		require.NoError(t, json.NewEncoder(w).Encode(api.ClaimStatusBody{
			Held: true, Holder: rootHolder, Claim: rootLease, HubNow: upstreamNow,
		}))
	}))
	t.Cleanup(hubMock.Close)
	setClaimBindingHubURL(t, spoke, spokeProject.ID, hubMock.URL)
	configureClaimRelayBinding(t, spoke.DB, spokeProject, hub.DB.InstanceUID(), "tester", "tester")
	require.NoError(t, config.WriteFederationCredential(spokeProject.UID, config.FederationCredential{
		HubURL: hubMock.URL, HubProjectID: hubProject.ID, Token: token, Capabilities: "claim",
	}))
	shown := getShowIssueClaimBody(t, spoke, spokeProject.ID, issue.ShortID)
	require.NotNil(t, shown.Claim)
	assert.Equal(t, leafHolder.Holder, shown.Claim.Holder)
	assert.Equal(t, leafHolder.HolderInstanceUID, shown.Claim.HolderInstanceUID)
	assert.Equal(t, leafHolder.ClientKind, shown.Claim.ClientKind)
	cached, err := spoke.DB.ClaimStatusReadOnly(t.Context(), spokeProject.ID, issue.UID, time.Now().UTC())
	require.NoError(t, err)
	require.True(t, cached.Held)
	assert.Equal(t, leafHolder, cached.Holder)
}

func TestDeniedClaimAcquirePreservesDownstreamHolder(t *testing.T) {
	hub, spoke, hubProject, spokeProject, issue, token := createClaimForwardingPair(t, "claim")
	claimUID, err := katauid.New()
	require.NoError(t, err)
	leafUID, err := katauid.New()
	require.NoError(t, err)
	cachedAt := time.Now().UTC().Add(-time.Minute)
	cachedExpiresAt := cachedAt.Add(10 * time.Minute)
	leafHolder := db.ClaimPrincipal{HolderInstanceUID: leafUID, Holder: "leaf-agent", ClientKind: "cli"}
	localClaim := showIssueCachedClaim(issue, leafHolder.Holder, cachedAt)
	localClaim.ClaimUID = claimUID
	localClaim.ClaimKind = "timed"
	localClaim.ExpiresAt = &cachedExpiresAt
	localClaim.HolderInstanceUID = leafHolder.HolderInstanceUID
	localClaim.ClientKind = leafHolder.ClientKind
	require.NoError(t, spoke.DB.ApplyClaimStatus(t.Context(), spokeProject.ID, issue.UID, db.ClaimStatus{
		Held: true, Holder: leafHolder, Claim: localClaim, HubNow: cachedAt,
	}))
	upstreamNow := time.Now().UTC()
	expiresAt := upstreamNow.Add(10 * time.Minute)
	rootHolder := api.ClaimPrincipalOut{
		HolderInstanceUID: spoke.DB.InstanceUID(), Holder: "tester", ClientKind: "relay:v1:upstream",
	}
	rootLease := &api.IssueClaimOut{
		ClaimUID: claimUID, ProjectID: hubProject.ID, IssueUID: issue.UID,
		Holder: rootHolder.Holder, HolderInstanceUID: rootHolder.HolderInstanceUID,
		ClientKind: rootHolder.ClientKind, ClaimKind: "timed", AcquiredAt: cachedAt.Add(-time.Minute),
		ExpiresAt: &expiresAt, Revision: 2, UpdatedAt: upstreamNow,
	}
	hubMock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		require.NoError(t, json.NewEncoder(w).Encode(api.ClaimActionResponseBody{
			Granted: false, Holder: rootHolder, Lease: rootLease, Claim: rootLease,
		}))
	}))
	t.Cleanup(hubMock.Close)
	setClaimBindingHubURL(t, spoke, spokeProject.ID, hubMock.URL)
	configureClaimRelayBinding(t, spoke.DB, spokeProject, hub.DB.InstanceUID(), "tester", "tester")
	require.NoError(t, config.WriteFederationCredential(spokeProject.UID, config.FederationCredential{
		HubURL: hubMock.URL, HubProjectID: hubProject.ID, Token: token, Capabilities: "claim",
	}))
	var denied daemontest.ClaimResponseBody
	resp := claimPost(t, spoke, spokeProject.ID, issue.ShortID, "claim", map[string]any{
		"holder": "other-leaf-agent", "client_kind": "cli", "claim_kind": "hard",
	}, nil, &denied)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.False(t, denied.Granted)
	assert.Equal(t, leafHolder.Holder, denied.Holder.Holder)
	assert.Equal(t, leafHolder.HolderInstanceUID, denied.Holder.HolderInstanceUID)
	assert.Equal(t, leafHolder.ClientKind, denied.Holder.ClientKind)
	cached, err := spoke.DB.ClaimStatusReadOnly(t.Context(), spokeProject.ID, issue.UID, time.Now().UTC())
	require.NoError(t, err)
	require.True(t, cached.Held)
	assert.Equal(t, leafHolder, cached.Holder)
}

func TestClaimForwardDeniedAcquireCachesHubHolder(t *testing.T) {
	ctx := t.Context()
	hub, spoke, hubProject, spokeProject, issue, token := createClaimForwardingPair(t, "claim")
	require.NoError(t, config.WriteFederationCredential(spokeProject.UID, config.FederationCredential{
		HubURL:       hub.URL,
		HubProjectID: hubProject.ID,
		Token:        token,
		Capabilities: "claim",
	}))
	_, err := hub.DB.AcquireClaim(ctx, db.AcquireClaimParams{
		ProjectID: hubProject.ID,
		IssueRef:  issue.ShortID,
		Principal: db.ClaimPrincipal{
			HolderInstanceUID: claimTestOtherSpokeUID,
			Holder:            "other-spoke",
			ClientKind:        "cli",
		},
		ClaimKind: "hard",
		Now:       time.Now().UTC(),
	})
	require.NoError(t, err)

	var denied daemontest.ClaimResponseBody
	resp := claimPost(t, spoke, spokeProject.ID, issue.ShortID, "claim", map[string]any{
		"holder":      "spoke-cli",
		"client_kind": "cli",
		"claim_kind":  "hard",
	}, nil, &denied)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.False(t, denied.Granted)
	assert.Equal(t, "other-spoke", denied.Holder.Holder)

	cached, err := spoke.DB.ClaimStatus(ctx, spokeProject.ID, issue.ShortID, time.Now().UTC())
	require.NoError(t, err)
	require.True(t, cached.Held)
	assert.Equal(t, "other-spoke", cached.Holder.Holder)
	assert.Equal(t, claimTestOtherSpokeUID, cached.Holder.HolderInstanceUID)
}

func TestClaimForwardCrossOriginRedirectDoesNotReachRedirectTarget(t *testing.T) {
	_, spoke, hubProject, spokeProject, issue, token := createClaimForwardingPair(t, "claim")
	var (
		redirectTargetHit  bool
		redirectTargetAuth string
	)
	redirectTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		redirectTargetHit = true
		redirectTargetAuth = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(redirectTarget.Close)
	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, redirectTarget.URL+r.URL.Path, http.StatusTemporaryRedirect) //nolint:gosec // test server intentionally redirects to another test server.
	}))
	t.Cleanup(redirector.Close)
	require.NoError(t, config.WriteFederationCredential(spokeProject.UID, config.FederationCredential{
		HubURL:       redirector.URL,
		HubProjectID: hubProject.ID,
		Token:        token,
		Capabilities: "claim",
	}))
	setClaimBindingHubURL(t, spoke, spokeProject.ID, redirector.URL)

	var out daemontest.ClaimResponseBody
	resp := claimPost(t, spoke, spokeProject.ID, issue.ShortID, "claim", map[string]any{
		"holder":      "redirect-cli",
		"client_kind": "cli",
		"claim_kind":  "hard",
	}, nil, &out)

	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.True(t, out.Pending)
	assert.False(t, redirectTargetHit)
	assert.Empty(t, redirectTargetAuth)
}

func TestPendingClaimOfflineAcquireEnqueuesAndReleaseDoesNotClearCache(t *testing.T) {
	ctx := t.Context()
	hub, spoke, hubProject, spokeProject, issue, token := createClaimForwardingPair(t, "claim")
	offlineHubURL := fastFailClaimHubURL(t)
	require.NoError(t, config.WriteFederationCredential(spokeProject.UID, config.FederationCredential{
		HubURL:       hub.URL,
		HubProjectID: hubProject.ID,
		Token:        token,
		Capabilities: "claim",
	}))

	var acquired daemontest.ClaimResponseBody
	resp := claimPost(t, spoke, spokeProject.ID, issue.ShortID, "claim", map[string]any{
		"holder":      "spoke-cli",
		"client_kind": "cli",
		"claim_kind":  "hard",
	}, nil, &acquired)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.True(t, acquired.Granted)

	require.NoError(t, config.WriteFederationCredential(spokeProject.UID, config.FederationCredential{
		HubURL:       offlineHubURL,
		HubProjectID: hubProject.ID,
		Token:        token,
		Capabilities: "claim",
	}))
	setClaimBindingHubURL(t, spoke, spokeProject.ID, offlineHubURL)
	resp, raw := daemontest.EnvDoRaw(t, spoke, http.MethodPost, claimActionPath(spokeProject.ID, issue.ShortID, "release"),
		map[string]any{"holder": "spoke-cli", "client_kind": "cli", "reason": "done"}, nil)
	require.Equal(t, http.StatusServiceUnavailable, resp.StatusCode, string(raw))
	cached, err := spoke.DB.ClaimStatus(ctx, spokeProject.ID, issue.ShortID, time.Now().UTC())
	require.NoError(t, err)
	require.True(t, cached.Held)

	var pending daemontest.ClaimResponseBody
	resp = claimPost(t, spoke, spokeProject.ID, issue.ShortID, "claim", map[string]any{
		"holder":      "offline-cli",
		"client_kind": "cli",
		"claim_kind":  "hard",
	}, nil, &pending)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.True(t, pending.Pending)
	assert.False(t, pending.Granted)
	assert.NotEmpty(t, pending.RequestUID)
	assert.True(t, katauid.Valid(pending.RequestUID), "request_uid should be a valid UID")

	var n int
	require.NoError(t, spoke.DB.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM pending_claim_requests
		 WHERE issue_uid = ? AND holder = ? AND rejected_at IS NULL AND resolved_at IS NULL`,
		issue.UID, "tester").Scan(&n))
	assert.Equal(t, 1, n)
}

func TestPendingClaimOfflineAcquireDuplicateReturnsExistingRequest(t *testing.T) {
	ctx := t.Context()
	_, spoke, hubProject, spokeProject, issue, token := createClaimForwardingPair(t, "claim")
	offlineHubURL := fastFailClaimHubURL(t)
	require.NoError(t, config.WriteFederationCredential(spokeProject.UID, config.FederationCredential{
		HubURL:       offlineHubURL,
		HubProjectID: hubProject.ID,
		Token:        token,
		Capabilities: "claim",
	}))
	setClaimBindingHubURL(t, spoke, spokeProject.ID, offlineHubURL)
	body := map[string]any{
		"holder":      "offline-cli",
		"client_kind": "cli",
		"claim_kind":  "hard",
	}

	var first daemontest.ClaimResponseBody
	resp := claimPost(t, spoke, spokeProject.ID, issue.ShortID, "claim", body, nil, &first)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.True(t, first.Pending)
	require.NotEmpty(t, first.RequestUID)

	var second daemontest.ClaimResponseBody
	resp = claimPost(t, spoke, spokeProject.ID, issue.ShortID, "claim", body, nil, &second)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.True(t, second.Pending)
	assert.Equal(t, first.RequestUID, second.RequestUID)

	var n int
	require.NoError(t, spoke.DB.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM pending_claim_requests
		 WHERE issue_uid = ? AND holder = ? AND holder_instance_uid = ?
		   AND rejected_at IS NULL AND resolved_at IS NULL`,
		issue.UID, "tester", spoke.DB.InstanceUID()).Scan(&n))
	assert.Equal(t, 1, n)
}

func TestPendingClaimAcquireMarksUpstreamAcceptance(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		t.Run(fmt.Sprintf("legacy=%t", legacy), func(t *testing.T) {
			ctx := t.Context()
			_, spoke, hubProject, spokeProject, issue, token := createClaimForwardingPair(t, "claim")
			offlineHubURL := fastFailClaimHubURL(t)
			require.NoError(t, config.WriteFederationCredential(spokeProject.UID, config.FederationCredential{HubURL: offlineHubURL, HubProjectID: hubProject.ID, Token: token, Capabilities: "claim"}))
			setClaimBindingHubURL(t, spoke, spokeProject.ID, offlineHubURL)
			body := map[string]any{"holder": "offline-cli", "client_kind": "cli", "claim_kind": "hard"}
			var first daemontest.ClaimResponseBody
			resp := claimPost(t, spoke, spokeProject.ID, issue.ShortID, "claim", body, nil, &first)
			require.Equal(t, http.StatusOK, resp.StatusCode)
			require.True(t, first.Pending)
			require.NotEmpty(t, first.RequestUID)
			if legacy {
				_, err := spoke.DB.ExecContext(ctx, `UPDATE pending_claim_requests SET holder_instance_uid = '' WHERE request_uid = ?`, first.RequestUID)
				require.NoError(t, err)
			}

			hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"pending":true,"request_uid":"upstream-request"}`))
			}))
			t.Cleanup(hub.Close)
			creds := config.FederationCredential{HubURL: hub.URL, HubProjectID: hubProject.ID, Token: token, Capabilities: "claim"}
			require.NoError(t, config.WriteFederationCredential(spokeProject.UID, creds))
			setClaimBindingHubURL(t, spoke, spokeProject.ID, hub.URL)
			var third daemontest.ClaimResponseBody
			resp = claimPost(t, spoke, spokeProject.ID, issue.ShortID, "claim", body, nil, &third)
			require.Equal(t, http.StatusOK, resp.StatusCode)
			require.True(t, third.Pending)
			queued, err := spoke.DB.ListPendingClaimRequests(ctx, spokeProject.ID, 0)
			require.NoError(t, err)
			require.Len(t, queued, 1)
			require.Equal(t, first.RequestUID, queued[0].RequestUID)
			require.True(t, queued[0].AcceptedUpstream)
		})
	}
}

func TestPendingClaimUnixHubOfflineAcquireEnqueues(t *testing.T) {
	ctx := t.Context()
	_, spoke, hubProject, spokeProject, issue, token := createClaimForwardingPair(t, "claim")
	require.NoError(t, config.WriteFederationCredential(spokeProject.UID, config.FederationCredential{
		HubURL:       "http://kata.invalid",
		HubProjectID: hubProject.ID,
		Token:        token,
		Capabilities: "claim",
	}))
	setClaimBindingHubURL(t, spoke, spokeProject.ID, "http://kata.invalid")

	var pending daemontest.ClaimResponseBody
	resp := claimPost(t, spoke, spokeProject.ID, issue.ShortID, "claim", map[string]any{
		"holder":      "offline-cli",
		"client_kind": "cli",
		"claim_kind":  "hard",
	}, nil, &pending)

	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.True(t, pending.Pending)
	assert.False(t, pending.Granted)
	assert.NotEmpty(t, pending.RequestUID)
	var n int
	require.NoError(t, spoke.DB.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM pending_claim_requests
		 WHERE issue_uid = ? AND holder = ? AND rejected_at IS NULL AND resolved_at IS NULL`,
		issue.UID, "tester").Scan(&n))
	assert.Equal(t, 1, n)
}

func createClaimHubIssueInDB(t *testing.T, store *sqlitestore.Store) (db.Project, db.Issue) {
	t.Helper()
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "hub")
	require.NoError(t, err)
	_, err = store.EnableProjectFederation(ctx, project.ID, "tester")
	require.NoError(t, err)
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID,
		Title:     "claim target",
		Author:    "tester",
	})
	require.NoError(t, err)
	return project, issue
}

func createClaimForwardingPair(
	t *testing.T,
	capabilities string,
	hubOptions ...testenv.Option,
) (*testenv.Env, *testenv.Env, db.Project, db.Project, db.Issue, string) {
	t.Helper()
	ctx := t.Context()
	hub := testenv.New(t, hubOptions...)
	hubProject, issue := daemontest.CreateClaimHubIssue(t, hub)
	spoke := testenv.New(t)
	spokeProject, err := spoke.DB.CreateProjectWithUID(ctx, hubProject.Name, hubProject.UID)
	require.NoError(t, err)
	_, err = spoke.DB.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID:            spokeProject.ID,
		Role:                 db.FederationRoleSpoke,
		HubURL:               hub.URL,
		HubProjectID:         hubProject.ID,
		HubProjectUID:        hubProject.UID,
		ReplayHorizonEventID: 1,
		Actor:                "tester",
		Enabled:              true,
		PushEnabled:          true,
	})
	require.NoError(t, err)
	// The spoke replica comes from pulling the hub's issue.created, as it does
	// in production. A separate spoke-side create would be concurrent with the
	// hub's later writes, and within one millisecond the HLC may fold it after
	// them.
	hubCreated, err := hub.DB.EventsAfter(ctx, db.EventsAfterParams{
		ProjectID: hubProject.ID, IssueUID: issue.UID, Types: []string{"issue.created"}, Limit: 1,
	})
	require.NoError(t, err)
	require.Len(t, hubCreated, 1)
	created := hubCreated[0]
	inserted, err := spoke.DB.InsertRemoteEvent(ctx, spokeProject.ID, db.RemoteEvent{
		EventUID: created.UID, OriginInstanceUID: created.OriginInstanceUID,
		ProjectUID: created.ProjectUID, ProjectName: created.ProjectName,
		IssueUID: created.IssueUID, RelatedIssueUID: created.RelatedIssueUID,
		Type: created.Type, Actor: created.Actor,
		HLCPhysicalMS: created.HLCPhysicalMS, HLCCounter: created.HLCCounter,
		ContentHash: created.ContentHash, Payload: jsontext.Value(created.Payload), CreatedAt: created.CreatedAt,
	})
	require.NoError(t, err)
	require.True(t, inserted)
	if err := spoke.DB.MaterializeFederatedProject(ctx, spokeProject.ID); err != nil {
		require.NoError(t, err)
	}
	enrollment := daemontest.CreateClaimEnrollment(t, hub, hubProject.ID, spoke.DB.InstanceUID(), capabilities)
	return hub, spoke, hubProject, spokeProject, issue, enrollment.Token
}

func configureClaimRelayBinding(t *testing.T, store db.Storage, project db.Project, rootUID, upstreamActor, localActor string) {
	t.Helper()
	binding, err := store.FederationBindingByProject(t.Context(), project.ID)
	require.NoError(t, err)
	binding.Actor = upstreamActor
	_, err = store.UpsertFederationBinding(t.Context(), binding)
	require.NoError(t, err)
	public, _, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	require.NoError(t, store.PinRootAuthority(t.Context(), db.RootKeyPin{
		ProjectUID: project.UID, AuthorityUID: rootUID,
		KeyID: db.RootPublicKeyID(public), PublicKey: public,
	}))
	bindingUID, err := katauid.New()
	require.NoError(t, err)
	_, err = store.SetRelayBindingConfig(t.Context(), project.ID, db.RelayBindingConfig{
		ProtocolVersion: db.RelayProtocolVersion, BindingUID: bindingUID,
		UpstreamInstanceUID: rootUID, AuthorityUID: rootUID,
		HubPath: []string{rootUID, store.InstanceUID()}, LocalActor: localActor,
		ServeDownstream: true, ResetEpoch: 1,
	})
	require.NoError(t, err)
}

func setClaimBindingHubURL(t *testing.T, spoke *testenv.Env, projectID int64, hubURL string) {
	t.Helper()
	binding, err := spoke.DB.FederationBindingByProject(t.Context(), projectID)
	require.NoError(t, err)
	binding.HubURL = hubURL
	_, err = spoke.DB.UpsertFederationBinding(t.Context(), binding)
	require.NoError(t, err)
}

func claimPost(
	t *testing.T,
	env *testenv.Env,
	projectID int64,
	ref string,
	action string,
	body any,
	headers map[string]string,
	out any,
) *http.Response {
	t.Helper()
	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, claimActionPath(projectID, ref, action), body, headers)
	if out != nil && resp.StatusCode >= 200 && resp.StatusCode < 300 {
		require.NoError(t, json.Unmarshal(raw, out), string(raw))
	}
	return resp
}

func claimActionPath(projectID int64, ref, action string) string {
	if action == "claim" {
		action = "acquire"
	}
	return daemontest.IssuePathRef(projectID, ref, "lease/actions/"+action)
}

func fastFailClaimHubURL(t *testing.T) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hijacker, ok := w.(http.Hijacker)
		if !ok {
			http.Error(w, "hijacking unsupported", http.StatusInternalServerError)
			return
		}
		conn, _, err := hijacker.Hijack()
		if err != nil {
			return
		}
		_ = conn.Close()
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func claimStatusPath(projectID int64, ref string) string {
	return daemontest.IssuePathRef(projectID, ref, "lease")
}

func TestExpiredQueuedClaimIsNotGrantedOrForwarded(t *testing.T) {
	for _, target := range []string{"hub", "spoke"} {
		t.Run(target, func(t *testing.T) {
			hub, spoke, hubProject, spokeProject, issue, token := createClaimForwardingPair(t, "claim")
			hubURL := hub.URL
			if target == "spoke" {
				hubURL = fastFailClaimHubURL(t)
				setClaimBindingHubURL(t, spoke, spokeProject.ID, hubURL)
			}
			require.NoError(t, config.WriteFederationCredential(spokeProject.UID, config.FederationCredential{
				HubURL: hubURL, HubProjectID: hubProject.ID, Token: token, Capabilities: "claim",
			}))
			env, projectID := hub, hubProject.ID
			if target == "spoke" {
				env, projectID = spoke, spokeProject.ID
			}
			resp := claimPost(t, env, projectID, issue.ShortID, "claim", map[string]any{
				"holder": "agent", "client_kind": "cli", "claim_kind": "timed", "ttl_seconds": 300, "queued_age_seconds": 360,
			}, nil, nil)
			require.Equal(t, http.StatusConflict, resp.StatusCode)
			status, err := hub.DB.ClaimStatusReadOnly(t.Context(), hubProject.ID, issue.UID, time.Now().UTC())
			require.NoError(t, err)
			assert.False(t, status.Held)
		})
	}
}

func TestClaimContributionAuthenticatesBeforeValidation(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("admin-token"))
	project, issue := daemontest.CreateClaimHubIssue(t, env)
	path := daemontest.IssuePathRef(project.ID, issue.ShortID, "lease/actions/acquire")
	body := map[string]any{"holder": "coordinator", "client_kind": "cli", "claim_kind": "hard"}
	for _, token := range []string{"", "invalid-token", "admin-token"} {
		t.Run("token="+token, func(t *testing.T) {
			headers := daemontest.Bearer(token)
			if token == "" {
				delete(headers, "Authorization")
			}
			baseline, _ := daemontest.EnvDoRaw(t, env, http.MethodPost, path, body, headers)
			headers["X-Kata-Teammate"] = "bad/handle"
			before, err := env.DB.EventsAfter(t.Context(), db.EventsAfterParams{ProjectID: project.ID, Limit: 100})
			require.NoError(t, err)
			response, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, path, body, headers)
			if token == "admin-token" {
				require.Equal(t, http.StatusOK, baseline.StatusCode)
				require.Equal(t, http.StatusBadRequest, response.StatusCode, string(raw))
				require.Contains(t, string(raw), "invalid_teammate")
				after, err := env.DB.EventsAfter(t.Context(), db.EventsAfterParams{ProjectID: project.ID, Limit: 100})
				require.NoError(t, err)
				require.Equal(t, before, after, "invalid contribution must not mutate the issue")
			} else {
				require.Contains(t, []int{http.StatusUnauthorized, http.StatusForbidden}, baseline.StatusCode)
				require.Equal(t, baseline.StatusCode, response.StatusCode, string(raw))
			}
		})
	}
}

func TestClaimContributionValidAndEmpty(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("admin-token"))
	project, issue := daemontest.CreateClaimHubIssue(t, env)
	for _, tc := range []struct{ action, handle string }{{"acquire", "worker-1"}, {"release", ""}} {
		headers := daemontest.Bearer("admin-token")
		headers["X-Kata-Teammate"] = tc.handle
		response, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, daemontest.IssuePathRef(project.ID, issue.ShortID, "lease/actions/"+tc.action),
			map[string]any{"holder": "coordinator", "client_kind": "cli", "claim_kind": "hard"}, headers)
		require.Equal(t, http.StatusOK, response.StatusCode, string(raw))
		var result api.ClaimActionResponseBody
		require.NoError(t, json.Unmarshal(raw, &result))
		require.NotNil(t, result.Event)
		if tc.handle == "" {
			require.NotContains(t, result.Event.Payload, "attributed_teammate")
		} else {
			require.Contains(t, result.Event.Payload, `"attributed_teammate":"worker-1"`)
		}
	}
}
