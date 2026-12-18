package daemon

import (
	"context"
	"crypto/ed25519"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
)

type unavailableWorkspaceCredentials struct{ reads int }

type workspaceAliasMissStore struct {
	db.Storage
	aliasReads int
}

func (s *workspaceAliasMissStore) AliasByIdentity(context.Context, string) (db.ProjectAlias, error) {
	s.aliasReads++
	return db.ProjectAlias{}, db.ErrNotFound
}

func (s *workspaceAliasMissStore) ProjectByNameIncludingArchived(context.Context, string) (db.Project, error) {
	panic("read-only alias miss consulted unrelated project names")
}

func TestWorkspaceAliasMissDoesNotSuggestInit(t *testing.T) {
	store := &workspaceAliasMissStore{}
	_, err := resolveByAliasInputWithOptions(t.Context(), store, &api.AliasInput{Identity: "example.org/group/missing", Kind: "git"}, "", false, workspaceLookup)
	require.Error(t, err)
	require.Contains(t, err.Error(), "workspace project not found")
	require.Equal(t, 1, store.aliasReads)
}

func (s *unavailableWorkspaceCredentials) FederationCredential(context.Context, string) (config.FederationCredential, bool, error) {
	s.reads++
	return config.FederationCredential{}, false, errors.New("credential store unavailable")
}
func (unavailableWorkspaceCredentials) StoreFederationCredential(context.Context, string, config.FederationCredential) error {
	return errors.New("unexpected write")
}
func (unavailableWorkspaceCredentials) DeleteFederationCredential(context.Context, string) error {
	return errors.New("unexpected delete")
}

