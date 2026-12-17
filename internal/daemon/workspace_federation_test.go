package daemon

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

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
	_, err := resolveByAliasInputWithOptions(t.Context(), store, &api.AliasInput{Identity: "example.org/group/missing", Kind: "git"}, "", false, true)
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
