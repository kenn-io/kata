package daemon

import (
	"context"
	"crypto/ed25519"
	"encoding/json/v2"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/federationsigning"
	katauid "go.kenn.io/kata/internal/uid"
	"go.kenn.io/kata/pkg/federationprovider"
)

// projectFederationCredentials is an in-memory credential store that counts
// reads and fails the test on any write, so a summary cannot mutate state.
type projectFederationCredentials struct {
	t            *testing.T
	byProject    map[string]config.FederationCredential
	failFor      map[string]error
	failSnapshot error
	reads        atomic.Int64
	snapshots    atomic.Int64
}

// FederationCredentialRecords is the bulk, redacted read: one call returns
// every credential without its token.
func (s *projectFederationCredentials) FederationCredentialRecords(context.Context) (map[string]config.FederationCredentialMetadata, error) {
	s.snapshots.Add(1)
	if s.failSnapshot != nil {
		return nil, s.failSnapshot
	}
	for _, err := range s.failFor {
		return nil, err // an unreadable store fails the whole bulk read
	}
	records := make(map[string]config.FederationCredentialMetadata, len(s.byProject))
	for uid, credential := range s.byProject {
		records[uid] = credential.Metadata()
	}
	return records, nil
}

func (s *projectFederationCredentials) FederationCredential(_ context.Context, uid string) (config.FederationCredential, bool, error) {
	s.reads.Add(1)
	if err := s.failFor[uid]; err != nil {
		return config.FederationCredential{}, false, err
	}
	credential, ok := s.byProject[uid]
	return credential, ok, nil
}

func (s *projectFederationCredentials) StoreFederationCredential(context.Context, string, config.FederationCredential) error {
	s.t.Error("project federation summary must not write credentials")
	return nil
}

func (s *projectFederationCredentials) DeleteFederationCredential(context.Context, string) error {
	s.t.Error("project federation summary must not delete credentials")
	return nil
}

func newProjectFederationCredentials(t *testing.T) *projectFederationCredentials {
	return &projectFederationCredentials{t: t, byProject: map[string]config.FederationCredential{}, failFor: map[string]error{}}
}

const (
	pfHubURL    = "https://hub.example"
	pfRootUID   = "00000000000000000000000001"
	pfMiddleUID = "00000000000000000000000002"
)

func pfRelay(serve, revoked bool) *db.RelayBindingConfig {
	return &db.RelayBindingConfig{
		ProtocolVersion: db.RelayProtocolVersion, BindingUID: "00000000000000000000000003",
		UpstreamInstanceUID: pfMiddleUID, AuthorityUID: pfRootUID,
		HubPath: []string{pfRootUID, pfMiddleUID, "00000000000000000000000004"}, LocalActor: "member",
		ServeDownstream: serve, ResetEpoch: 1, UpstreamRevoked: revoked,
	}
}

func pfSpoke(project db.Project, relay *db.RelayBindingConfig) db.FederationBinding {
	return db.FederationBinding{
		ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: pfHubURL, HubProjectID: 7,
		HubProjectUID: "00000000000000000000000009", Actor: "sync-agent", Enabled: true, RelayConfig: relay,
	}
}

func pfCredential(mutate func(*config.FederationCredential)) config.FederationCredential {
	credential := config.FederationCredential{HubURL: pfHubURL, HubProjectID: 7, Token: "token-canary", Actor: "account-canary"}
	if mutate != nil {
		mutate(&credential)
	}
	return credential
}

func pfBuilder(t *testing.T, owner bool, credentials *projectFederationCredentials, statuses map[int64]db.FederationSyncStatus) projectFederationBuilder {
	t.Helper()
	b := projectFederationBuilder{owner: owner, instanceUID: "00000000000000000000000010", syncStatuses: statuses}
	if owner {
		b.credentials, b.credentialErr = credentials.FederationCredentialRecords(t.Context())
	}
	return b
}

