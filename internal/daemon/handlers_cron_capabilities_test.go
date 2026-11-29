package daemon_test

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

func TestCronCapabilitiesEmptyProjectReadOnly(t *testing.T) {
	env := testenv.New(t, testenv.WithInsecureReadonly())
	project, err := env.DB.CreateProject(t.Context(), "spoke-project")
	require.NoError(t, err)
	before, err := env.DB.UIEventCursor(t.Context())
	require.NoError(t, err)
	response, raw := envDoRaw(t, env, http.MethodGet, fmt.Sprintf("/api/v1/projects/%d/cron/capabilities", project.ID), nil, nil)
	require.Equalf(t, 200, response.StatusCode, "%s", raw)
	require.Equal(t, db.SupportedEventFeatures, response.Header.Get(db.EventFeaturesHeader))
	var body struct {
		EventFeatures []string `json:"event_features"`
	}
	require.NoError(t, json.Unmarshal(raw, &body))
	require.Equal(t, []string{"cron_v1"}, body.EventFeatures)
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
	calls     []daemon.HostOperation
}

func (h *capabilitiesReadHost) Authorize(_ context.Context, r daemon.HostAccessRequest) (daemon.HostAccessDecision, error) {
	h.calls = append(h.calls, r.Operation)
	if r.Operation.Policy.Mutation || len(r.Operation.ProjectIDs) != 1 || r.Operation.ProjectIDs[0] != h.projectID {
		return daemon.HostAccessDecision{}, daemon.ErrHostAccessDenied
	}
	return daemon.HostAccessDecision{TransactionFence: allowFence}, nil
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
	host := &capabilitiesReadHost{projectID: project.ID}
	server := daemon.NewServer(daemon.ServerConfig{DB: env.DB, HostAccess: host})
	t.Cleanup(func() { require.NoError(t, server.Close()) })
	for _, tc := range []struct {
		id   int64
		want int
	}{{project.ID, 200}, {other.ID, 404}} {
		request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, fmt.Sprintf("/api/v1/projects/%d/cron/capabilities", tc.id), nil)
		request = request.WithContext(daemon.WithPrincipal(request.Context(), daemon.Principal{Kind: daemon.PrincipalHost, Subject: "reader", Actor: "reader"}))
		recorder := httptest.NewRecorder()
		server.Handler().ServeHTTP(recorder, request)
		require.Equalf(t, tc.want, recorder.Code, "%s", recorder.Body.String())
		if tc.want == 200 {
			var capabilities api.CronCapabilitiesResponse
			require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &capabilities.Body))
			// No cron policy is stored, so the default grants admit the caller.
			require.Equal(t, db.CronAccess{Define: true, Observe: true}, capabilities.Body.Access)
		}
	}
	require.Len(t, host.calls, 2)
	require.Equal(t, "getCronCapabilities", host.calls[0].ID)
	require.False(t, host.calls[0].Policy.Mutation)
}

// Effective grants intersect the existing pull-only spoke write gate.
func TestCronCapabilitiesPullOnlySpoke(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("tok"))
	project := seedProject(t, env, "spoke-project")
	binding, err := env.DB.UpsertFederationBinding(t.Context(), db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: "https://daemon.example", HubProjectID: 42, HubProjectUID: project.UID, Enabled: true, Actor: "operator"})
	require.NoError(t, err)
	for _, push := range []bool{false, true} {
		binding.PushEnabled = push
		_, err = env.DB.UpsertFederationBinding(t.Context(), binding)
		require.NoError(t, err)
		code, raw := cronHTTP(t, env, http.MethodGet, fmt.Sprintf("/api/v1/projects/%d/cron/capabilities", project.ID), nil)
		require.Equal(t, 200, code, string(raw))
		var capabilities api.CronCapabilitiesResponse
		require.NoError(t, json.Unmarshal(raw, &capabilities.Body))
		require.Equal(t, db.CronAccess{Define: push, Observe: push}, capabilities.Body.Access)
	}
}

// grantHost allows project-scoped reads and denies every mutation, so a
// capabilities answer can be compared with the host's own write decision.
type grantHost struct {
	mu        sync.Mutex
	reads     int
	mutations int
}

func (h *grantHost) Authorize(_ context.Context, r daemon.HostAccessRequest) (daemon.HostAccessDecision, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if r.Operation.Policy.Mutation {
		h.mutations++
		return daemon.HostAccessDecision{}, daemon.ErrHostAccessDenied
	}
	h.reads++
	return daemon.HostAccessDecision{TransactionFence: allowFence}, nil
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
	host := &grantHost{}
	server := daemon.NewServer(daemon.ServerConfig{DB: env.DB, HostAccess: host})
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
		request = request.WithContext(daemon.WithPrincipal(request.Context(), daemon.Principal{Kind: daemon.PrincipalHost, Subject: actor, Actor: actor}))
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
	t.Run("reads invoke no mutation authorization", func(t *testing.T) {
		host.mu.Lock()
		defer host.mu.Unlock()
		require.Equal(t, 2, host.reads)
		require.Zero(t, host.mutations)
	})
	t.Run("host still denies the write", func(t *testing.T) {
		body := map[string]any{"actor": "member", "name": "Example job", "definition": cronHTTPDefinition(t)}
		code, raw := do("member", http.MethodPost, fmt.Sprintf("/api/v1/projects/%d/cron/jobs", project.ID), body)
		require.Equal(t, 404, code, string(raw))
		host.mu.Lock()
		defer host.mu.Unlock()
		require.Positive(t, host.mutations)
		jobs, err := env.DB.ListCronJobs(t.Context(), db.CronList{ProjectID: project.ID})
		require.NoError(t, err)
		require.Empty(t, jobs)
	})
}
