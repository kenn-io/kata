package daemon_test

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
)

type cancelFaultStore struct {
	db.Storage

	mu                     sync.Mutex
	onProjectAccessRev     func(ctx context.Context, call int) error
	projectAccessRevCalls  int
	onAnonymousProjAccess  func(ctx context.Context) error
	onAuthorizeFedToken    func(ctx context.Context) error
	onReadFederation       func(ctx context.Context) error
	onProjectByID          func(ctx context.Context) error
	onListProjects         func(ctx context.Context) error
	readFederationReturned chan struct{}
}

func (s *cancelFaultStore) ProjectAccessRevision(ctx context.Context) (int64, error) {
	s.mu.Lock()
	s.projectAccessRevCalls++
	call := s.projectAccessRevCalls
	hook := s.onProjectAccessRev
	s.mu.Unlock()
	if hook != nil {
		if err := hook(ctx, call); err != nil {
			return 0, err
		}
	}
	return s.Storage.ProjectAccessRevision(ctx)
}

func (s *cancelFaultStore) AnonymousProjectAccess(ctx context.Context, projectID int64) (string, bool, error) {
	s.mu.Lock()
	hook := s.onAnonymousProjAccess
	s.mu.Unlock()
	if hook != nil {
		if err := hook(ctx); err != nil {
			return "", false, err
		}
	}
	return s.Storage.AnonymousProjectAccess(ctx, projectID)
}

func (s *cancelFaultStore) AuthorizeFederationToken(ctx context.Context, token string, projectID int64, capability string) (db.FederationEnrollment, error) {
	s.mu.Lock()
	hook := s.onAuthorizeFedToken
	s.mu.Unlock()
	if hook != nil {
		if err := hook(ctx); err != nil {
			return db.FederationEnrollment{}, err
		}
	}
	return s.Storage.AuthorizeFederationToken(ctx, token, projectID, capability)
}

func (s *cancelFaultStore) ReadFederation(ctx context.Context, params db.FederationReadParams) (db.FederationReadResult, error) {
	s.mu.Lock()
	hook := s.onReadFederation
	returned := s.readFederationReturned
	s.mu.Unlock()
	if hook != nil {
		if err := hook(ctx); err != nil {
			return db.FederationReadResult{}, err
		}
	}
	result, err := s.Storage.ReadFederation(ctx, params)
	if returned != nil {
		select {
		case returned <- struct{}{}:
		default:
		}
	}
	return result, err
}

func (s *cancelFaultStore) ProjectByID(ctx context.Context, id int64) (db.Project, error) {
	s.mu.Lock()
	hook := s.onProjectByID
	s.mu.Unlock()
	if hook != nil {
		if err := hook(ctx); err != nil {
			return db.Project{}, err
		}
	}
	return s.Storage.ProjectByID(ctx, id)
}

func (s *cancelFaultStore) ListProjects(ctx context.Context) ([]db.Project, error) {
	s.mu.Lock()
	hook := s.onListProjects
	s.mu.Unlock()
	if hook != nil {
		if err := hook(ctx); err != nil {
			return nil, err
		}
	}
	return s.Storage.ListProjects(ctx)
}

type funcHostAccess struct {
	authorize func(context.Context, daemon.HostAccessRequest) (daemon.HostAccessDecision, error)
}

func (f funcHostAccess) Authorize(ctx context.Context, req daemon.HostAccessRequest) (daemon.HostAccessDecision, error) {
	return f.authorize(ctx, req)
}

type funcHostFederationAccess struct {
	authorize func(context.Context, daemon.HostFederationAccessRequest) (daemon.HostFederationAccessDecision, error)
}

func (f funcHostFederationAccess) AuthorizeFederation(ctx context.Context, req daemon.HostFederationAccessRequest) (daemon.HostFederationAccessDecision, error) {
	return f.authorize(ctx, req)
}