func TestProjectFederationRoleAndRootAuthority(t *testing.T) {
	t.Parallel()
	project := db.Project{ID: 1, UID: "00000000000000000000000020", Name: "alpha"}
	credentials := newProjectFederationCredentials(t)
	b := pfBuilder(t, true, credentials, nil)

	standalone := b.unbound(project)
	assert.Equal(t, api.ProjectFederationRoleStandalone, standalone.Role)
	assert.Equal(t, api.ProjectFederationStateUnconfigured, standalone.ConnectionState)
	assert.Nil(t, standalone.Upstream)
	assert.Empty(t, standalone.RootAuthorityUID)
	assert.Nil(t, standalone.LastSuccessfulSyncAt)

	root := b.bound(project, db.FederationBinding{ProjectID: 1, Role: db.FederationRoleHub, Enabled: true})
	assert.Equal(t, api.ProjectFederationRoleRoot, root.Role)
	assert.Equal(t, api.ProjectFederationStateEnabled, root.ConnectionState)
	assert.Equal(t, "00000000000000000000000010", root.RootAuthorityUID, "root authority is this daemon")
	assert.Nil(t, root.Upstream)
	paused := b.bound(project, db.FederationBinding{ProjectID: 1, Role: db.FederationRoleHub})
	assert.Equal(t, api.ProjectFederationRoleRoot, paused.Role, "pause does not change role")
	assert.Equal(t, api.ProjectFederationStatePaused, paused.ConnectionState)

	native := b.bound(project, pfSpoke(project, nil))
	assert.Equal(t, api.ProjectFederationRoleLeaf, native.Role)
	assert.Empty(t, native.RootAuthorityUID, "legacy root identity is unknown, never copied from upstream")
	require.NotNil(t, native.Upstream)
	assert.Empty(t, native.Upstream.InstanceUID)
	assert.Equal(t, "00000000000000000000000009", native.Upstream.ProjectUID)

	leaf := b.bound(project, pfSpoke(project, pfRelay(false, false)))
	assert.Equal(t, api.ProjectFederationRoleLeaf, leaf.Role)
	assert.Equal(t, pfRootUID, leaf.RootAuthorityUID)
	assert.Equal(t, pfMiddleUID, leaf.Upstream.InstanceUID)

	relay := b.bound(project, pfSpoke(project, pfRelay(true, false)))
	assert.Equal(t, api.ProjectFederationRoleRelay, relay.Role)
	assert.Equal(t, pfRootUID, relay.RootAuthorityUID)
	assert.Equal(t, pfMiddleUID, relay.Upstream.InstanceUID, "immediate upstream differs from the root authority")
	assert.NotEqual(t, relay.RootAuthorityUID, relay.Upstream.InstanceUID)

	revoked := b.bound(project, pfSpoke(project, pfRelay(true, true)))
	assert.Equal(t, api.ProjectFederationRoleRelay, revoked.Role, "revocation does not change role")
	assert.Equal(t, api.ProjectFederationStateRevoked, revoked.ConnectionState)
}

func TestProjectFederationCatalogStatusMatrix(t *testing.T) {
	t.Parallel()
	project := db.Project{ID: 1, UID: "00000000000000000000000020", Name: "alpha"}
	for _, tc := range []struct {
		name       string
		owner      bool
		credential *config.FederationCredential
		readErr    error
		wantStatus string
		wantName   string
		wantUpName string
	}{
		{name: "known", owner: true, credential: new(pfCredential(func(c *config.FederationCredential) { c.HubCatalog = "team-hub"; c.HubProjectName = "upstream-alpha" })), wantStatus: "known", wantName: "team-hub", wantUpName: "upstream-alpha"},
		{name: "known with trailing slash", owner: true, credential: new(pfCredential(func(c *config.FederationCredential) { c.HubCatalog = "team-hub"; c.HubURL += "/" })), wantStatus: "known", wantName: "team-hub"},
		{name: "unconfigured", owner: true, credential: new(pfCredential(nil)), wantStatus: "unconfigured"},
		{name: "missing credential", owner: true, wantStatus: "unknown"},
		{name: "unreadable credential", owner: true, readErr: errors.New("disk canary"), wantStatus: "unknown"},
		{name: "stale hub project", owner: true, credential: new(pfCredential(func(c *config.FederationCredential) { c.HubCatalog = "stale"; c.HubProjectID = 8 })), wantStatus: "unknown"},
		{name: "stale hub url", owner: true, credential: new(pfCredential(func(c *config.FederationCredential) { c.HubCatalog = "stale"; c.HubURL = "https://other.example" })), wantStatus: "unknown"},
		{name: "non-owner", owner: false, credential: new(pfCredential(func(c *config.FederationCredential) { c.HubCatalog = "team-hub"; c.HubProjectName = "upstream-alpha" })), wantStatus: "withheld"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			credentials := newProjectFederationCredentials(t)
			if tc.credential != nil {
				credentials.byProject[project.UID] = *tc.credential
			}
			if tc.readErr != nil {
				credentials.failFor[project.UID] = tc.readErr
			}
			for _, relay := range []*db.RelayBindingConfig{nil, pfRelay(false, false)} {
				summary := pfBuilder(t, tc.owner, credentials, nil).bound(project, pfSpoke(project, relay))
				require.NotNil(t, summary.Upstream)
				assert.Equal(t, tc.wantStatus, summary.Upstream.Catalog.Status)
				assert.Equal(t, tc.wantName, summary.Upstream.Catalog.Name)
				assert.Equal(t, tc.wantUpName, summary.Upstream.ProjectName)
				if !tc.owner {
					assert.Empty(t, summary.Upstream.InstanceUID)
					assert.Equal(t, "00000000000000000000000009", summary.Upstream.ProjectUID)
					assert.Empty(t, summary.RootAuthorityUID)
				}
			}
			if !tc.owner {
				assert.Zero(t, credentials.reads.Load(), "a non-owner response never reads credentials")
			}
		})
	}
}

