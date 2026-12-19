package daemon_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

func decodeFederationProjects(t *testing.T, raw []byte) []api.ProjectOut {
	t.Helper()
	var parsed api.ListProjectsResponse
	require.NoError(t, json.Unmarshal(raw, &parsed.Body), string(raw))
	return parsed.Body.Projects
}

func federationHTTPFixture(t *testing.T) (*httptest.Server, testDBHandle, map[string]db.Project) {
	t.Helper()
	t.Setenv("KATA_HOME", t.TempDir())
	h := openTestDB(t)
	ctx := t.Context()
	projects := map[string]db.Project{}
	for _, name := range []string{"alpha", "beta", "gamma", "delta"} {
		p, err := h.db.CreateProject(ctx, name)
		require.NoError(t, err)
		projects[name] = p
	}
	_, err := h.db.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID: projects["beta"].ID, Role: db.FederationRoleHub, HubProjectUID: projects["beta"].UID, Enabled: true,
	})
	require.NoError(t, err)
	_, err = h.db.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID: projects["gamma"].ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example/url-canary",
		HubProjectID: 5, HubProjectUID: "00000000000000000000000077", Actor: "actor-canary", Enabled: true,
	})
	require.NoError(t, err)
	require.NoError(t, h.db.RecordFederationSyncPullSuccess(ctx, projects["gamma"].ID, time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC)))
	require.NoError(t, h.db.RecordFederationSyncError(ctx, projects["gamma"].ID, assert.AnError, time.Date(2026, 8, 2, 12, 0, 0, 0, time.UTC)))
	ts := startTestServer(t, daemon.ServerConfig{DB: h.db, StartedAt: h.now})
	return ts, h, projects
}

func TestListProjects_FederationOmittedByDefault(t *testing.T) {
	ts, _, _ := federationHTTPFixture(t)
	for _, path := range []string{"/api/v1/projects", "/api/v1/projects?include=stats,aliases", "/api/v1/projects?include=federations"} {
		body := getBody(t, ts, path)
		assert.NotContains(t, body, `"federation"`, path)
	}
}

func TestListProjects_FederationSummaryForEveryProject(t *testing.T) {
	ts, h, _ := federationHTTPFixture(t)
	eventsBefore, err := h.db.MaxEventID(t.Context())
	require.NoError(t, err)

	body := getBody(t, ts, "/api/v1/projects?include=federation")
	parsed := decodeFederationProjects(t, []byte(body))
	require.Len(t, parsed, 4)
	byName := map[string]*api.ProjectFederationSummaryOut{}
	for _, p := range parsed {
		require.NotNil(t, p.Federation, "%s must carry a summary, including standalone", p.Name)
		byName[p.Name] = p.Federation
	}
	assert.Equal(t, "standalone", byName["alpha"].Role)
	assert.Equal(t, "unconfigured", byName["alpha"].ConnectionState)
	assert.Equal(t, "standalone", byName["delta"].Role)
	assert.Equal(t, "root", byName["beta"].Role)
	assert.Equal(t, "enabled", byName["beta"].ConnectionState)
	assert.Equal(t, h.db.InstanceUID(), byName["beta"].RootAuthorityUID)
	gamma := byName["gamma"]
	assert.Equal(t, "leaf", gamma.Role)
	assert.Equal(t, "offline", gamma.ConnectionState, "error newer than the last success")
	require.NotNil(t, gamma.Upstream)
	assert.Equal(t, "00000000000000000000000077", gamma.Upstream.ProjectUID)
	assert.Equal(t, "unknown", gamma.Upstream.Catalog.Status, "no recorded credential")
	require.NotNil(t, gamma.LastSuccessfulSyncAt)

	// null, not omitted, when no success is recorded.
	var raw struct {
		Projects []struct {
			Federation map[string]json.RawMessage `json:"federation"`
		} `json:"projects"`
	}
	require.NoError(t, json.Unmarshal([]byte(body), &raw))
	for _, p := range raw.Projects {
		assert.Contains(t, p.Federation, "last_successful_sync_at")
	}
	assert.Contains(t, body, `"last_successful_sync_at":null`)
	for _, canary := range []string{"url-canary", "actor-canary", "hub.example", assert.AnError.Error()} {
		assert.NotContains(t, body, canary)
	}

	eventsAfter, err := h.db.MaxEventID(t.Context())
	require.NoError(t, err)
	assert.Equal(t, eventsBefore, eventsAfter, "reading a summary records no events")
}