func openCancelTestStore(t *testing.T) (*sqlitestore.Store, db.Project, string) {
	t.Helper()
	store, err := sqlitestore.Open(t.Context(), filepath.Join(t.TempDir(), "kata.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	project, err := store.CreateProject(t.Context(), "hub-project")
	require.NoError(t, err)
	_, err = store.EnableProjectFederation(t.Context(), project.ID, "tester")
	require.NoError(t, err)
	const token = "cancel-test-federation-token" //nolint:gosec // test-only bearer token
	_, err = store.CreateFederationEnrollment(t.Context(), db.CreateFederationEnrollmentParams{
		Token:            token,
		SpokeInstanceUID: federationTestSpokeUID,
		ProjectID:        &project.ID,
		Capabilities:     "pull",
		Actor:            "tester",
	})
	require.NoError(t, err)
	return store, project, token
}

func newWatchHTTPRequest(ctx context.Context, projectID int64, token, wait string) *http.Request {
	body := bytes.NewReader([]byte(`{"after_id":0,"projects":[]}`))
	path := fmt.Sprintf("/api/v1/projects/%d/federation/events:watch?wait=%s", projectID, wait)
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, path, body)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	return req
}

func assertErrorEnvelope(t *testing.T, rec *httptest.ResponseRecorder, wantStatus int, wantCode string) {
	t.Helper()
	assert.Equal(t, wantStatus, rec.Code, "body: %s", rec.Body.String())
	var env api.ErrorEnvelope
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &env), "body: %s", rec.Body.String())
	assert.Equal(t, wantStatus, env.Status)
	if wantCode != "" {
		assert.Equal(t, wantCode, env.Error.Code)
	}
}