func TestProjectFederationEqualURLCatalogsKeepRecordedNames(t *testing.T) {
	t.Parallel()
	first := db.Project{ID: 1, UID: "00000000000000000000000021", Name: "first"}
	second := db.Project{ID: 2, UID: "00000000000000000000000022", Name: "second"}
	credentials := newProjectFederationCredentials(t)
	credentials.byProject[first.UID] = pfCredential(func(c *config.FederationCredential) { c.HubCatalog = "catalog-a" })
	credentials.byProject[second.UID] = pfCredential(func(c *config.FederationCredential) { c.HubCatalog = "catalog-b" })
	b := pfBuilder(t, true, credentials, nil)
	assert.Equal(t, "catalog-a", b.bound(first, pfSpoke(first, nil)).Upstream.Catalog.Name)
	assert.Equal(t, "catalog-b", b.bound(second, pfSpoke(second, nil)).Upstream.Catalog.Name)
}

func TestProjectFederationConnectionStateTable(t *testing.T) {
	t.Parallel()
	project := db.Project{ID: 1, UID: "00000000000000000000000020", Name: "alpha"}
	t0 := time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC)
	success := db.FederationSyncStatus{LastPullSuccessAt: new(t0)}
	errorAfter := db.FederationSyncStatus{LastPullSuccessAt: new(t0), LastErrorAt: new(t0.Add(time.Minute)), LastError: new("generic canary error")}
	errorBefore := db.FederationSyncStatus{LastPullSuccessAt: new(t0.Add(time.Minute)), LastErrorAt: new(t0)}
	errorNoSuccess := db.FederationSyncStatus{LastErrorAt: new(t0), LastError: new("generic canary error")}
	rejected := db.FederationSyncStatus{LastErrorAt: new(t0), LastError: new(federationsigning.ErrHubRejected.Error() + ": canary")}
	usable := new(pfCredential(nil))
	pending := new(pfCredential(func(c *config.FederationCredential) {
		c.Provider = &config.FederationProviderCredential{Status: "approval_required"}
	}))

	for _, tc := range []struct {
		name       string
		relay      *db.RelayBindingConfig
		enabled    bool
		status     db.FederationSyncStatus
		credential *config.FederationCredential
		owner      bool
		want       string
	}{
		{"native connected", nil, true, success, nil, true, "connected"},
		{"native connected without credential", nil, true, success, nil, false, "connected"},
		{"native tokenless join with success is not offline", nil, true, success, new(pfCredential(func(c *config.FederationCredential) { c.Token = "" })), true, "connected"},
		{"native error after success", nil, true, errorAfter, usable, true, "offline"},
		{"native error before success", nil, true, errorBefore, usable, true, "connected"},
		{"native error never succeeded", nil, true, errorNoSuccess, usable, true, "offline"},
		{"native no success and no error", nil, true, db.FederationSyncStatus{}, usable, true, "unknown"},
		{"native paused beats error", nil, false, errorAfter, usable, true, "paused"},
		{"native awaiting approval", nil, true, success, pending, true, "offline"},
		{"relay awaiting approval", pfRelay(false, false), true, success, pending, true, "offline"},
		{"relay connected", pfRelay(false, false), true, success, usable, true, "connected"},
		{"relay offline on error", pfRelay(false, false), true, errorAfter, usable, true, "offline"},
		{"relay offline without token", pfRelay(false, false), true, success, new(pfCredential(func(c *config.FederationCredential) { c.Token = "" })), true, "offline"},
		{"relay offline while leaving", pfRelay(false, false), true, success, new(pfCredential(func(c *config.FederationCredential) { c.LeavePending = true })), true, "offline"},
		{"relay signing rejected", pfRelay(false, false), true, rejected, usable, true, "signing_rejected"},
		{"relay paused beats signing rejected", pfRelay(false, false), false, rejected, usable, true, "paused"},
		{"relay pending beats paused", pfRelay(false, false), false, success, new(pfCredential(func(c *config.FederationCredential) { c.RelayEnrollmentPending = true })), true, "enrollment_pending"},
		{"relay revoked beats pending", pfRelay(false, true), false, success, new(pfCredential(func(c *config.FederationCredential) { c.RelayEnrollmentPending = true })), true, "revoked"},
		{"relay missing credential", pfRelay(false, false), true, success, nil, true, "offline"},
		{"relay mismatched pending credential", pfRelay(false, false), true, success, new(pfCredential(func(c *config.FederationCredential) { c.HubProjectID = 99; c.RelayEnrollmentPending = true })), true, "offline"},
		{"relay stale credential", pfRelay(false, false), true, success, new(pfCredential(func(c *config.FederationCredential) { c.HubProjectID = 99 })), true, "offline"},
		{"relay unreadable credential is unknown", pfRelay(false, false), true, success, nil, true, "unknown"},
		{"relay non-owner without sync facts is unknown", pfRelay(false, false), true, db.FederationSyncStatus{}, usable, false, "unknown"},
		{"relay non-owner recorded success", pfRelay(false, false), true, success, usable, false, "connected"},
		{"relay non-owner paused is durable", pfRelay(false, false), false, success, usable, false, "paused"},
		{"relay non-owner revoked is durable", pfRelay(false, true), true, success, usable, false, "revoked"},
		{"relay non-owner failing is offline", pfRelay(false, false), true, errorAfter, usable, false, "offline"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			credentials := newProjectFederationCredentials(t)
			if tc.credential != nil {
				credentials.byProject[project.UID] = *tc.credential
			}
			if strings.Contains(tc.name, "unreadable") {
				credentials.failFor[project.UID] = errors.New("unreadable canary")
			}
			binding := pfSpoke(project, tc.relay)
			binding.Enabled = tc.enabled
			summary := pfBuilder(t, tc.owner, credentials, map[int64]db.FederationSyncStatus{project.ID: tc.status}).bound(project, binding)
			assert.Equal(t, tc.want, summary.ConnectionState)
		})
	}
}

