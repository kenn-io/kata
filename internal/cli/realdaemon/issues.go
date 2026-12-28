package realdaemon

import (
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/testenv"
	"go.kenn.io/kata/pkg/client/generated"
)

// SetIssueMetadata stores one metadata value through the API, for tests of
// commands other than kata meta.
func SetIssueMetadata(t *testing.T, env *testenv.Env, projectID int64, ref, key string, value any) {
	t.Helper()
	resp, err := clitest.APIClient(t, env.URL).PatchIssueMetadataWithResponse(t.Context(), &generated.PatchIssueMetadataRequestOptions{
		PathParams: &generated.PatchIssueMetadataPath{ProjectID: projectID, Ref: ref},
		Body:       &generated.PatchIssueMetadataBody{Actor: new("tester"), Patch: map[string]any{key: value}},
	})
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(resp.Body))
}

// ClaimIssue assigns an issue to actor for ttl through the API.
func ClaimIssue(t *testing.T, env *testenv.Env, projectID int64, ref, actor string, ttl time.Duration) {
	t.Helper()
	resp, err := clitest.APIClient(t, env.URL).ClaimIssueWithResponse(t.Context(), &generated.ClaimIssueRequestOptions{
		PathParams: &generated.ClaimIssuePath{ProjectID: projectID, Ref: ref},
		Body:       &generated.ClaimIssueBody{Actor: &actor, TTLSeconds: new(int64(ttl.Seconds()))},
	})
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(resp.Body))
}

// CloseIssue closes an issue as done through the API.
func CloseIssue(t *testing.T, env *testenv.Env, projectID int64, ref, actor string) {
	t.Helper()
	resp, err := clitest.APIClient(t, env.URL).CloseIssueWithResponse(t.Context(), &generated.CloseIssueRequestOptions{
		PathParams: &generated.CloseIssuePath{ProjectID: projectID, Ref: ref},
		Body: &generated.CloseIssueBody{
			Actor: &actor, Reason: new(generated.CloseActionRequestBodyReason("done")),
			Message:  new("Completed the example work and checked its result."),
			Evidence: []generated.Evidence{{Type: "commit", Sha: new("deadbeef")}},
		},
	})
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(resp.Body))
}

// ReopenIssue reopens a closed issue through the API.
func ReopenIssue(t *testing.T, env *testenv.Env, projectID int64, ref string) {
	t.Helper()
	resp, err := clitest.APIClient(t, env.URL).ReopenIssueWithResponse(t.Context(), &generated.ReopenIssueRequestOptions{
		PathParams: &generated.ReopenIssuePath{ProjectID: projectID, Ref: ref},
		Body:       &generated.ReopenIssueBody{Actor: new("tester")},
	})
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(resp.Body))
}