func TestFederationWatchClientCancelMapsTo499AcrossAuthAndHold(t *testing.T) {
	t.Run("held watch canceled by client", func(t *testing.T) {
		baseStore, project, token := openCancelTestStore(t)
		faultStore := &cancelFaultStore{
			Storage:                baseStore,
			readFederationReturned: make(chan struct{}, 1),
		}
		srv := daemon.NewServer(daemon.ServerConfig{DB: faultStore})
		t.Cleanup(func() { _ = srv.Close() })

		reqCtx, cancel := context.WithCancel(t.Context())
		defer cancel()

		rec := httptest.NewRecorder()
		done := make(chan struct{})
		go func() {
			defer close(done)
			srv.Handler().ServeHTTP(rec, newWatchHTTPRequest(reqCtx, project.ID, token, "30"))
		}()

		<-faultStore.readFederationReturned
		cancel()
		<-done

		assertErrorEnvelope(t, rec, api.StatusClientClosedRequest, api.CodeClientClosed)
	})

	t.Run("held poll canceled by client", func(t *testing.T) {
		baseStore, project, token := openCancelTestStore(t)
		faultStore := &cancelFaultStore{
			Storage:                baseStore,
			readFederationReturned: make(chan struct{}, 1),
		}
		srv := daemon.NewServer(daemon.ServerConfig{DB: faultStore})
		t.Cleanup(func() { _ = srv.Close() })

		reqCtx, cancel := context.WithCancel(t.Context())
		defer cancel()

		req := httptest.NewRequestWithContext(reqCtx, http.MethodGet,
			fmt.Sprintf("/api/v1/projects/%d/federation/events?after_id=0&wait=30", project.ID), nil)
		req.Header.Set("Authorization", "Bearer "+token)

		rec := httptest.NewRecorder()
		done := make(chan struct{})
		go func() {
			defer close(done)
			srv.Handler().ServeHTTP(rec, req)
		}()

		<-faultStore.readFederationReturned
		cancel()
		<-done

		assertErrorEnvelope(t, rec, api.StatusClientClosedRequest, api.CodeClientClosed)
	})

	t.Run("watch ReadFederation canceled by client does not mark project ready", func(t *testing.T) {
		baseStore, project, token := openCancelTestStore(t)
		reqCtx, cancel := context.WithCancel(t.Context())
		defer cancel()

		faultStore := &cancelFaultStore{
			Storage: baseStore,
			onReadFederation: func(ctx context.Context) error {
				cancel()
				return ctx.Err()
			},
		}
		srv := daemon.NewServer(daemon.ServerConfig{DB: faultStore})
		t.Cleanup(func() { _ = srv.Close() })

		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, newWatchHTTPRequest(reqCtx, project.ID, token, "0"))

		assertErrorEnvelope(t, rec, api.StatusClientClosedRequest, api.CodeClientClosed)
	})

	t.Run("watch authorization token lookup canceled by client", func(t *testing.T) {
		baseStore, project, token := openCancelTestStore(t)
		reqCtx, cancel := context.WithCancel(t.Context())
		defer cancel()

		faultStore := &cancelFaultStore{
			Storage: baseStore,
			onAuthorizeFedToken: func(ctx context.Context) error {
				cancel()
				return ctx.Err()
			},
		}
		srv := daemon.NewServer(daemon.ServerConfig{DB: faultStore})
		t.Cleanup(func() { _ = srv.Close() })

		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, newWatchHTTPRequest(reqCtx, project.ID, token, "0"))

		assertErrorEnvelope(t, rec, api.StatusClientClosedRequest, api.CodeClientClosed)
	})

	t.Run("watch HostFederationAccess canceled by client", func(t *testing.T) {
		baseStore, project, token := openCancelTestStore(t)
		reqCtx, cancel := context.WithCancel(t.Context())
		defer cancel()

		srv := daemon.NewServer(daemon.ServerConfig{
			DB: baseStore,
			HostFederationAccess: funcHostFederationAccess{
				authorize: func(ctx context.Context, _ daemon.HostFederationAccessRequest) (daemon.HostFederationAccessDecision, error) {
					cancel()
					return daemon.HostFederationAccessDecision{}, ctx.Err()
				},
			},
		})
		t.Cleanup(func() { _ = srv.Close() })

		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, newWatchHTTPRequest(reqCtx, project.ID, token, "0"))

		assertErrorEnvelope(t, rec, api.StatusClientClosedRequest, api.CodeClientClosed)
	})

	t.Run("withProjectAuthorization pre-handler revision read canceled by client", func(t *testing.T) {
		baseStore, project, token := openCancelTestStore(t)
		reqCtx, cancel := context.WithCancel(t.Context())
		defer cancel()

		faultStore := &cancelFaultStore{
			Storage: baseStore,
			onProjectAccessRev: func(ctx context.Context, call int) error {
				if call == 1 {
					cancel()
					return ctx.Err()
				}
				return nil
			},
		}
		srv := daemon.NewServer(daemon.ServerConfig{DB: faultStore})
		t.Cleanup(func() { _ = srv.Close() })

		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, newWatchHTTPRequest(reqCtx, project.ID, token, "0"))

		assertErrorEnvelope(t, rec, api.StatusClientClosedRequest, api.CodeClientClosed)
	})

	t.Run("withProjectAuthorization admitURLProject canceled by client", func(t *testing.T) {
		baseStore, project, token := openCancelTestStore(t)
		reqCtx, cancel := context.WithCancel(t.Context())
		defer cancel()

		faultStore := &cancelFaultStore{
			Storage: baseStore,
			onAnonymousProjAccess: func(ctx context.Context) error {
				cancel()
				return ctx.Err()
			},
		}
		srv := daemon.NewServer(daemon.ServerConfig{DB: faultStore})
		t.Cleanup(func() { _ = srv.Close() })

		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, newWatchHTTPRequest(reqCtx, project.ID, token, "0"))

		assertErrorEnvelope(t, rec, api.StatusClientClosedRequest, api.CodeClientClosed)
	})

	t.Run("requestProjectScope canceled by client", func(t *testing.T) {
		baseStore, project, token := openCancelTestStore(t)
		reqCtx, cancel := context.WithCancel(t.Context())
		defer cancel()

		faultStore := &cancelFaultStore{
			Storage: baseStore,
			onProjectByID: func(ctx context.Context) error {
				cancel()
				return ctx.Err()
			},
		}
		srv := daemon.NewServer(daemon.ServerConfig{DB: faultStore})
		t.Cleanup(func() { _ = srv.Close() })

		req := newWatchHTTPRequest(reqCtx, project.ID, token, "0")
		req.Header.Set("X-Kata-Project-Scope", `["id:`+strconv.FormatInt(project.ID, 10)+`"]`)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)

		assertErrorEnvelope(t, rec, api.StatusClientClosedRequest, api.CodeClientClosed)
	})
}