func TestProjectFederationLastSuccessIsNewestOfThreeSources(t *testing.T) {
	t.Parallel()
	project := db.Project{ID: 1, UID: "00000000000000000000000020", Name: "alpha"}
	t0 := time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC)
	credentials := newProjectFederationCredentials(t)
	for _, tc := range []struct {
		name    string
		binding *time.Time
		status  db.FederationSyncStatus
		want    *time.Time
	}{
		{"none", nil, db.FederationSyncStatus{}, nil},
		{"binding only", new(t0), db.FederationSyncStatus{}, new(t0)},
		{"pull newest", new(t0), db.FederationSyncStatus{LastPullSuccessAt: new(t0.Add(2 * time.Hour)), LastPushSuccessAt: new(t0.Add(time.Hour))}, new(t0.Add(2 * time.Hour))},
		{"push newest", new(t0), db.FederationSyncStatus{LastPullSuccessAt: new(t0.Add(time.Hour)), LastPushSuccessAt: new(t0.Add(3 * time.Hour))}, new(t0.Add(3 * time.Hour))},
		{"binding newest", new(t0.Add(4 * time.Hour)), db.FederationSyncStatus{LastPullSuccessAt: new(t0)}, new(t0.Add(4 * time.Hour))},
	} {
		binding := pfSpoke(project, nil)
		binding.LastSyncAt = tc.binding
		summary := pfBuilder(t, true, credentials, map[int64]db.FederationSyncStatus{project.ID: tc.status}).bound(project, binding)
		assert.Equal(t, tc.want, summary.LastSuccessfulSyncAt, tc.name)
		// It serializes as an explicit null, never an omitted field.
		body, err := json.Marshal(summary)
		require.NoError(t, err)
		assert.Contains(t, string(body), `"last_successful_sync_at"`)
	}
}

func TestProjectFederationPendingEnrollmentOverlay(t *testing.T) {
	t.Parallel()
	project := db.Project{ID: 1, UID: "00000000000000000000000020", Name: "alpha"}
	for _, tc := range []struct {
		name       string
		owner      bool
		credential *config.FederationCredential
		readErr    error
		want       string
	}{
		{"owner with matching retained enrollment", true, new(pfCredential(func(c *config.FederationCredential) { c.RelayEnrollmentPending = true; c.SpokeProjectName = "alpha" })), nil, "enrollment_pending"},
		{"owner with other project name", true, new(pfCredential(func(c *config.FederationCredential) { c.RelayEnrollmentPending = true; c.SpokeProjectName = "beta" })), nil, "unconfigured"},
		{"owner with no credential", true, nil, nil, "unconfigured"},
		{"owner credential read fails", true, nil, errors.New("canary"), "unknown"},
		{"non-owner never sees pending setup", false, new(pfCredential(func(c *config.FederationCredential) { c.RelayEnrollmentPending = true; c.SpokeProjectName = "alpha" })), nil, "unconfigured"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			credentials := newProjectFederationCredentials(t)
			if tc.credential != nil {
				credentials.byProject[project.UID] = *tc.credential
			}
			if tc.readErr != nil {
				credentials.failFor[project.UID] = tc.readErr
			}
			summary := pfBuilder(t, tc.owner, credentials, nil).unbound(project)
			assert.Equal(t, api.ProjectFederationRoleStandalone, summary.Role)
			assert.Equal(t, tc.want, summary.ConnectionState)
			if !tc.owner {
				assert.Zero(t, credentials.reads.Load())
			}
		})
	}
}

