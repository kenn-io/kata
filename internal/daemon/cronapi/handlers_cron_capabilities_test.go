package cronapi_test

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/agentsview"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/feddb"
	"go.kenn.io/kata/internal/testenv"
)

func TestCronCapabilitiesEmptyProjectReadOnly(t *testing.T) {
	env := testenv.New(t, testenv.WithInsecureReadonly())
	project, err := env.DB.CreateProject(t.Context(), "spoke-project")
	require.NoError(t, err)
	before, err := env.DB.UIEventCursor(t.Context())
	require.NoError(t, err)
	response, raw := daemontest.EnvDoRaw(t, env, http.MethodGet, fmt.Sprintf("/api/v1/projects/%d/cron/capabilities", project.ID), nil, nil)
	require.Equalf(t, 200, response.StatusCode, "%s", raw)
	require.Equal(t, feddb.SupportedEventFeatures, response.Header.Get(feddb.EventFeaturesHeader))
	var body struct {
		EventFeatures []string `json:"event_features"`
	}
	require.NoError(t, json.Unmarshal(raw, &body))
	require.ElementsMatch(t, []string{feddb.CronRunSummaryV2Feature, db.CronEventFeature, feddb.CronRunSkippedEventFeature, feddb.CronRunSessionsEventFeature, feddb.CronWorkflowArgvEventFeature}, body.EventFeatures)
	require.Contains(t, string(raw), project.UID)
	var capabilities api.CronCapabilitiesResponse
	require.NoError(t, json.Unmarshal(raw, &capabilities.Body))
	require.Equal(t, db.CronAccess{}, capabilities.Body.Access)
	after, err := env.DB.UIEventCursor(t.Context())
	require.NoError(t, err)
	require.Equal(t, before, after)
}

type capabilitiesReadHost struct {
	projectID int64
	calls     []httpd.HostOperation
}

func (h *capabilitiesReadHost) Authorize(_ context.Context, r httpd.HostAccessRequest) (httpd.HostAccessDecision, error) {
	h.calls = append(h.calls, r.Operation)
	if r.Operation.Policy.Mutation || len(r.Operation.ProjectIDs) != 1 || r.Operation.ProjectIDs[0] != h.projectID {
		return httpd.HostAccessDecision{}, httpd.ErrHostAccessDenied
	}
	return httpd.HostAccessDecision{TransactionFence: allowFence}, nil
}

// allowFence is the read decision's fence: hosted grant evaluation reads inside
// a transaction, and every successful host decision must carry a fence.
func allowFence(context.Context, db.Transaction) error { return nil }

func TestCronCapabilitiesProjectScopedHostRead(t *testing.T) {
	env := testenv.New(t)
	project, err := env.DB.CreateProject(t.Context(), "spoke-project")
	require.NoError(t, err)
	other, err := env.DB.CreateProject(t.Context(), "other-project")
	require.NoError(t, err)
	service, err := agentsview.NewService(config.ResolvedAgentsView{}, false)
	require.NoError(t, err)
	for _, op := range []struct {
		method, path, body, id string
		allowed                int
	}{
		{http.MethodGet, "/api/v1/projects/%d/cron/capabilities", "", "getCronCapabilities", http.StatusOK},
		{http.MethodPost, "/api/v1/projects/%d/cron/jobs/validate", `{"name":"Inspect","definition":{"version":1,"kind":"job","enabled":true,"trigger":{"kind":"manual"},"action":{"kind":"execute","prompt":"Review"},"issue":{"kind":"per-run","title":"Review"},"overlap":"forbid","catchup":"latest"}}`, "validateCronJob", http.StatusOK},
		{http.MethodGet, fmt.Sprintf("/api/v1/projects/%%d/cron/runs/%s/usage", daemontest.CronHTTPUID(t)), "", "getCronRunUsage", http.StatusServiceUnavailable},
	} {
		t.Run(op.id, func(t *testing.T) {
			host := &capabilitiesReadHost{projectID: project.ID}
			server := testenv.NewServer(httpd.Config{DB: env.DB, HostAccess: host, AgentsView: service})
			t.Cleanup(func() { require.NoError(t, server.Close()) })
			for _, tc := range []struct {
				id   int64
				want int
			}{{project.ID, op.allowed}, {other.ID, http.StatusNotFound}} {
				request := httptest.NewRequestWithContext(t.Context(), op.method, fmt.Sprintf(op.path, tc.id), strings.NewReader(op.body))
				if op.body != "" {
					request.Header.Set("Content-Type", "application/json")
				}
				request = request.WithContext(httpd.WithPrincipal(request.Context(), httpd.Principal{Kind: httpd.PrincipalHost, Subject: "reader", Actor: "reader"}))
				recorder := httptest.NewRecorder()
				server.Handler().ServeHTTP(recorder, request)
				require.Equalf(t, tc.want, recorder.Code, "%s", recorder.Body.String())
				if op.id == "getCronCapabilities" && tc.want == http.StatusOK {
					var capabilities api.CronCapabilitiesResponse
					require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &capabilities.Body))
					// No cron policy is stored, so the default grants admit the caller.
					require.Equal(t, db.CronAccess{Define: true, Observe: true}, capabilities.Body.Access)
				}
			}
			require.Len(t, host.calls, 2)
			require.Equal(t, op.id, host.calls[0].ID)
			require.Equal(t, "read", string(host.calls[0].Policy.Capability))
			require.False(t, host.calls[0].Policy.Mutation)
		})
	}
}