func TestMiddlewareAndHandlerClientCancelAndFailClosedInvariant(t *testing.T) {
	t.Run("preauthorizeHostFederationBody canceled by client", func(t *testing.T) {
		baseStore, project, token := openCancelTestStore(t)
		reqCtx, cancel := context.WithCancel(t.Context())
		defer cancel()

		srv := daemon.NewServer(daemon.ServerConfig{
			DB: baseStore,
			HostAccess: funcHostAccess{
				authorize: func(ctx context.Context, _ daemon.HostAccessRequest) (daemon.HostAccessDecision, error) {
					cancel()
					return daemon.HostAccessDecision{}, ctx.Err()
				},
			},
		})
		t.Cleanup(func() { _ = srv.Close() })

		req := newWatchHTTPRequest(reqCtx, project.ID, token, "0")
		req = req.WithContext(daemon.WithPrincipal(req.Context(), daemon.Principal{
			Kind: daemon.PrincipalHost, Subject: "sub-1", Actor: "tester",
		}))
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)

		assertErrorEnvelope(t, rec, api.StatusClientClosedRequest, api.CodeClientClosed)
	})

	t.Run("withHostAccess canceled by client", func(t *testing.T) {
		baseStore, _, _ := openCancelTestStore(t)
		reqCtx, cancel := context.WithCancel(t.Context())
		defer cancel()

		srv := daemon.NewServer(daemon.ServerConfig{
			DB: baseStore,
			HostAccess: funcHostAccess{
				authorize: func(ctx context.Context, _ daemon.HostAccessRequest) (daemon.HostAccessDecision, error) {
					cancel()
					return daemon.HostAccessDecision{}, ctx.Err()
				},
			},
		})
		t.Cleanup(func() { _ = srv.Close() })

		req := httptest.NewRequestWithContext(reqCtx, http.MethodGet, "/api/v1/projects", nil)
		req = req.WithContext(daemon.WithPrincipal(req.Context(), daemon.Principal{
			Kind: daemon.PrincipalHost, Subject: "sub-1", Actor: "tester",
		}))
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)

		assertErrorEnvelope(t, rec, api.StatusClientClosedRequest, api.CodeClientClosed)
	})

	t.Run("authorizeHostHTTP canceled by client", func(t *testing.T) {
		baseStore, _, _ := openCancelTestStore(t)
		reqCtx, cancel := context.WithCancel(t.Context())
		defer cancel()

		srv := daemon.NewServer(daemon.ServerConfig{
			DB: baseStore,
			HostAccess: funcHostAccess{
				authorize: func(ctx context.Context, _ daemon.HostAccessRequest) (daemon.HostAccessDecision, error) {
					cancel()
					return daemon.HostAccessDecision{}, ctx.Err()
				},
			},
		})
		t.Cleanup(func() { _ = srv.Close() })

		req := httptest.NewRequestWithContext(reqCtx, http.MethodGet, "/openapi.yaml", nil)
		req = req.WithContext(daemon.WithPrincipal(req.Context(), daemon.Principal{
			Kind: daemon.PrincipalHost, Subject: "sub-1", Actor: "tester",
		}))
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)

		assertErrorEnvelope(t, rec, api.StatusClientClosedRequest, api.CodeClientClosed)
	})

	t.Run("ordinary handler store read canceled by client", func(t *testing.T) {
		baseStore, _, _ := openCancelTestStore(t)
		reqCtx, cancel := context.WithCancel(t.Context())
		defer cancel()

		faultStore := &cancelFaultStore{
			Storage: baseStore,
			onListProjects: func(ctx context.Context) error {
				cancel()
				return fmt.Errorf("list projects: %w", ctx.Err())
			},
		}
		srv := daemon.NewServer(daemon.ServerConfig{DB: faultStore})
		t.Cleanup(func() { _ = srv.Close() })

		req := httptest.NewRequestWithContext(reqCtx, http.MethodGet, "/api/v1/projects", nil)
		req = req.WithContext(daemon.WithPrincipal(req.Context(), daemon.Principal{
			Kind: daemon.PrincipalTrustedProxy, Subject: "sub-1", Actor: "tester",
		}))
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)

		assertErrorEnvelope(t, rec, api.StatusClientClosedRequest, api.CodeClientClosed)
	})

	t.Run("revalidateRelease cancel withholds 200 response body fail-closed", func(t *testing.T) {
		baseStore, project, _ := openCancelTestStore(t)
		reqCtx, cancel := context.WithCancel(t.Context())
		defer cancel()

		faultStore := &cancelFaultStore{
			Storage: baseStore,
			onProjectAccessRev: func(ctx context.Context, call int) error {
				if call == 2 {
					// Cancel during post-handler revalidateRelease after GET /api/v1/projects succeeded.
					cancel()
					return ctx.Err()
				}
				return nil
			},
		}
		srv := daemon.NewServer(daemon.ServerConfig{DB: faultStore})
		t.Cleanup(func() { _ = srv.Close() })

		req := httptest.NewRequestWithContext(reqCtx, http.MethodGet, "/api/v1/projects", nil)
		req = req.WithContext(daemon.WithPrincipal(req.Context(), daemon.Principal{
			Kind: daemon.PrincipalTrustedProxy, Subject: "sub-1", Actor: "tester",
		}))
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)

		assertErrorEnvelope(t, rec, api.StatusClientClosedRequest, api.CodeClientClosed)
		assert.NotContains(t, rec.Body.String(), project.Name, "un-revalidated 200 payload must never be released")
	})
}