func TestProjectFederationRetainedEnrollmentIdentity(t *testing.T) {
	store := openAuthTestDB(t)
	ctx := WithPrincipal(t.Context(), Principal{Kind: PrincipalBootstrap})
	project, err := store.CreateProject(ctx, "pending")
	require.NoError(t, err)
	credentials := newProjectFederationCredentials(t)
	cfg := ServerConfig{DB: store, FederationCredentials: credentials}
	credentials.byProject[project.UID] = pfCredential(func(c *config.FederationCredential) {
		c.RelayEnrollmentPending = true
		c.SpokeProjectName = project.Name
		c.HubCatalog = "team-hub"
	})
	rows, err := projectFederationSummaries(ctx, cfg, []db.Project{project})
	require.NoError(t, err)
	if assert.NotNil(t, rows[project.ID].Upstream) {
		assert.Equal(t, "team-hub", rows[project.ID].Upstream.Catalog.Name)
		assert.Equal(t, project.UID, rows[project.ID].Upstream.ProjectUID)
	}
	delete(credentials.byProject, project.UID)
	credentials.byProject[pfRootUID] = config.FederationCredential{
		ManagedByConfig: true, HubCatalog: "team-hub", SpokeProjectName: project.Name,
		HubProjectName: "hub-project", Token: "token-canary", HubURL: pfHubURL, HubProjectID: 7,
	}
	credentials.byProject[pfMiddleUID] = credentials.byProject[pfRootUID]
	rows, err = projectFederationSummaries(ctx, cfg, []db.Project{project})
	require.NoError(t, err)
	assert.Equal(t, "unknown", rows[project.ID].ConnectionState)
	assert.Nil(t, rows[project.ID].Upstream)
	delete(credentials.byProject, pfMiddleUID)
	for _, tc := range []struct{ status, want string }{
		{"approval_required", "enrollment_pending"}, {"ready", "enrollment_pending"},
		{"released", "unconfigured"}, {"denied", "unconfigured"},
	} {
		credentials.byProject[pfRootUID] = config.FederationCredential{
			ManagedByConfig: true, HubCatalog: "team-hub", Provider: &config.FederationProviderCredential{
				LocalProjectUID: project.UID, Status: federationprovider.Status(tc.status),
			},
		}
		rows, err = projectFederationSummaries(ctx, cfg, []db.Project{project})
		require.NoError(t, err)
		assert.Equal(t, tc.want, rows[project.ID].ConnectionState, tc.status)
	}
}

func TestProjectFederationSummariesUseOnlyGivenProjects(t *testing.T) {
	store := openAuthTestDB(t)
	ctx := t.Context()
	visible, err := store.CreateProject(ctx, "visible")
	require.NoError(t, err)
	hidden, err := store.CreateProject(ctx, "hidden")
	require.NoError(t, err)
	plain, err := store.CreateProject(ctx, "plain")
	require.NoError(t, err)
	for _, project := range []db.Project{visible, hidden} {
		_, err = store.UpsertFederationBinding(ctx, pfSpoke(project, nil))
		require.NoError(t, err)
	}
	require.NoError(t, store.RecordFederationSyncPullSuccess(ctx, visible.ID, time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC)))
	require.NoError(t, store.RecordFederationSyncError(ctx, hidden.ID, errors.New("hidden canary error"), time.Date(2026, 8, 2, 12, 0, 0, 0, time.UTC)))
	credentials := newProjectFederationCredentials(t)
	// A malformed binding outside this selection must never be decoded.
	_, err = store.ExecContext(ctx, `UPDATE federation_bindings SET relay_config = 'invalid' WHERE project_id = ?`, hidden.ID)
	require.NoError(t, err)
	credentials.byProject[hidden.UID] = pfCredential(func(c *config.FederationCredential) { c.HubCatalog = "hidden-catalog" })
	cfg := ServerConfig{DB: store, FederationCredentials: credentials}

	summaries, err := projectFederationSummaries(WithPrincipal(ctx, Principal{Kind: PrincipalBootstrap}), cfg, []db.Project{visible, plain})
	require.NoError(t, err)
	require.Len(t, summaries, 2)
	assert.NotContains(t, summaries, hidden.ID)
	assert.Equal(t, api.ProjectFederationStateConnected, summaries[visible.ID].ConnectionState)
	assert.Equal(t, api.ProjectFederationRoleStandalone, summaries[plain.ID].Role)
	body, err := json.Marshal(summaries)
	require.NoError(t, err)
	assert.NotContains(t, string(body), "hidden-catalog")
	assert.NotContains(t, string(body), hidden.UID)
}

