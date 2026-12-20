package daemon

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
)

func TestAuthorizationBufferFailuresAreLogged(t *testing.T) {
	store, err := sqlitestore.Open(t.Context(), filepath.Join(t.TempDir(), "kata.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	project, err := store.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	root := createScopedAuthIssue(t, store, project.ID, "Root", nil)
	scopedCtx := withScopedAuthorizationTestPrincipal(t, store, project, root)
	failure := errors.New("synthetic buffer failure")
	for _, scoped := range []bool{false, true} {
		t.Run(map[bool]string{false: "project", true: "scoped"}[scoped], func(t *testing.T) {
			var logs bytes.Buffer
			logger := slog.New(slog.NewTextHandler(&logs, nil))
			next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.(*bufferedScopedResponse).writeErr = failure })
			ctx := t.Context()
			var handler http.Handler
			if scoped {
				ctx = scopedCtx
				handler = withScopedPrincipalRevalidation(logger, store, next)
			} else {
				handler = withProjectAuthorization(logger, store, true, false, selfAuthenticatedRouteMatcher{}, noProjectDataRouteMatcher{}, next)
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/v1/issues?secret=hidden", nil))
			require.Equal(t, http.StatusInternalServerError, rec.Code)
			require.Contains(t, logs.String(), failure.Error())
			require.Contains(t, logs.String(), "prepare ")
			require.Contains(t, logs.String(), "GET")
			require.Contains(t, logs.String(), "/api/v1/issues")
			require.NotContains(t, logs.String(), "secret=hidden")
		})
	}
}

// The context changes just after classification, simulating a disconnect
// between the decision to return 500 and the diagnostic write.
type disconnectAfterCheck struct {
	context.Context
	checks int
}

func (c *disconnectAfterCheck) Err() error {
	c.checks++
	if c.checks > 1 {
		return context.Canceled
	}
	return nil
}

func TestAuthorizationCancellationDecisionIsStable(t *testing.T) {
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	ctx := &disconnectAfterCheck{Context: context.Background()}
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/test", nil)
	rec := httptest.NewRecorder()
	writeProjectAuthorizationError(logger, rec, req, "test operation", context.Canceled)
	require.Equal(t, http.StatusInternalServerError, rec.Code)
	require.Contains(t, logs.String(), "context canceled")
	require.Equal(t, 1, ctx.checks)
}

// These faults occur after dispatch, where the listener fixture's handler may
// perform unrelated reads before the response revalidation.
type releaseFaultStore struct {
	db.Storage
	projectReads int
	fail         string
	err          error
}

func (s *releaseFaultStore) ProjectByUID(ctx context.Context, uid string) (db.Project, error) {
	s.projectReads++
	if s.fail == "project" && s.projectReads == 2 {
		return db.Project{}, s.err
	}
	return s.Storage.ProjectByUID(ctx, uid)
}
func (s *releaseFaultStore) IssueInScope(ctx context.Context, scope db.APITokenScope, ids ...int64) (bool, error) {
	if s.fail == "issue" {
		return false, s.err
	}
	return s.Storage.IssueInScope(ctx, scope, ids...)
}
func TestScopedReleaseFailuresAreLogged(t *testing.T) {
	store, err := sqlitestore.Open(t.Context(), filepath.Join(t.TempDir(), "kata.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	project, err := store.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	root := createScopedAuthIssue(t, store, project.ID, "Root", nil)
	ctx := withScopedAuthorizationTestPrincipal(t, store, project, root)
	for _, mode := range []string{"project", "issue"} {
		t.Run(mode, func(t *testing.T) {
			var logs bytes.Buffer
			failure := errors.New("synthetic release failure")
			handler := withScopedPrincipalRevalidation(slog.New(slog.NewTextHandler(&logs, nil)), &releaseFaultStore{Storage: store, fail: mode, err: failure}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				db.RecordIssueScopeTarget(r.Context(), root.ID)
				w.WriteHeader(http.StatusNoContent)
			}))
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/v1/issues", nil))
			require.Equal(t, http.StatusInternalServerError, rec.Code)
			require.Contains(t, logs.String(), "revalidate scoped response")
			require.Contains(t, logs.String(), failure.Error())
			require.Contains(t, logs.String(), "GET")
			require.Contains(t, logs.String(), "/api/v1/issues")
		})
	}
}