func TestNonClientCancelFailuresStay5xx(t *testing.T) {
	t.Run("server deadline exceeded on held watch stays 500", func(t *testing.T) {
		baseStore, project, token := openCancelTestStore(t)
		faultStore := &cancelFaultStore{
			Storage: baseStore,
			onReadFederation: func(context.Context) error {
				return context.DeadlineExceeded
			},
		}
		srv := daemon.NewServer(daemon.ServerConfig{DB: faultStore})
		t.Cleanup(func() { _ = srv.Close() })

		// Already-expired deadline simulates a server-side deadline expiry.
		reqCtx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
		defer cancel()

		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, newWatchHTTPRequest(reqCtx, project.ID, token, "0"))

		assert.GreaterOrEqual(t, rec.Code, 500, "deadline exceeded must stay 5xx: %s", rec.Body.String())
	})

	t.Run("server deadline exceeded in HostFederationAccess stays 503", func(t *testing.T) {
		baseStore, project, token := openCancelTestStore(t)
		var deadlineCancel context.CancelFunc
		srv := daemon.NewServer(daemon.ServerConfig{
			DB: baseStore,
			HostFederationAccess: funcHostFederationAccess{
				authorize: func(_ context.Context, _ daemon.HostFederationAccessRequest) (daemon.HostFederationAccessDecision, error) {
					return daemon.HostFederationAccessDecision{}, context.DeadlineExceeded
				},
			},
		})
		t.Cleanup(func() { _ = srv.Close() })

		reqCtx, cancel := context.WithTimeout(t.Context(), time.Hour)
		deadlineCancel = cancel
		defer deadlineCancel()

		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, newWatchHTTPRequest(reqCtx, project.ID, token, "0"))

		assertErrorEnvelope(t, rec, http.StatusServiceUnavailable, "access_unavailable")
	})

	t.Run("custom cancel cause on BaseContext stays 500 on held watch", func(t *testing.T) {
		baseStore, project, token := openCancelTestStore(t)
		faultStore := &cancelFaultStore{
			Storage:                baseStore,
			readFederationReturned: make(chan struct{}, 1),
		}
		srv := daemon.NewServer(daemon.ServerConfig{DB: faultStore})
		t.Cleanup(func() { _ = srv.Close() })

		hostShutdownErr := errors.New("embedding host shutdown")
		baseCtx, cancelBase := context.WithCancelCause(t.Context())
		defer cancelBase(nil)

		statusCh := make(chan int, 1)
		wrappedHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			rec := &statusCaptureWriter{ResponseWriter: w}
			srv.Handler().ServeHTTP(rec, r)
			statusCh <- rec.status
		})

		var lc net.ListenConfig
		ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
		require.NoError(t, err)
		httpSrv := &http.Server{
			Handler:           wrappedHandler,
			ReadHeaderTimeout: 5 * time.Second,
			BaseContext:       func(net.Listener) context.Context { return baseCtx },
		}
		serveDone := make(chan struct{})
		go func() {
			defer close(serveDone)
			_ = httpSrv.Serve(ln)
		}()
		t.Cleanup(func() {
			cancelBase(hostShutdownErr)
			_ = httpSrv.Shutdown(context.WithoutCancel(t.Context()))
			<-serveDone
		})

		clientDone := make(chan struct{})
		go func() {
			defer close(clientDone)
			url := fmt.Sprintf("http://%s/api/v1/projects/%d/federation/events:watch?wait=30", ln.Addr().String(), project.ID)
			req, reqErr := http.NewRequestWithContext(t.Context(), http.MethodPost, url, bytes.NewReader([]byte(`{"after_id":0,"projects":[]}`)))
			if reqErr != nil {
				return
			}
			req.Header.Set("Authorization", "Bearer "+token)
			req.Header.Set("Content-Type", "application/json")
			resp, doErr := http.DefaultClient.Do(req) //nolint:gosec // test-owned loopback listener
			if doErr == nil {
				_ = resp.Body.Close()
			}
		}()

		<-faultStore.readFederationReturned
		cancelBase(hostShutdownErr)

		status := <-statusCh
		<-clientDone
		assert.GreaterOrEqual(t, status, 500, "custom BaseContext cancel cause must stay 5xx, got %d", status)
	})

	t.Run("custom cancel cause in HostFederationAccess stays 5xx", func(t *testing.T) {
		baseStore, project, token := openCancelTestStore(t)
		hostShutdownErr := errors.New("embedding host shutdown")
		reqCtx, cancelCustom := context.WithCancelCause(t.Context())
		defer cancelCustom(nil)

		srv := daemon.NewServer(daemon.ServerConfig{
			DB: baseStore,
			HostFederationAccess: funcHostFederationAccess{
				authorize: func(ctx context.Context, _ daemon.HostFederationAccessRequest) (daemon.HostFederationAccessDecision, error) {
					cancelCustom(hostShutdownErr)
					return daemon.HostFederationAccessDecision{}, ctx.Err()
				},
			},
		})
		t.Cleanup(func() { _ = srv.Close() })

		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, newWatchHTTPRequest(reqCtx, project.ID, token, "0"))

		assert.GreaterOrEqual(t, rec.Code, 500, "custom cancel cause must stay 5xx: %s", rec.Body.String())
	})

	t.Run("mixed joined error on client cancel stays 5xx", func(t *testing.T) {
		baseStore, project, token := openCancelTestStore(t)
		reqCtx, cancel := context.WithCancel(t.Context())
		defer cancel()

		dbErr := errors.New("disk I/O error")
		faultStore := &cancelFaultStore{
			Storage: baseStore,
			onAuthorizeFedToken: func(ctx context.Context) error {
				cancel()
				return errors.Join(dbErr, ctx.Err())
			},
		}
		srv := daemon.NewServer(daemon.ServerConfig{DB: faultStore})
		t.Cleanup(func() { _ = srv.Close() })

		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, newWatchHTTPRequest(reqCtx, project.ID, token, "0"))

		assert.GreaterOrEqual(t, rec.Code, 500, "mixed joined error must stay 5xx: %s", rec.Body.String())
	})

	t.Run("real HostFederationAccess error followed by client disconnect stays 5xx", func(t *testing.T) {
		baseStore, project, token := openCancelTestStore(t)
		reqCtx, cancel := context.WithCancel(t.Context())
		defer cancel()

		faultStore := &cancelFaultStore{
			Storage: baseStore,
			onProjectAccessRev: func(ctx context.Context, call int) error {
				if call == 2 {
					// Simulate client disconnecting right before post-handler revalidateRelease runs.
					cancel()
					return ctx.Err()
				}
				return nil
			},
		}
		srv := daemon.NewServer(daemon.ServerConfig{
			DB: faultStore,
			HostFederationAccess: funcHostFederationAccess{
				authorize: func(_ context.Context, _ daemon.HostFederationAccessRequest) (daemon.HostFederationAccessDecision, error) {
					return daemon.HostFederationAccessDecision{}, errors.New("policy backend down")
				},
			},
		})
		t.Cleanup(func() { _ = srv.Close() })

		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, newWatchHTTPRequest(reqCtx, project.ID, token, "0"))

		assert.GreaterOrEqual(t, rec.Code, 500, "real host error before client disconnect must stay 5xx: %s", rec.Body.String())
	})

	t.Run("real DB error followed by client disconnect stays 5xx", func(t *testing.T) {
		baseStore, project, token := openCancelTestStore(t)
		reqCtx, cancel := context.WithCancel(t.Context())
		defer cancel()

		faultStore := &cancelFaultStore{
			Storage: baseStore,
			onReadFederation: func(_ context.Context) error {
				// Real DB error occurs, then client disconnects before revalidateRelease runs.
				cancel()
				return errors.New("sqlite busy")
			},
		}
		srv := daemon.NewServer(daemon.ServerConfig{DB: faultStore})
		t.Cleanup(func() { _ = srv.Close() })

		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, newWatchHTTPRequest(reqCtx, project.ID, token, "0"))

		assert.GreaterOrEqual(t, rec.Code, 500, "real DB error before client disconnect must stay 5xx: %s", rec.Body.String())
	})

	t.Run("withHostAccess deadline exceeded stays 503", func(t *testing.T) {
		baseStore, _, _ := openCancelTestStore(t)
		srv := daemon.NewServer(daemon.ServerConfig{
			DB: baseStore,
			HostAccess: funcHostAccess{
				authorize: func(_ context.Context, _ daemon.HostAccessRequest) (daemon.HostAccessDecision, error) {
					return daemon.HostAccessDecision{}, context.DeadlineExceeded
				},
			},
		})
		t.Cleanup(func() { _ = srv.Close() })

		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/projects", nil)
		req = req.WithContext(daemon.WithPrincipal(req.Context(), daemon.Principal{
			Kind: daemon.PrincipalHost, Subject: "sub-1", Actor: "tester",
		}))
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)

		assertErrorEnvelope(t, rec, http.StatusServiceUnavailable, "access_unavailable")
	})

	t.Run("real HostAccess error followed by client disconnect stays 5xx", func(t *testing.T) {
		baseStore, _, _ := openCancelTestStore(t)
		reqCtx, cancel := context.WithCancel(t.Context())
		defer cancel()

		faultStore := &cancelFaultStore{
			Storage: baseStore,
			onProjectAccessRev: func(ctx context.Context, call int) error {
				if call == 2 {
					cancel()
					return ctx.Err()
				}
				return nil
			},
		}
		srv := daemon.NewServer(daemon.ServerConfig{
			DB: faultStore,
			HostAccess: funcHostAccess{
				authorize: func(_ context.Context, _ daemon.HostAccessRequest) (daemon.HostAccessDecision, error) {
					return daemon.HostAccessDecision{}, errors.New("host policy service down")
				},
			},
		})
		t.Cleanup(func() { _ = srv.Close() })

		req := httptest.NewRequestWithContext(reqCtx, http.MethodGet, "/api/v1/projects", nil)
		req = req.WithContext(daemon.WithPrincipal(req.Context(), daemon.Principal{
			Kind: daemon.PrincipalHost, Subject: "sub-1", Actor: "tester",
		}))
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)

		assert.GreaterOrEqual(t, rec.Code, 500, "real HostAccess error before client disconnect must stay 5xx: %s", rec.Body.String())
	})
}

type statusCaptureWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusCaptureWriter) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusCaptureWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.ResponseWriter.Write(b)
}