// Effective grants intersect the existing pull-only spoke write gate.
func TestCronCapabilitiesPullOnlySpoke(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("tok"))
	project := daemontest.SeedProject(t, env, "spoke-project")
	binding, err := env.DB.UpsertFederationBinding(t.Context(), db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: "https://daemon.example", HubProjectID: 42, HubProjectUID: project.UID, Enabled: true, Actor: "operator"})
	require.NoError(t, err)
	for _, push := range []bool{false, true} {
		binding.PushEnabled = push
		_, err = env.DB.UpsertFederationBinding(t.Context(), binding)
		require.NoError(t, err)
		code, raw := daemontest.CronHTTP(t, env, http.MethodGet, fmt.Sprintf("/api/v1/projects/%d/cron/capabilities", project.ID), nil)
		require.Equal(t, 200, code, string(raw))
		var capabilities api.CronCapabilitiesResponse
		require.NoError(t, json.Unmarshal(raw, &capabilities.Body))
		require.Equal(t, db.CronAccess{Define: push, Observe: push}, capabilities.Body.Access)
	}
}

// grantHost allows project-scoped reads and denies every mutation, so a
// capabilities answer can be compared with the host's own write decision.
type grantHost struct{}

func (grantHost) Authorize(_ context.Context, r httpd.HostAccessRequest) (httpd.HostAccessDecision, error) {
	if r.Operation.Policy.Mutation {
		return httpd.HostAccessDecision{}, httpd.ErrHostAccessDenied
	}
	return httpd.HostAccessDecision{TransactionFence: allowFence}, nil
}

// Hosted callers see the daemon's cron grants; the host controller still
// authorizes each write independently of those values.
func TestCronCapabilitiesHostedCallerGrants(t *testing.T) {
	env := testenv.New(t)
	project, err := env.DB.CreateProject(t.Context(), "spoke-project")
	require.NoError(t, err)
	team, _, err := env.DB.CreateTeam(t.Context(), "cron-definers", "owner")
	require.NoError(t, err)
	_, err = env.DB.SetTeamMembership(t.Context(), team.UID, "member", true, "owner")
	require.NoError(t, err)
	_, _, err = env.DB.SetCronAccessPolicy(t.Context(), db.ProjectCronAccessPolicy{
		ProjectUID: project.UID,
		Define:     db.CronGrant{Mode: "teams", TeamUIDs: []string{team.UID}},
		Observe:    db.CronGrant{Mode: "teams", TeamUIDs: []string{}},
	}, "owner")
	require.NoError(t, err)
	host := grantHost{}
	server := testenv.NewServer(httpd.Config{DB: env.DB, HostAccess: host})
	t.Cleanup(func() { require.NoError(t, server.Close()) })
	do := func(actor, method, path string, body any) (int, []byte) {
		var reader io.Reader
		if body != nil {
			data, err := json.Marshal(body)
			require.NoError(t, err)
			reader = bytes.NewReader(data)
		}
		request := httptest.NewRequestWithContext(t.Context(), method, path, reader)
		if body != nil {
			request.Header.Set("Content-Type", "application/json")
		}
		request = request.WithContext(httpd.WithPrincipal(request.Context(), httpd.Principal{Kind: httpd.PrincipalHost, Subject: actor, Actor: actor}))
		recorder := httptest.NewRecorder()
		server.Handler().ServeHTTP(recorder, request)
		return recorder.Code, recorder.Body.Bytes()
	}
	capabilitiesPath := fmt.Sprintf("/api/v1/projects/%d/cron/capabilities", project.ID)
	access := func(actor string) db.CronAccess {
		code, raw := do(actor, http.MethodGet, capabilitiesPath, nil)
		require.Equal(t, 200, code, string(raw))
		var capabilities api.CronCapabilitiesResponse
		require.NoError(t, json.Unmarshal(raw, &capabilities.Body))
		return capabilities.Body.Access
	}
	t.Run("granted team member", func(t *testing.T) {
		require.Equal(t, db.CronAccess{Define: true, Observe: false}, access("member"))
	})
	t.Run("non-member is denied the grant", func(t *testing.T) {
		require.Equal(t, db.CronAccess{}, access("outsider"))
	})
	t.Run("host still denies the write", func(t *testing.T) {
		body := map[string]any{"actor": "member", "name": "Example job", "definition": daemontest.CronHTTPDefinition(t)}
		code, raw := do("member", http.MethodPost, fmt.Sprintf("/api/v1/projects/%d/cron/jobs", project.ID), body)
		require.Equal(t, 404, code, string(raw))
		jobs, err := env.DB.ListCronJobs(t.Context(), db.CronList{ProjectID: project.ID})
		require.NoError(t, err)
		require.Empty(t, jobs)
	})
}

