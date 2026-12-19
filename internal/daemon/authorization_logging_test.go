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

var errAuthorizationFailure = errors.New("synthetic storage failure")

func (s *authorizationFailureStore) MaxEventID(context.Context) (int64, error) {
	if s.fail == "cursor" {
		return 0, errAuthorizationFailure
	}
	return 0, nil
}
func (s *authorizationFailureStore) ProjectAccessRevision(context.Context) (int64, error) {
	s.revisionReads++
	if s.fail == "revision" || (s.fail == "release" && s.revisionReads == 2) {
		return 0, errAuthorizationFailure
	}
	return 1, nil
}
func (s *authorizationFailureStore) AnonymousAccessibleProjectUIDs(context.Context) ([]string, error) {
	if s.fail == "projects" {
		return nil, errAuthorizationFailure
	}
	return []string{}, nil
}
func (s *authorizationFailureStore) AnonymousProjectAccess(context.Context, int64) (string, bool, error) {
	return "", false, errAuthorizationFailure
}
func (s *authorizationFailureStore) ProjectByID(context.Context, int64) (db.Project, error) {
	return db.Project{}, errAuthorizationFailure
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
			handler := withProjectAuthorization(slog.Default(), store, true, false, matcher, noProjectDataRouteMatcher{}, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, tc.path+"?secret=hidden", nil)
			if tc.header {
				req.Header.Set(projectscope.Header, `["id:7"]`)
			}
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, req)
			require.Equal(t, http.StatusInternalServerError, response.Code)
			require.Contains(t, response.Body.String(), `"message":"internal error"`)
			require.NotContains(t, response.Body.String(), errAuthorizationFailure.Error())
			require.Contains(t, logs.String(), errAuthorizationFailure.Error())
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
	handler := withProjectAuthorization(slog.Default(), store, true, false, selfAuthenticatedRouteMatcher{}, noProjectDataRouteMatcher{}, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.(*bufferedScopedResponse).writeErr = errAuthorizationFailure
	}))
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/issues", nil))
	require.Equal(t, http.StatusInternalServerError, response.Code)
	require.Contains(t, logs.String(), errAuthorizationFailure.Error())
	require.Contains(t, logs.String(), "GET")
	require.Contains(t, logs.String(), "/api/v1/issues")
}

type scopedLoggingStore struct {
	db.Storage
	fail     string
	projects int
}

func (s *scopedLoggingStore) APITokenByID(ctx context.Context, id int64) (db.APIToken, error) {
	if s.fail == "canceled" {
		return db.APIToken{}, context.Canceled
	}
	if s.fail == "deadline" {
		return db.APIToken{}, context.DeadlineExceeded
	}
	if s.fail == "token" {
		return db.APIToken{}, errAuthorizationFailure
	}
	return s.Storage.APITokenByID(ctx, id)
}

func TestScopedAuthorizationCancellationIsNotLogged(t *testing.T) {
	store, err := sqlitestore.Open(t.Context(), filepath.Join(t.TempDir(), "kata.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	project, err := store.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	root := createScopedAuthIssue(t, store, project.ID, "Root", nil)
	ctx := withScopedAuthorizationTestPrincipal(t, store, project, root)
	for _, mode := range []string{"canceled", "deadline"} {
		t.Run(mode, func(t *testing.T) {
			var logs bytes.Buffer
			logger := slog.New(slog.NewTextHandler(&logs, nil))
			handler := withScopedPrincipalRevalidation(logger, &scopedLoggingStore{Storage: store, fail: mode}, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Fatal("unexpected handler call") }))
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/v1/issues", nil))
			require.Equal(t, http.StatusInternalServerError, response.Code)
			require.Empty(t, logs.String())
		})
	}
}
func (s *scopedLoggingStore) ProjectByUID(ctx context.Context, uid string) (db.Project, error) {
	s.projects++
	if s.fail == "project" && s.projects == 2 {
		return db.Project{}, errAuthorizationFailure
	}
	return s.Storage.ProjectByUID(ctx, uid)
}

func (s scopedLoggingStore) IssueInScope(context.Context, db.APITokenScope, ...int64) (bool, error) {
	return false, errAuthorizationFailure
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
	for _, mode := range []string{"buffer", "release", "token", "project"} {
		t.Run(mode, func(t *testing.T) {
			logs.Reset()
			handler := withScopedPrincipalRevalidation(slog.Default(), &scopedLoggingStore{Storage: store, fail: mode}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch mode {
				case "buffer":
					w.(*bufferedScopedResponse).writeErr = errAuthorizationFailure
				case "release":
					db.RecordIssueScopeTarget(r.Context(), root.ID)
				}
			}))
			response := httptest.NewRecorder()
			req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/v1/issues?secret=hidden", nil)
			handler.ServeHTTP(response, req)
			require.Equal(t, http.StatusInternalServerError, response.Code)
			if mode == "buffer" || mode == "release" {
				require.Contains(t, response.Body.String(), `"message":"internal error"`)
				require.NotContains(t, response.Body.String(), errAuthorizationFailure.Error())
			}
			require.Contains(t, logs.String(), errAuthorizationFailure.Error())
			require.Contains(t, logs.String(), "GET")
			require.Contains(t, logs.String(), "/api/v1/issues")
			require.NotContains(t, logs.String(), "secret=hidden")
		})
	}
}

func TestAuthorizationLoggerConfiguredAndCancellation(t *testing.T) {
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeAuthorizationInternalError(logger, w, r, "test", errAuthorizationFailure)
	})
	handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/test", nil))
	require.Contains(t, logs.String(), errAuthorizationFailure.Error())
	logs.Reset()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(ctx, http.MethodGet, "/test", nil))
	require.Contains(t, logs.String(), errAuthorizationFailure.Error())
	logs.Reset()
	logAuthorizationError(logger, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/test", nil), "test", context.Canceled)
	logAuthorizationError(logger, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/test", nil), "test", context.DeadlineExceeded)
	require.Empty(t, logs.String())
}