func TestWorkspaceRootSkipsCredentials(t *testing.T) {
	store, err := sqlitestore.Open(t.Context(), filepath.Join(t.TempDir(), "kata.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	project, err := store.CreateProject(t.Context(), "root-project")
	require.NoError(t, err)
	_, err = store.UpsertFederationBinding(t.Context(), db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleHub, HubProjectUID: project.UID, Enabled: true})
	require.NoError(t, err)
	ctx := WithPrincipal(t.Context(), Principal{Kind: PrincipalStaticToken})
	credentials := &unavailableWorkspaceCredentials{}
	summary, err := workspaceFederationSummary(ctx, ServerConfig{DB: store, FederationCredentials: credentials}, api.ProjectOut{ID: project.ID, UID: project.UID, Name: project.Name})
	require.NoError(t, err)
	require.Zero(t, credentials.reads)
	require.Equal(t, api.ProjectFederationRoleRoot, summary.Role)
	require.Equal(t, store.InstanceUID(), summary.RootAuthorityUID)
}

func TestWorkspaceRecordedRelayAuthority(t *testing.T) {
	store, err := sqlitestore.Open(t.Context(), filepath.Join(t.TempDir(), "kata.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	project, err := store.CreateProject(t.Context(), "relay-project")
	require.NoError(t, err)
	_, err = store.UpsertFederationBinding(t.Context(), db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: "https://daemon.example", HubProjectID: 7, HubProjectUID: project.UID, Actor: "member", Enabled: true, PushEnabled: true, ReplayHorizonEventID: 1})
	require.NoError(t, err)
	const root = "00000000000000000000000001"
	const upstream = "00000000000000000000000002"
	public, _, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	require.NoError(t, store.PinRootAuthority(t.Context(), db.RootKeyPin{ProjectUID: project.UID, AuthorityUID: root, KeyID: db.RootPublicKeyID(public), PublicKey: public}))
	_, err = store.SetRelayBindingConfig(t.Context(), project.ID, db.RelayBindingConfig{ProtocolVersion: db.RelayProtocolVersion, BindingUID: "00000000000000000000000003", UpstreamInstanceUID: upstream, AuthorityUID: root, HubPath: []string{root, upstream, store.InstanceUID()}, LocalActor: "member", ResetEpoch: 1})
	require.NoError(t, err)
	require.NoError(t, store.RecordFederationSyncPullSuccess(t.Context(), project.ID, time.Now()))
	t.Setenv("KATA_HOME", t.TempDir())
	ctx := WithPrincipal(t.Context(), Principal{Kind: PrincipalStaticToken})
	summary, err := workspaceFederationSummary(ctx, ServerConfig{DB: store}, api.ProjectOut{ID: project.ID, UID: project.UID, Name: project.Name})
	require.NoError(t, err)
	require.Equal(t, root, summary.RootAuthorityUID)
	require.Equal(t, upstream, summary.Upstream.InstanceUID)

	credentials := &unavailableWorkspaceCredentials{}
	restricted := WithPrincipal(t.Context(), Principal{Kind: PrincipalDBToken})
	summary, err = workspaceFederationSummary(restricted, ServerConfig{DB: store, FederationCredentials: credentials}, api.ProjectOut{ID: project.ID, UID: project.UID, Name: project.Name})
	require.NoError(t, err)
	require.Equal(t, api.ProjectFederationStateUnknown, summary.ConnectionState)
	require.Empty(t, summary.RootAuthorityUID)
	require.Empty(t, summary.Upstream.InstanceUID)
	require.Zero(t, credentials.reads)
}

func TestWorkspaceRestrictedCallerSkipsCredentials(t *testing.T) {
	store, err := sqlitestore.Open(t.Context(), filepath.Join(t.TempDir(), "kata.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	project, err := store.CreateProject(t.Context(), "spoke-project")
	require.NoError(t, err)
	credentials := &unavailableWorkspaceCredentials{}
	restricted := WithPrincipal(t.Context(), Principal{Kind: PrincipalDBToken})
	summary, err := workspaceFederationSummary(restricted, ServerConfig{DB: store, FederationCredentials: credentials}, api.ProjectOut{ID: project.ID, UID: project.UID, Name: project.Name})
	require.NoError(t, err)
	require.Equal(t, api.ProjectFederationRoleStandalone, summary.Role)
	require.Zero(t, credentials.reads)
}

func TestWorkspaceCredentialReservations(t *testing.T) {
	t.Setenv("KATA_HOME", t.TempDir())
	store, err := sqlitestore.Open(t.Context(), filepath.Join(t.TempDir(), "kata.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	project, err := store.CreateProject(t.Context(), "renamed-project")
	require.NoError(t, err)
	credentials := config.DefaultFederationCredentialStore()
	ctx := WithPrincipal(t.Context(), Principal{Kind: PrincipalStaticToken})
	selected := api.ProjectOut{ID: project.ID, UID: project.UID, Name: project.Name}
	pending := config.FederationCredential{ManagedByConfig: true, SpokeProjectName: "old-name", Provider: &config.FederationProviderCredential{LocalProjectUID: project.UID, Status: "approval_required"}}
	require.NoError(t, credentials.StoreFederationCredential(ctx, "00000000000000000000000001", pending))
	summary, err := workspaceFederationSummary(ctx, ServerConfig{DB: store, FederationCredentials: credentials}, selected)
	require.NoError(t, err)
	require.Equal(t, api.ProjectFederationStateEnrollmentPending, summary.ConnectionState)
	require.Equal(t, "00000000000000000000000001", summary.Upstream.ProjectUID)
	require.NoError(t, credentials.StoreFederationCredential(ctx, "second-hub", pending))
	_, err = workspaceFederationSummary(ctx, ServerConfig{DB: store, FederationCredentials: credentials}, selected)
	require.ErrorIs(t, err, config.ErrFederationCredentialConflict)
}

func TestWorkspaceUnavailableCredentialsHTTP(t *testing.T) {
	store, err := sqlitestore.Open(t.Context(), filepath.Join(t.TempDir(), "kata.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	_, err = store.CreateProject(t.Context(), "spoke-project")
	require.NoError(t, err)
	credentials := &unavailableWorkspaceCredentials{}
	server := NewServer(ServerConfig{DB: store, FederationCredentials: credentials})
	t.Cleanup(func() { require.NoError(t, server.Close()) })
	req := httptest.NewRequestWithContext(WithPrincipal(t.Context(), Principal{Kind: PrincipalStaticToken}), http.MethodGet, "/api/v1/projects/workspace?name=spoke-project", nil)
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, req)
	require.Equal(t, http.StatusInternalServerError, response.Code, response.Body.String())
	require.NotContains(t, response.Body.String(), "standalone")
	require.Equal(t, 1, credentials.reads)
}

func TestWorkspaceAliasErrorsHaveNoInitHint(t *testing.T) {
	store, err := sqlitestore.Open(t.Context(), filepath.Join(t.TempDir(), "kata.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	project, err := store.CreateProject(t.Context(), "archived-project")
	require.NoError(t, err)
	_, err = store.AttachAlias(t.Context(), project.ID, "example.org/group/archived", "git")
	require.NoError(t, err)
	_, _, err = store.RemoveProject(t.Context(), db.RemoveProjectParams{ProjectID: project.ID, Actor: "tester"})
	require.NoError(t, err)
	for _, tc := range []struct{ identity, name string }{{"example.org/group/archived", ""}, {"example.org/group/missing", "missing-project"}} {
		_, err := resolveByAliasInputWithOptions(t.Context(), store, &api.AliasInput{Identity: tc.identity, Kind: "git"}, tc.name, false, workspaceLookup)
		var apiErr *api.APIError
		require.ErrorAs(t, err, &apiErr)
		require.Empty(t, apiErr.Hint)
	}
}