func TestProjectFederationSummariesAuthority(t *testing.T) {
	store := openAuthTestDB(t)
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "alpha")
	require.NoError(t, err)
	_, err = store.UpsertFederationBinding(ctx, pfSpoke(project, nil))
	require.NoError(t, err)
	credentials := newProjectFederationCredentials(t)
	credentials.byProject[project.UID] = pfCredential(func(c *config.FederationCredential) {
		c.HubCatalog = "team-hub"
		c.HubProjectName = "upstream-alpha"
	})
	cfg := ServerConfig{DB: store, FederationCredentials: credentials}

	for _, tc := range []struct {
		name string
		ctx  context.Context
		want string
	}{
		{"bootstrap owner", WithPrincipal(ctx, Principal{Kind: PrincipalBootstrap}), "known"},
		{"static token owner", WithPrincipal(ctx, Principal{Kind: PrincipalStaticToken}), "known"},
		{"owner-local web", WithPrincipal(ctx, Principal{Kind: PrincipalWebLocal}), "withheld"},
		{"database token member", WithPrincipal(ctx, Principal{Kind: PrincipalDBToken, Actor: "member"}), "withheld"},
		{"host governed owner", context.WithValue(WithPrincipal(ctx, Principal{Kind: PrincipalBootstrap}), hostAccessStateContextKey{}, &hostAccessState{controller: stubHostController{}}), "withheld"},
		{"anonymous read-only", context.WithValue(ctx, projectHostedContextKey{}, true), "withheld"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := credentials.reads.Load() + credentials.snapshots.Load()
			summaries, err := projectFederationSummaries(tc.ctx, cfg, []db.Project{project})
			require.NoError(t, err)
			summary := summaries[project.ID]
			require.NotNil(t, summary.Upstream)
			assert.Equal(t, tc.want, summary.Upstream.Catalog.Status)
			if tc.want == "withheld" {
				assert.Empty(t, summary.Upstream.Catalog.Name)
				assert.Empty(t, summary.Upstream.ProjectName)
				assert.Equal(t, before, credentials.reads.Load()+credentials.snapshots.Load(), "withheld callers never trigger a credential read")
			}
			assert.Equal(t, api.ProjectFederationRoleLeaf, summary.Role)
			// Active project status already exposes the upstream project UID.
			assert.Equal(t, "00000000000000000000000009", summary.Upstream.ProjectUID)
		})
	}
}

type stubHostController struct{ HostAccessController }

func TestProjectFederationSummariesRedactSecrets(t *testing.T) {
	store := openAuthTestDB(t)
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "alpha")
	require.NoError(t, err)
	binding := pfSpoke(project, nil)
	binding.HubURL = "https://user:pw-canary@hub.example/path-canary"
	_, err = store.UpsertFederationBinding(ctx, binding)
	require.NoError(t, err)
	require.NoError(t, store.RecordFederationSyncError(ctx, project.ID, errors.New("error-canary"), time.Now().UTC()))
	credentials := newProjectFederationCredentials(t)
	credentials.byProject[project.UID] = pfCredential(func(c *config.FederationCredential) {
		c.HubURL = binding.HubURL
		c.HubCatalog = "team-hub"
		c.Capabilities = "capability-canary"
		c.RequestedActor = "requested-canary"
		c.Provider = &config.FederationProviderCredential{}
	})
	cfg := ServerConfig{DB: store, FederationCredentials: credentials}
	summaries, err := projectFederationSummaries(WithPrincipal(ctx, Principal{Kind: PrincipalBootstrap}), cfg, []db.Project{project})
	require.NoError(t, err)
	body, err := json.Marshal(summaries[project.ID])
	require.NoError(t, err)
	for _, canary := range []string{"token-canary", "account-canary", "pw-canary", "path-canary", "hub.example", "error-canary", "capability-canary", "requested-canary", "sync-agent"} {
		assert.NotContains(t, string(body), canary)
	}
}

