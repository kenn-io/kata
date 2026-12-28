package claimapi_test

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

func TestMovedIssueLeaseRoutesUseCurrentIdentity(t *testing.T) {
	for _, refKind := range []string{"short ID", "ULID"} {
		for _, action := range []string{"claim", "renew", "release", "status"} {
			t.Run(refKind+"/"+action, func(t *testing.T) {
				env := testenv.New(t)
				source, target, issue := daemontest.MoveLocalIssueForLeaseTests(t, env)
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

func TestMovedIssueLeaseRejectsFormerProjectEnrollment(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("owner-token"))
	source, target, issue := daemontest.MoveLocalIssueForLeaseTests(t, env)
	enrollment := daemontest.CreateClaimEnrollment(t, env, source.ID, daemontest.FederationTestSpokeUID, "claim")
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

func TestMovedIssueLeaseAllowsEnrollmentAuthorizedForBothProjects(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("owner-token"))
	source, _, issue := daemontest.MoveLocalIssueForLeaseTests(t, env)
	enrollment, err := env.DB.CreateFederationEnrollment(t.Context(), db.CreateFederationEnrollmentParams{Token: "example-enrollment-token", SpokeInstanceUID: daemontest.FederationTestSpokeUID, Capabilities: "claim", Actor: "tester"})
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
