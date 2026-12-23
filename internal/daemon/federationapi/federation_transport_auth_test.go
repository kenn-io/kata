package federationapi_test

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

// TestFederationIngestAuthorizesOncePerRequest pins the preauthorization cache
// hit on the ingest path. The body-bearing route is authorized by middleware
// before Huma reads the body; the handler must reuse that decision instead of
// re-running it. A second evaluation is invisible in the response, so only a
// call count catches it.
func TestFederationIngestAuthorizesOncePerRequest(t *testing.T) {
	access := &daemontest.CountingFederationAccess{}
	env := testenv.New(t, func(cfg *httpd.Config) {
		cfg.HostFederationAccess = access
	})
	project := daemontest.CreateFederatedHubProject(t, env, "hub-project")
	created, err := env.DB.CreateFederationEnrollment(t.Context(), db.CreateFederationEnrollmentParams{ //nolint:gosec // test-only bearer token
		Token:            "ingest-once-token",
		SpokeInstanceUID: daemontest.FederationTestSpokeUID,
		ProjectID:        &project.ID,
		Capabilities:     "pull,push",
		Actor:            "tester",
	})
	require.NoError(t, err)

	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost,
		daemontest.ProjectPath(project.ID)+"/federation/events:ingest",
		daemontest.FederationIngestBody(), daemontest.Bearer(created.Token))
	require.Equal(t, http.StatusOK, resp.StatusCode, "ingest response: %s", raw)

	evaluated := access.Snapshot()
	require.Lenf(t, evaluated, 1,
		"ingest must evaluate federation authorization once; got %d evaluations", len(evaluated))
	assert.Equal(t,
		httpd.HostFederationOperation{ID: "ingestFederationProjectEvents", Mutation: true},
		evaluated[0])
}

// TestFederationPollAuthorizesBeforeAndAfterRead checks the handler's initial
// authorization and its final reauthorization before returning the page.
func TestFederationPollAuthorizesBeforeAndAfterRead(t *testing.T) {
	access := &daemontest.CountingFederationAccess{}
	env := testenv.New(t, func(cfg *httpd.Config) {
		cfg.HostFederationAccess = access
	})
	project := daemontest.CreateFederatedHubProject(t, env, "hub-project")
	created, err := env.DB.CreateFederationEnrollment(t.Context(), db.CreateFederationEnrollmentParams{ //nolint:gosec // test-only bearer token
		Token:            "poll-once-token",
		SpokeInstanceUID: daemontest.FederationTestSpokeUID,
		ProjectID:        &project.ID,
		Capabilities:     "pull",
		Actor:            "tester",
	})
	require.NoError(t, err)

	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodGet,
		daemontest.ProjectPath(project.ID)+"/federation/events?after_id=0", nil, daemontest.Bearer(created.Token))
	require.Equal(t, http.StatusOK, resp.StatusCode, "poll response: %s", raw)

	evaluated := access.Snapshot()
	assert.Equal(t, []httpd.HostFederationOperation{
		{ID: "pollFederationProjectEvents"},
		{ID: "pollFederationProjectEvents"},
	}, evaluated)
}
