package daemon

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/projectscope"
)

func TestRequestProjectScopeSurvivesClaimAuthority(t *testing.T) {
	decision := &ProjectAccessDecision{ProjectUIDs: []string{"01HAAAAAAAAAAAAAAAAAAAAAAA"}, fixedUIDs: []string{"01HAAAAAAAAAAAAAAAAAAAAAAA"}}
	ctx := context.WithValue(t.Context(), projectAccessContextKey{}, decision)
	ctx = claimRequestContext(ctx, claimPrincipal{OwnerAuthority: true})
	projects, restricted := db.AuthorizedProjects(ctx)
	require.True(t, restricted)
	require.Equal(t, []string{"01HAAAAAAAAAAAAAAAAAAAAAAA"}, projects)
	require.Equal(t, projects, decision.ProjectUIDs)
	require.True(t, decision.owner, "validated owner authority remains intact")
}

func TestRequestProjectScopeIntersectsFederationAuthority(t *testing.T) {
	decision := &ProjectAccessDecision{ProjectUIDs: []string{"01HAAAAAAAAAAAAAAAAAAAAAAA"}, fixedUIDs: []string{"01HAAAAAAAAAAAAAAAAAAAAAAA"}}
	ctx := context.WithValue(t.Context(), projectAccessContextKey{}, decision)
	ctx = withFederationProjectAuthority(ctx, federationAuthorization{projectUID: "01HBBBBBBBBBBBBBBBBBBBBBBB"})
	projects, restricted := db.AuthorizedProjects(ctx)
	require.True(t, restricted)
	require.Empty(t, projects)
	require.Empty(t, decision.ProjectUIDs)
	require.Error(t, authorizeProjectTarget(ctx, "01HBBBBBBBBBBBBBBBBBBBBBBB"))
}

type requestScopeRevisionStore struct {
	db.Storage
}

func (*requestScopeRevisionStore) ProjectAccessRevision(context.Context) (int64, error) {
	return 2, nil
}

func TestRequestProjectScopeRevalidatesOwnerStream(t *testing.T) {
	store := &requestScopeRevisionStore{}
	decision := &ProjectAccessDecision{ProjectUIDs: []string{"01HAAAAAAAAAAAAAAAAAAAAAAA"}, fixedUIDs: []string{"01HAAAAAAAAAAAAAAAAAAAAAAA"}, owner: true, PolicyRevision: 1, store: store}
	ctx := context.WithValue(t.Context(), projectAccessContextKey{}, decision)
	revalidated, err := revalidateEventStream(ctx, store, true)
	require.NoError(t, err)
	require.True(t, db.ProjectAttributionVisible(revalidated, "01HAAAAAAAAAAAAAAAAAAAAAAA"), "the original project remains admitted")
	require.False(t, db.ProjectAttributionVisible(revalidated, "01HBBBBBBBBBBBBBBBBBBBBBBB"), "owner stream revalidation must exclude projects outside its explicit scope")
}

type requestScopeLookupStore struct {
	db.Storage
	err error
}

func (s *requestScopeLookupStore) ProjectByID(context.Context, int64) (db.Project, error) {
	return db.Project{}, s.err
}

// Contract: a missing numeric project is not found, while a storage failure
// stays an internal error instead of masquerading as a missing project.
func TestRequestProjectScopeLookupErrors(t *testing.T) {
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/issues", nil)
	req.Header.Set(projectscope.Header, `["id:7"]`)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	t.Run("missing project", func(t *testing.T) {
		_, err := requestProjectScope(logger, req, &requestScopeLookupStore{err: db.ErrNotFound})
		var apiErr *api.APIError
		require.ErrorAs(t, err, &apiErr)
		require.Equal(t, http.StatusNotFound, apiErr.Status)
	})
	t.Run("storage failure", func(t *testing.T) {
		failure := errors.New("database unavailable")
		_, err := requestProjectScope(logger, req, &requestScopeLookupStore{err: failure})
		require.Equal(t, http.StatusInternalServerError, err.Status)
	})
}