func TestProjectFederationSummariesRelayThroughStore(t *testing.T) {
	store := openAuthTestDB(t)
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "alpha")
	require.NoError(t, err)
	binding := pfSpoke(project, nil)
	binding.HubProjectUID = project.UID
	binding.PushEnabled = true
	_, err = store.UpsertFederationBinding(ctx, binding)
	require.NoError(t, err)
	public, _, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	root := "00000000000000000000000031"
	require.NoError(t, store.PinRootAuthority(ctx, db.RootKeyPin{ProjectUID: project.UID, AuthorityUID: root, KeyID: db.RootPublicKeyID(public), PublicKey: public}))
	middle, err := katauid.New()
	require.NoError(t, err)
	bindingUID, err := katauid.New()
	require.NoError(t, err)
	_, err = store.SetRelayBindingConfig(ctx, project.ID, db.RelayBindingConfig{
		ProtocolVersion: db.RelayProtocolVersion, BindingUID: bindingUID, UpstreamInstanceUID: middle, AuthorityUID: root,
		HubPath: []string{root, middle, store.InstanceUID()}, LocalActor: "member", ServeDownstream: false, ResetEpoch: 1,
	})
	require.NoError(t, err)
	credentials := newProjectFederationCredentials(t)
	credentials.byProject[project.UID] = pfCredential(func(c *config.FederationCredential) { c.HubCatalog = "team-hub" })
	summaries, err := projectFederationSummaries(WithPrincipal(ctx, Principal{Kind: PrincipalBootstrap}), ServerConfig{DB: store, FederationCredentials: credentials}, []db.Project{project})
	require.NoError(t, err)
	summary := summaries[project.ID]
	assert.Equal(t, api.ProjectFederationRoleLeaf, summary.Role)
	assert.Equal(t, root, summary.RootAuthorityUID)
	assert.Equal(t, middle, summary.Upstream.InstanceUID)
	assert.Equal(t, api.ProjectFederationStateConnected, summary.ConnectionState)

	require.NoError(t, store.RecordFederationSyncPullSuccess(ctx, project.ID, time.Now().UTC()))
	cfg := ServerConfig{DB: store, FederationCredentials: bridgeConnectCredentialStoreWithoutPendingReader{credentials}}
	summaries, err = projectFederationSummaries(WithPrincipal(ctx, Principal{Kind: PrincipalBootstrap}), cfg, []db.Project{project})
	require.NoError(t, err)
	assert.Zero(t, credentials.reads.Load())
	assert.Equal(t, "unknown", summaries[project.ID].Upstream.Catalog.Status)
	assert.Equal(t, "connected", summaries[project.ID].ConnectionState)
}

func TestProjectFederationPendingEnrollmentOnNativeBinding(t *testing.T) {
	t.Parallel()
	project := db.Project{ID: 1, UID: "00000000000000000000000020", Name: "alpha"}
	t0 := time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC)
	success := db.FederationSyncStatus{LastPullSuccessAt: new(t0)}
	pending := func(mutate func(*config.FederationCredential)) *config.FederationCredential {
		return new(pfCredential(func(c *config.FederationCredential) {
			c.RelayEnrollmentPending = true
			c.SpokeProjectName = "alpha"
			c.Actor = "sync-agent"
			if mutate != nil {
				mutate(c)
			}
		}))
	}
	for _, tc := range []struct {
		name       string
		owner      bool
		enabled    bool
		credential *config.FederationCredential
		want       string
	}{
		{"owner sees pending, not native connected", true, true, pending(nil), "enrollment_pending"},
		{"pending beats paused", true, false, pending(nil), "enrollment_pending"},
		{"other project name is a native spoke", true, true, pending(func(c *config.FederationCredential) { c.SpokeProjectName = "beta" }), "connected"},
		{"other bound actor is a native spoke", true, true, pending(func(c *config.FederationCredential) { c.Actor = "someone-else" }), "connected"},
		{"stale hub is a native spoke", true, true, pending(func(c *config.FederationCredential) { c.HubProjectID = 99 }), "connected"},
		{"not pending is a native spoke", true, true, new(pfCredential(nil)), "connected"},
		{"non-owner cannot see pending setup", false, true, pending(nil), "connected"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			credentials := newProjectFederationCredentials(t)
			credentials.byProject[project.UID] = *tc.credential
			binding := pfSpoke(project, nil)
			binding.Enabled = tc.enabled
			summary := pfBuilder(t, tc.owner, credentials, map[int64]db.FederationSyncStatus{project.ID: success}).bound(project, binding)
			assert.Equal(t, api.ProjectFederationRoleLeaf, summary.Role)
			assert.Equal(t, tc.want, summary.ConnectionState)
		})
	}
}

