package daemon

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
	"go.kenn.io/kata/internal/projectscope"
)

type authorizationFailureStore struct {
	db.Storage
	fail          string
	revisionReads int
}

var authorizationFailure = errors.New("synthetic storage failure")

func (s *authorizationFailureStore) MaxEventID(context.Context) (int64, error) {
	if s.fail == "cursor" {
		return 0, authorizationFailure
	}
	return 0, nil
}
func (s *authorizationFailureStore) ProjectAccessRevision(context.Context) (int64, error) {
	s.revisionReads++
	if s.fail == "revision" || (s.fail == "release" && s.revisionReads == 2) {
		return 0, authorizationFailure
	}
	return 1, nil
}
func (s *authorizationFailureStore) AnonymousAccessibleProjectUIDs(context.Context) ([]string, error) {
	if s.fail == "projects" {
		return nil, authorizationFailure
	}
	return []string{}, nil
}
func (s *authorizationFailureStore) AnonymousProjectAccess(context.Context, int64) (string, bool, error) {
	return "", false, authorizationFailure
}
func (s *authorizationFailureStore) ProjectByID(context.Context, int64) (db.Project, error) {
	return db.Project{}, authorizationFailure
}

func TestAuthorizationFailuresAreLogged(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	for _, tc := range []struct {
		name, path string
		header     bool
		transport  bool
	}{
		{"cursor", "/api/v1/events/stream", false, false},
		{"revision", "/api/v1/issues", false, false},
		{"projects", "/api/v1/issues", false, false},
		{"release", "/api/v1/issues", false, false},
		{"project", "/api/v1/issues", true, false},
		{"url", "/api/v1/projects/2/federation/events:ingest", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs.Reset()
			store := &authorizationFailureStore{fail: tc.name}
			matcher := selfAuthenticatedRouteMatcher{}
			if tc.transport {
				matcher = newSelfAuthenticatedRouteMatcher([]routeTemplate{{Method: http.MethodPost, Path: "/api/v1/projects/{project_id}/federation/events:ingest", URLProjectAuthority: true}})
			}
			handler := withProjectAuthorization(store, true, false, matcher, noProjectDataRouteMatcher{}, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, tc.path+"?secret=hidden", nil)
			if tc.header {
				req.Header.Set(projectscope.Header, `["id:7"]`)
			}
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, req)
			require.Equal(t, http.StatusInternalServerError, response.Code)
			require.Contains(t, response.Body.String(), `"message":"internal error"`)
			require.NotContains(t, response.Body.String(), authorizationFailure.Error())
			require.Contains(t, logs.String(), authorizationFailure.Error())
			require.Contains(t, logs.String(), http.MethodPost)
			require.Contains(t, logs.String(), tc.path)
			require.False(t, strings.Contains(logs.String(), "secret=hidden"))
		})
	}
}

// A failure while buffering a response must be diagnosable as well as fail closed.
func TestProjectAuthorizationBufferFailureIsLogged(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	store := &authorizationFailureStore{}
	handler := withProjectAuthorization(store, true, false, selfAuthenticatedRouteMatcher{}, noProjectDataRouteMatcher{}, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.(*bufferedScopedResponse).writeErr = authorizationFailure
	}))
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/issues", nil))
	require.Equal(t, http.StatusInternalServerError, response.Code)
	require.Contains(t, logs.String(), authorizationFailure.Error())
	require.Contains(t, logs.String(), "GET")
	require.Contains(t, logs.String(), "/api/v1/issues")
}

type scopedLoggingStore struct{ db.Storage }

func (s scopedLoggingStore) IssueInScope(context.Context, db.APITokenScope, ...int64) (bool, error) {
	return false, authorizationFailure
}

func TestScopedAuthorizationFailuresAreLogged(t *testing.T) {
	store, err := sqlitestore.Open(t.Context(), filepath.Join(t.TempDir(), "kata.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	project, err := store.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	root := createScopedAuthIssue(t, store, project.ID, "Root", nil)
	ctx := withScopedAuthorizationTestPrincipal(t, store, project, root)
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	for _, mode := range []string{"buffer", "release"} {
		t.Run(mode, func(t *testing.T) {
			logs.Reset()
			handler := withScopedPrincipalRevalidation(scopedLoggingStore{store}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if mode == "buffer" {
					w.(*bufferedScopedResponse).writeErr = authorizationFailure
				} else {
					db.RecordIssueScopeTarget(r.Context(), root.ID)
				}
			}))
			response := httptest.NewRecorder()
			req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/v1/issues?secret=hidden", nil)
			handler.ServeHTTP(response, req)
			require.Equal(t, http.StatusInternalServerError, response.Code)
			require.Contains(t, response.Body.String(), `"message":"internal error"`)
			require.NotContains(t, response.Body.String(), authorizationFailure.Error())
			require.Contains(t, logs.String(), authorizationFailure.Error())
			require.Contains(t, logs.String(), "GET")
			require.Contains(t, logs.String(), "/api/v1/issues")
			require.NotContains(t, logs.String(), "secret=hidden")
		})
	}
}