func TestListProjects_FederationComposesWithOtherIncludes(t *testing.T) {
	ts, h, projects := federationHTTPFixture(t)
	ctx := t.Context()
	_, err := h.db.AttachAlias(ctx, projects["alpha"].ID, "github.com/example/alpha", "git")
	require.NoError(t, err)
	archiveProject(t, &httptestServerHandle{ts: ts, db: h.db}, projects["gamma"].ID, true)

	for _, include := range []string{"archived,federation", " ARCHIVED , Federation ", "federation,archived"} {
		parsed := decodeFederationProjects(t, []byte(getBody(t, ts, "/api/v1/projects?include="+url.QueryEscape(include))))
		require.Len(t, parsed, 4, include)
		for _, p := range parsed {
			require.NotNil(t, p.Federation, "%s under %q: archive is not detach", p.Name, include)
			if p.Name == "gamma" {
				assert.Equal(t, "leaf", p.Federation.Role)
				require.NotNil(t, p.Federation.Upstream)
			}
		}
	}
	active := decodeFederationProjects(t, []byte(getBody(t, ts, "/api/v1/projects?include=federation")))
	require.Len(t, active, 3, "archived rows need include=archived")

	parsed := decodeFederationProjects(t, []byte(getBody(t, ts, "/api/v1/projects?include=stats,aliases,federation")))
	require.Len(t, parsed, 3)
	for _, p := range parsed {
		require.NotNil(t, p.Federation)
		require.NotNil(t, p.Stats)
		require.NotNil(t, p.Aliases, "aliases keep their empty-array semantics")
	}
	assert.Len(t, parsed[0].Aliases, 1)
	assert.Empty(t, parsed[1].Aliases)
}

func TestListProjects_FederationAuthorityAndScope(t *testing.T) {
	env := testenv.New(t)
	f := newProjectAccessFixture(t, env.DB)
	newScopedTokens(t, env, f.public, f.visible)
	ctx := t.Context()
	// Issue-scoped token: restricted projection, no federation field.
	status, _, body := f.request(t, http.MethodGet, "/api/v1/projects?include=federation", "", nil, map[string]string{"Authorization": "Bearer worker-token"})
	require.Equal(t, http.StatusOK, status, string(body))
	assert.NotContains(t, string(body), `"federation"`)
	for _, p := range []db.Project{f.public, f.private} {
		_, err := env.DB.UpsertFederationBinding(ctx, db.FederationBinding{
			ProjectID: p.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example", HubProjectID: 9,
			HubProjectUID: "0000000000000000000000009" + map[bool]string{true: "1", false: "2"}[p.ID == f.public.ID],
			Actor:         "actor", Enabled: true,
		})
		require.NoError(t, err)
	}

	// A nonmember sees only the public project; the hidden project's binding never leaks.
	status, _, body = f.request(t, http.MethodGet, "/api/v1/projects?include=federation", "nonmember", nil, nil)
	require.Equal(t, http.StatusOK, status, string(body))
	parsed := decodeFederationProjects(t, body)
	require.Len(t, parsed, 1)
	assert.Equal(t, f.public.ID, parsed[0].ID)
	require.NotNil(t, parsed[0].Federation)
	require.NotNil(t, parsed[0].Federation.Upstream)
	assert.Equal(t, "withheld", parsed[0].Federation.Upstream.Catalog.Status)
	assert.Equal(t, "00000000000000000000000091", parsed[0].Federation.Upstream.ProjectUID)
	assert.NotContains(t, string(body), f.private.UID)
	assert.NotContains(t, string(body), "00000000000000000000000092")

	// A team member sees both; the catalog stays withheld for a database token.
	status, _, body = f.request(t, http.MethodGet, "/api/v1/projects?include=federation", "member", nil, nil)
	require.Equal(t, http.StatusOK, status, string(body))
	parsed = decodeFederationProjects(t, body)
	require.Len(t, parsed, 2)
	for _, p := range parsed {
		assert.Equal(t, "withheld", p.Federation.Upstream.Catalog.Status)
	}

	// The bootstrap owner may read the catalog state (no credential recorded here).
	status, _, body = f.request(t, http.MethodGet, "/api/v1/projects?include=federation", "admin", nil, nil)
	require.Equal(t, http.StatusOK, status, string(body))
	parsed = decodeFederationProjects(t, body)
	require.Len(t, parsed, 2)
	for _, p := range parsed {
		assert.Equal(t, "unknown", p.Federation.Upstream.Catalog.Status)
	}
}

type discoveryHost struct{ allowStatus bool }

func (h discoveryHost) Authorize(_ context.Context, req daemon.HostAccessRequest) (daemon.HostAccessDecision, error) {
	op := req.Operation
	if op.ID == "listProjects" || (h.allowStatus && op.ID == "getFederationStatus" && op.Path == "/api/v1/federation/status" && op.AllProjects) {
		return daemon.HostAccessDecision{}, nil
	}
	return daemon.HostAccessDecision{}, daemon.ErrHostAccessDenied
}