// TestProjectFederationReadsCredentialsOncePerRequest pins that the number of
// credential reads does not grow with the number of projects.
func TestProjectFederationReadsCredentialsOncePerRequest(t *testing.T) {
	store := openAuthTestDB(t)
	ctx := t.Context()
	credentials := newProjectFederationCredentials(t)
	var projects []db.Project
	for i := range 12 {
		project, err := store.CreateProject(ctx, "project-"+string(rune('a'+i)))
		require.NoError(t, err)
		projects = append(projects, project)
		if i%2 == 0 {
			_, err = store.UpsertFederationBinding(ctx, pfSpoke(project, nil))
			require.NoError(t, err)
			credentials.byProject[project.UID] = pfCredential(func(c *config.FederationCredential) { c.HubCatalog = "team-hub" })
		}
	}
	// An unrelated stored credential must not be read per project either.
	credentials.byProject["00000000000000000000000099"] = pfCredential(nil)
	cfg := ServerConfig{DB: store, FederationCredentials: credentials}

	summaries, err := projectFederationSummaries(WithPrincipal(ctx, Principal{Kind: PrincipalBootstrap}), cfg, projects)
	require.NoError(t, err)
	require.Len(t, summaries, 12)
	assert.Equal(t, int64(1), credentials.snapshots.Load(), "one bulk read for the whole list")
	assert.Zero(t, credentials.reads.Load(), "no per-project credential reads")
	for i, project := range projects {
		if i%2 == 0 {
			assert.Equal(t, "known", summaries[project.ID].Upstream.Catalog.Status)
		} else {
			assert.Equal(t, api.ProjectFederationStateUnconfigured, summaries[project.ID].ConnectionState)
		}
	}

	// Non-owners and an empty list read nothing.
	credentials.snapshots.Store(0)
	_, err = projectFederationSummaries(WithPrincipal(ctx, Principal{Kind: PrincipalDBToken, Actor: "member"}), cfg, projects)
	require.NoError(t, err)
	_, err = projectFederationSummaries(WithPrincipal(ctx, Principal{Kind: PrincipalBootstrap}), cfg, nil)
	require.NoError(t, err)
	assert.Zero(t, credentials.snapshots.Load()+credentials.reads.Load())
}

func TestProjectFederationBulkReadFailureDegradesToUnknown(t *testing.T) {
	store := openAuthTestDB(t)
	ctx := t.Context()
	bound, err := store.CreateProject(ctx, "bound")
	require.NoError(t, err)
	plain, err := store.CreateProject(ctx, "plain")
	require.NoError(t, err)
	_, err = store.UpsertFederationBinding(ctx, pfSpoke(bound, nil))
	require.NoError(t, err)
	credentials := newProjectFederationCredentials(t)
	credentials.failSnapshot = errors.New("unreadable canary")
	summaries, err := projectFederationSummaries(WithPrincipal(ctx, Principal{Kind: PrincipalBootstrap}),
		ServerConfig{DB: store, FederationCredentials: credentials}, []db.Project{bound, plain})
	require.NoError(t, err, "a credential read failure never fails the list")
	assert.Equal(t, api.ProjectFederationCatalogUnknown, summaries[bound.ID].Upstream.Catalog.Status)
	assert.Equal(t, api.ProjectFederationStateUnknown, summaries[plain.ID].ConnectionState)
	assert.Equal(t, int64(1), credentials.snapshots.Load(), "the failed read is not retried per project")
	assert.Zero(t, credentials.reads.Load())
	body, err := json.Marshal(summaries)
	require.NoError(t, err)
	assert.NotContains(t, string(body), "canary")
}

func TestProjectFederationWithoutBulkReaderUsesSyncFacts(t *testing.T) {
	store := openAuthTestDB(t)
	ctx := WithPrincipal(t.Context(), Principal{Kind: PrincipalBootstrap})
	project, err := store.CreateProject(ctx, "spoke")
	require.NoError(t, err)
	_, err = store.UpsertFederationBinding(ctx, pfSpoke(project, nil))
	require.NoError(t, err)
	require.NoError(t, store.RecordFederationSyncPullSuccess(ctx, project.ID, time.Now().UTC()))
	credentials := newProjectFederationCredentials(t)
	credentials.byProject[project.UID] = pfCredential(nil)
	cfg := ServerConfig{DB: store, FederationCredentials: bridgeConnectCredentialStoreWithoutPendingReader{credentials}}
	summaries, err := projectFederationSummaries(ctx, cfg, []db.Project{project})
	require.NoError(t, err)
	assert.Zero(t, credentials.reads.Load())
	assert.Zero(t, credentials.snapshots.Load())
	assert.Equal(t, "unknown", summaries[project.ID].Upstream.Catalog.Status)
	assert.Equal(t, "connected", summaries[project.ID].ConnectionState)
}