func TestCronCapabilitiesUnauthenticatedPrivateNetworkWrites(t *testing.T) {
	env := testenv.New(t)
	project, err := env.DB.CreateProject(t.Context(), "spoke-project")
	require.NoError(t, err)
	team, _, err := env.DB.CreateTeam(t.Context(), "cron-team", "owner")
	require.NoError(t, err)

	server := testenv.NewServer(httpd.Config{
		DB:   env.DB,
		Auth: config.AuthConfig{AllowUnauthenticatedPrivateNetworkWrites: true},
	})
	t.Cleanup(func() { require.NoError(t, server.Close()) })

	getCapabilities := func() db.CronAccess {
		t.Helper()
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, fmt.Sprintf("/api/v1/projects/%d/cron/capabilities", project.ID), nil)
		req.RemoteAddr = "192.168.1.10:43210"
		req = req.WithContext(context.WithValue(req.Context(), http.LocalAddrContextKey, &net.TCPAddr{IP: net.ParseIP("192.168.1.20"), Port: 7777}))
		rec := httptest.NewRecorder()
		server.Handler().ServeHTTP(rec, req)
		require.Equalf(t, http.StatusOK, rec.Code, "%s", rec.Body.String())
		var capabilities api.CronCapabilitiesResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &capabilities.Body))
		return capabilities.Body.Access
	}

	// Default policy allows everyone on both define and observe.
	require.Equal(t, db.CronAccess{Define: true, Observe: true}, getCapabilities())

	// Mixed policy: unrestricted define stays allowed, team-only observe is denied without an identity.
	policy, _, err := env.DB.SetCronAccessPolicy(t.Context(), db.ProjectCronAccessPolicy{
		ProjectUID: project.UID,
		Define:     db.CronGrant{Mode: "any"},
		Observe:    db.CronGrant{Mode: "teams", TeamUIDs: []string{team.UID}},
	}, "owner")
	require.NoError(t, err)
	require.Equal(t, db.CronAccess{Define: true, Observe: false}, getCapabilities())

	// Team-only policy denies both grants without an identity.
	_, _, err = env.DB.SetCronAccessPolicy(t.Context(), db.ProjectCronAccessPolicy{
		ProjectUID: project.UID,
		Define:     db.CronGrant{Mode: "teams", TeamUIDs: []string{team.UID}},
		Observe:    db.CronGrant{Mode: "teams", TeamUIDs: []string{team.UID}},
		Revision:   policy.Revision,
	}, "owner")
	require.NoError(t, err)
	require.Equal(t, db.CronAccess{}, getCapabilities())

	// Read-only callers remain denied even when grants are unrestricted.
	_, _, err = env.DB.SetCronAccessPolicy(t.Context(), db.ProjectCronAccessPolicy{
		ProjectUID: project.UID,
		Define:     db.CronGrant{Mode: "any"},
		Observe:    db.CronGrant{Mode: "any"},
		Revision:   policy.Revision + 1,
	}, "owner")
	require.NoError(t, err)
	roServer := testenv.NewServer(httpd.Config{DB: env.DB, InsecureReadonly: true})
	t.Cleanup(func() { require.NoError(t, roServer.Close()) })
	roReq := httptest.NewRequestWithContext(t.Context(), http.MethodGet, fmt.Sprintf("/api/v1/projects/%d/cron/capabilities", project.ID), nil)
	roReq.RemoteAddr = "192.168.1.10:43210"
	roReq = roReq.WithContext(context.WithValue(roReq.Context(), http.LocalAddrContextKey, &net.TCPAddr{IP: net.ParseIP("192.168.1.20"), Port: 7777}))
	roRec := httptest.NewRecorder()
	roServer.Handler().ServeHTTP(roRec, roReq)
	require.Equalf(t, http.StatusOK, roRec.Code, "%s", roRec.Body.String())
	var roCapabilities api.CronCapabilitiesResponse
	require.NoError(t, json.Unmarshal(roRec.Body.Bytes(), &roCapabilities.Body))
	require.Equal(t, db.CronAccess{}, roCapabilities.Body.Access)
}