func TestListProjects_FederationRequiresHostRead(t *testing.T) {
	_, h, _ := federationHTTPFixture(t)
	for _, allow := range []bool{false, true} {
		server := daemon.NewServer(daemon.ServerConfig{DB: h.db, HostAccess: discoveryHost{allowStatus: allow}})
		t.Cleanup(func() { require.NoError(t, server.Close()) })
		ctx := daemon.WithPrincipal(t.Context(), daemon.Principal{Kind: daemon.PrincipalHost, Subject: "reader", Actor: "reader"})
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/v1/projects?include=federation", nil)
		w := httptest.NewRecorder()
		server.Handler().ServeHTTP(w, req)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		rows := decodeFederationProjects(t, w.Body.Bytes())
		require.Len(t, rows, 4)
		for _, row := range rows {
			assert.Equal(t, allow, row.Federation != nil, row.Name)
		}
	}
}

func TestListProjects_FederationIsolatesInvalidRelay(t *testing.T) {
	projectAccessBackends(t, func(t *testing.T, store db.Storage) {
		t.Setenv("KATA_HOME", t.TempDir())
		ctx := t.Context()
		selected, err := store.CreateProject(ctx, "selected")
		require.NoError(t, err)
		other, err := store.CreateProject(ctx, "other")
		require.NoError(t, err)
		_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{
			ProjectID: other.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example",
			HubProjectID: 7, HubProjectUID: other.UID, Actor: "member", Enabled: true,
		})
		require.NoError(t, err)
		const hubUID = "00000000000000000000000077"
		require.NoError(t, config.WriteFederationCredential(hubUID, config.FederationCredential{
			ManagedByConfig: true, HubCatalog: "team-hub", SpokeProjectName: selected.Name,
			HubProjectName: "hub-project", Token: "token-canary", HubURL: "https://hub.example", HubProjectID: 7,
		}))
		ts := startTestServer(t, daemon.ServerConfig{DB: store})
		q := store.(interface {
			ExecContext(context.Context, string, ...any) (sql.Result, error)
		})
		for _, raw := range []string{`{"protocol_version":999,"serve_downstream":true,"authority_uid":"untrusted"}`, "invalid"} {
			t.Run(raw, func(t *testing.T) {
				_, err := q.ExecContext(ctx, "UPDATE federation_bindings SET relay_config = $1", raw)
				require.NoError(t, err)
				if raw == "invalid" {
					_, err = store.ListFederationBindings(ctx)
					require.Error(t, err)
					_, err = store.FederationBindingByProject(ctx, other.ID)
					require.Error(t, err)
				}
				rows := decodeFederationProjects(t, []byte(getBody(t, ts, "/api/v1/projects?include=federation")))
				require.Len(t, rows, 2)
				for _, row := range rows {
					if row.UID == other.UID {
						assert.Nil(t, row.Federation)
						continue
					}
					require.Equal(t, selected.UID, row.UID)
					require.NotNil(t, row.Federation)
					assert.Equal(t, "enrollment_pending", row.Federation.ConnectionState)
					require.NotNil(t, row.Federation.Upstream)
					assert.Equal(t, hubUID, row.Federation.Upstream.ProjectUID)
					assert.Equal(t, "team-hub", row.Federation.Upstream.Catalog.Name)
				}
			})
		}
	})
}

// A replay through a second alias must leave the original enrollment usable.
// A provider awaiting cleanup must not look like another pending enrollment.
func TestListProjects_FederationRetainedCredentials(t *testing.T) {
	projectAccessBackends(t, func(t *testing.T, store db.Storage) {
		t.Setenv("KATA_HOME", t.TempDir())
		ctx := t.Context()
		spoke, err := store.CreateProject(ctx, "spoke-project")
		require.NoError(t, err)
		_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{
			ProjectID: spoke.ID, Role: db.FederationRoleSpoke, HubURL: rebindTargetURL,
			HubProjectID: 42, HubProjectUID: spoke.UID, Actor: "sync-agent", Enabled: true,
		})
		require.NoError(t, err)
		credential := rebindCredential(rebindTargetURL, true, false)
		credential.HubCatalog = "original-hub"
		require.NoError(t, config.WriteFederationCredential(spoke.UID, credential))
		require.NoError(t, rebindToTarget(t, store, config.DefaultFederationCredentialStore(), spoke))

		leaving, err := store.CreateProject(ctx, "leaving")
		require.NoError(t, err)
		require.NoError(t, config.WriteFederationCredential("00000000000000000000000077", config.FederationCredential{
			ManagedByConfig: true, LeavePending: true, Provider: &config.FederationProviderCredential{
				LocalProjectUID: leaving.UID, Status: "ready",
			},
		}))
		ts := startTestServer(t, daemon.ServerConfig{DB: store})
		rows := decodeFederationProjects(t, []byte(getBody(t, ts, "/api/v1/projects?include=federation")))
		require.Len(t, rows, 2)
		for _, row := range rows {
			require.NotNil(t, row.Federation)
			if row.UID == leaving.UID {
				assert.Equal(t, "offline", row.Federation.ConnectionState)
				assert.Nil(t, row.Federation.Upstream)
				continue
			}
			require.Equal(t, spoke.UID, row.UID)
			require.NotNil(t, row.Federation.Upstream)
			assert.Equal(t, credential.HubCatalog, row.Federation.Upstream.Catalog.Name)
		}
	})
}
