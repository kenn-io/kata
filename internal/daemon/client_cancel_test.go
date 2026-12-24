package daemon_test

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

type cancelFaultStore struct {
	db.Storage
	revCalls atomic.Int32
	tokCalls atomic.Int32
	fault    map[string]func(context.Context) error
	onRead   chan struct{}
}

func (s *cancelFaultStore) fail(ctx context.Context, op string) error {
	if fn := s.fault[op]; fn != nil {
		return fn(ctx)
	}
	return nil
}

func (s *cancelFaultStore) MaxEventID(ctx context.Context) (int64, error) {
	if err := s.fail(ctx, "MaxEventID"); err != nil {
		return 0, err
	}
	return s.Storage.MaxEventID(ctx)
}

func (s *cancelFaultStore) ProjectAccessRevision(ctx context.Context) (int64, error) {
	if err := s.fail(ctx, fmt.Sprintf("ProjectAccessRevision#%d", s.revCalls.Add(1))); err != nil {
		return 0, err
	}
	return s.Storage.ProjectAccessRevision(ctx)
}

func (s *cancelFaultStore) APITokenByID(ctx context.Context, id int64) (db.APIToken, error) {
	if err := s.fail(ctx, fmt.Sprintf("APITokenByID#%d", s.tokCalls.Add(1))); err != nil {
		return db.APIToken{}, err
	}
	return s.Storage.APITokenByID(ctx, id)
}

func (s *cancelFaultStore) AnonymousAccessibleProjectUIDs(ctx context.Context) ([]string, error) {
	if err := s.fail(ctx, "AnonymousAccessibleProjectUIDs"); err != nil {
		return nil, err
	}
	return s.Storage.AnonymousAccessibleProjectUIDs(ctx)
}

func (s *cancelFaultStore) AnonymousProjectAccess(ctx context.Context, projectID int64) (string, bool, error) {
	if err := s.fail(ctx, "AnonymousProjectAccess"); err != nil {
		return "", false, err
	}
	return s.Storage.AnonymousProjectAccess(ctx, projectID)
}

func (s *cancelFaultStore) AuthorizeFederationToken(ctx context.Context, token string, projectID int64, capability string) (db.FederationEnrollment, error) {
	if err := s.fail(ctx, "AuthorizeFederationToken"); err != nil {
		return db.FederationEnrollment{}, err
	}
	return s.Storage.AuthorizeFederationToken(ctx, token, projectID, capability)
}

func (s *cancelFaultStore) ReadFederation(ctx context.Context, params db.FederationReadParams) (db.FederationReadResult, error) {
	if err := s.fail(ctx, "ReadFederation"); err != nil {
		return db.FederationReadResult{}, err
	}
	result, err := s.Storage.ReadFederation(ctx, params)
	if err == nil && len(result.Events) == 0 && result.ResetAfterID == 0 && s.onRead != nil {
		select {
		case s.onRead <- struct{}{}:
		default:
		}
	}
	return result, err
}

func (s *cancelFaultStore) ProjectByID(ctx context.Context, id int64) (db.Project, error) {
	if err := s.fail(ctx, "ProjectByID"); err != nil {
		return db.Project{}, err
	}
	return s.Storage.ProjectByID(ctx, id)
}

func (s *cancelFaultStore) ListProjects(ctx context.Context) ([]db.Project, error) {
	if err := s.fail(ctx, "ListProjects"); err != nil {
		return nil, err
	}
	return s.Storage.ListProjects(ctx)
}

func (s *cancelFaultStore) IssueScopedMembers(ctx context.Context, scope db.APITokenScope) ([]db.Issue, error) {
	if err := s.fail(ctx, "IssueScopedMembers"); err != nil {
		return nil, err
	}
	return s.Storage.IssueScopedMembers(ctx, scope)
}

type funcHostAccess func(context.Context, httpd.HostAccessRequest) (httpd.HostAccessDecision, error)

func (f funcHostAccess) Authorize(ctx context.Context, req httpd.HostAccessRequest) (httpd.HostAccessDecision, error) {
	return f(ctx, req)
}

type funcHostFederationAccess func(context.Context, httpd.HostFederationAccessRequest) (httpd.HostFederationAccessDecision, error)

func (f funcHostFederationAccess) AuthorizeFederation(ctx context.Context, req httpd.HostFederationAccessRequest) (httpd.HostFederationAccessDecision, error) {
	return f(ctx, req)
}

type cancelFixture struct {
	store     db.Storage
	project   db.Project
	scoped    httpd.Principal
	token     string
	cursor    int64
	watchPath string
	watchBody string
}

func newCancelFixture(t *testing.T) cancelFixture {
	t.Helper()
	store := daemontest.OpenTestDB(t).Db
	project, err := store.CreateProject(t.Context(), "hub-project")
	require.NoError(t, err)
	_, err = store.EnableProjectFederation(t.Context(), project.ID, "tester")
	require.NoError(t, err)
	root, _, err := store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "Root", Author: "tester"})
	require.NoError(t, err)
	expires := time.Now().UTC().Add(time.Hour)
	apiTok, _, err := store.CreateAPIToken(t.Context(), db.CreateAPITokenParams{
		PlaintextToken: "cancel-test-scoped-token", Actor: "tester", AdminActor: db.BootstrapActor,
		Scope:     &db.APITokenScope{Kind: db.APITokenScopeIssueSubtree, ProjectUID: project.UID, RootIssueUID: root.UID},
		ExpiresAt: &expires,
	})
	require.NoError(t, err)
	const token = "cancel-test-federation-token" //nolint:gosec // test-only bearer token
	_, err = store.CreateFederationEnrollment(t.Context(), db.CreateFederationEnrollmentParams{
		Token: token, SpokeInstanceUID: daemontest.FederationTestSpokeUID,
		ProjectID: &project.ID, Capabilities: "pull", Actor: "tester",
	})
	require.NoError(t, err)
	caughtUp, err := store.ReadFederation(t.Context(), db.FederationReadParams{ProjectID: project.ID, Limit: 100})
	require.NoError(t, err)
	return cancelFixture{
		store: store, project: project, token: token, cursor: caughtUp.NextAfterID,
		scoped: httpd.Principal{
			Kind: httpd.PrincipalDBToken, Actor: apiTok.Actor, TokenID: apiTok.ID,
			Scope: apiTok.Scope, ExpiresAt: apiTok.ExpiresAt,
		},
		watchPath: fmt.Sprintf("/api/v1/projects/%d/federation/events:watch?wait=", project.ID),
		watchBody: fmt.Sprintf(`{"after_id":%d,"projects":[]}`, caughtUp.NextAfterID),
	}
}

func waitRecv[T any](t *testing.T, ch <-chan T, label string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", label)
		var zero T
		return zero
	}
}

func (f cancelFixture) fedReq(ctx context.Context, method, target, body string) *http.Request {
	req, _ := http.NewRequestWithContext(ctx, method, target, bytes.NewReader([]byte(body)))
	req.Header.Set("Authorization", "Bearer "+f.token)
	req.Header.Set("Content-Type", "application/json")
	return req
}

func (f cancelFixture) request(ctx context.Context, path string, kind httpd.PrincipalKind, scopeHeader string) *http.Request {
	req := f.fedReq(ctx, http.MethodPost, f.watchPath+"0", f.watchBody)
	if path != "" {
		req = httptest.NewRequestWithContext(ctx, http.MethodGet, path, nil)
	}
	if scopeHeader != "" {
		req.Header.Set("X-Kata-Project-Scope", scopeHeader)
	}
	if kind == httpd.PrincipalDBToken {
		req = req.WithContext(httpd.WithPrincipal(req.Context(), f.scoped))
	} else if kind != "" {
		req = req.WithContext(httpd.WithPrincipal(req.Context(), httpd.Principal{Kind: kind, Subject: "sub-1", Actor: "tester"}))
	}
	return req
}

func assertErrorEnvelope(t *testing.T, rec *httptest.ResponseRecorder, wantStatus int, wantCode string) {
	t.Helper()
	assert.Equal(t, wantStatus, rec.Code, "body: %s", rec.Body.String())
	var env api.ErrorEnvelope
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &env), "body: %s", rec.Body.String())
	assert.Equal(t, wantStatus, env.Status)
	assert.Equal(t, wantCode, env.Error.Code)
}

type cancelScenario struct {
	name        string
	op          string
	path        string
	principal   httpd.PrincipalKind
	scope       string
	err         error
	cause       error
	cancelFirst bool
	cancelOp2   string
	wantStatus  int
	wantCode    string
	wantMessage string
	forbidBody  string
	listener    httpd.ListenerKind
	wantLog     string
	quiet       bool
}

func (f cancelFixture) run(t *testing.T, cases []cancelScenario) {
	t.Helper()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var reqCtx context.Context
			var cancel context.CancelFunc
			if tc.cause == context.DeadlineExceeded {
				reqCtx, cancel = context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
			} else {
				var cancelCause context.CancelCauseFunc
				reqCtx, cancelCause = context.WithCancelCause(t.Context())
				cancel = func() { cancelCause(tc.cause) }
			}
			defer cancel()

			inject := func(ctx context.Context) error {
				if tc.err != nil {
					if tc.cancelFirst {
						cancel()
					}
					return tc.err
				}
				cancel()
				return fmt.Errorf("%s: %w", tc.op, ctx.Err())
			}
			faults := map[string]func(context.Context) error{}
			if tc.cancelOp2 != "" {
				faults[tc.cancelOp2] = func(ctx context.Context) error { cancel(); return ctx.Err() }
			}
			var logs bytes.Buffer
			cfg := httpd.Config{DB: &cancelFaultStore{Storage: f.store, fault: faults}, Logger: slog.New(slog.NewTextHandler(&logs, nil))}
			switch tc.op {
			case "HostAccess":
				cfg.HostAccess = funcHostAccess(func(ctx context.Context, _ httpd.HostAccessRequest) (httpd.HostAccessDecision, error) {
					return httpd.HostAccessDecision{}, inject(ctx)
				})
			case "HostFederationAccess":
				cfg.HostFederationAccess = funcHostFederationAccess(func(ctx context.Context, _ httpd.HostFederationAccessRequest) (httpd.HostFederationAccessDecision, error) {
					return httpd.HostFederationAccessDecision{}, inject(ctx)
				})
			default:
				faults[tc.op] = inject
			}

			srv := testenv.NewServer(cfg)
			t.Cleanup(func() { _ = srv.Close() })
			rec := httptest.NewRecorder()
			handler := srv.Handler()
			if tc.listener != "" {
				var err error
				handler, err = srv.HandlerFor(httpd.ListenerPolicy{Kind: tc.listener})
				require.NoError(t, err)
			}
			req := f.request(reqCtx, tc.path, tc.principal, tc.scope)
			handler.ServeHTTP(rec, req)
			if tc.wantLog != "" {
				assert.Contains(t, logs.String(), tc.wantLog)
				assert.Contains(t, logs.String(), strings.Split(tc.err.Error(), "\n")[0])
				assert.Contains(t, logs.String(), req.Method)
				assert.Contains(t, logs.String(), req.URL.Path)
				assert.Contains(t, logs.String(), "operation=")
			}
			if tc.quiet {
				assert.NotContains(t, logs.String(), "authorization failed")
			}
			if tc.wantCode != "" {
				assertErrorEnvelope(t, rec, tc.wantStatus, tc.wantCode)
			} else {
				assert.GreaterOrEqual(t, rec.Code, tc.wantStatus, "body: %s", rec.Body.String())
			}
			if tc.wantMessage != "" {
				var env api.ErrorEnvelope
				require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &env))
				assert.Equal(t, tc.wantMessage, env.Error.Message)
			}
			if tc.forbidBody != "" {
				assert.NotContains(t, rec.Body.String(), tc.forbidBody)
			}
		})
	}
}

func TestClientCancelMapsTo499AcrossAuthHoldAndHandlers(t *testing.T) {
	f := newCancelFixture(t)
	for _, held := range []struct{ name, method, path, body string }{
		{"held watch canceled by client", http.MethodPost, f.watchPath + "30", f.watchBody},
		{"held poll canceled by client", http.MethodGet, fmt.Sprintf("/api/v1/projects/%d/federation/events?after_id=%d&wait=30", f.project.ID, f.cursor), ""},
	} {
		t.Run(held.name, func(t *testing.T) {
			faultStore := &cancelFaultStore{Storage: f.store, onRead: make(chan struct{}, 1)}
			srv := testenv.NewServer(httpd.Config{DB: faultStore})
			t.Cleanup(func() { _ = srv.Close() })
			reqCtx, cancel := context.WithCancel(t.Context())
			defer cancel()
			rec := httptest.NewRecorder()
			done := make(chan struct{})
			go func() {
				defer close(done)
				srv.Handler().ServeHTTP(rec, f.fedReq(reqCtx, held.method, held.path, held.body))
			}()
			waitRecv(t, faultStore.onRead, "caught-up federation read")
			cancel()
			waitRecv(t, done, "held handler completion")
			assertErrorEnvelope(t, rec, api.StatusClientClosedRequest, api.CodeClientClosed)
		})
	}

	f.run(t, []cancelScenario{
		{name: "watch ReadFederation canceled does not mark ready", op: "ReadFederation", wantStatus: 499, wantCode: api.CodeClientClosed},
		{name: "withProjectAuthorization pre-handler revision canceled", op: "ProjectAccessRevision#1", wantStatus: 499, wantCode: api.CodeClientClosed},
		{name: "withProjectAuthorization admitURLProject canceled", op: "AnonymousProjectAccess", wantStatus: 499, wantCode: api.CodeClientClosed},
		{name: "watch HostFederationAccess canceled", op: "HostFederationAccess", wantStatus: 499, wantCode: api.CodeClientClosed},
		{name: "preauthorizeHostFederationBody canceled", op: "HostAccess", principal: httpd.PrincipalHost, wantStatus: 499, wantCode: api.CodeClientClosed},
		{name: "authorizeHostHTTP canceled", op: "HostAccess", path: "/openapi.yaml", principal: httpd.PrincipalHost, wantStatus: 499, wantCode: api.CodeClientClosed},
		{name: "ordinary handler store read canceled", op: "ListProjects", path: "/api/v1/projects", principal: httpd.PrincipalTrustedProxy, wantStatus: 499, wantCode: api.CodeClientClosed},
	})
}

func TestMiddlewareAndHandlerCancelAndFailClosedInvariant(t *testing.T) {
	f := newCancelFixture(t)
	// withProjectAuthorization replaces a buffered response when shutdown cancels
	// the request. These cases avoid that or test it, so each one checks the code
	// it names.
	cases := []cancelScenario{
		{name: "watch AuthorizeFederationToken canceled", op: "AuthorizeFederationToken", principal: httpd.PrincipalStaticToken},
		{name: "requestProjectScope canceled", op: "ProjectByID", scope: `["id:` + strconv.FormatInt(f.project.ID, 10) + `"]`},
		{name: "withHostAccess canceled", op: "HostAccess", path: "/api/v1/doctor", principal: httpd.PrincipalHost},
		{name: "revalidateRelease cancel withholds 200 body fail-closed", op: "ProjectAccessRevision#2", path: "/api/v1/projects", principal: httpd.PrincipalTrustedProxy, forbidBody: f.project.Name},
		{name: "scoped pre-handler revalidation canceled", op: "APITokenByID#1", path: "/api/v1/projects", principal: httpd.PrincipalDBToken},
		{name: "scoped release cancel withholds 200 body fail-closed", op: "APITokenByID#2", path: "/api/v1/projects", principal: httpd.PrincipalDBToken, forbidBody: f.project.Name},
	}
	for _, end := range []struct {
		name     string
		cause    error
		status   int
		wantCode string
	}{
		{"client", nil, 499, "client_closed"},
		{"shutdown", api.ErrShuttingDown, 503, "shutting_down"},
	} {
		t.Run(end.name, func(t *testing.T) {
			for i := range cases {
				cases[i].cause, cases[i].wantStatus, cases[i].wantCode = end.cause, end.status, end.wantCode
			}
			f.run(t, cases)
		})
	}
}

func TestNonClientCancelFailuresStay5xx(t *testing.T) {
	f := newCancelFixture(t)
	f.run(t, []cancelScenario{
		{name: "server deadline exceeded on watch request", op: "ReadFederation", cause: context.DeadlineExceeded, err: context.DeadlineExceeded, wantStatus: 500},
		{name: "server deadline exceeded in HostFederationAccess", op: "HostFederationAccess", err: context.DeadlineExceeded, wantStatus: 503, wantCode: "access_unavailable"},
		{name: "custom cancel cause in HostFederationAccess", op: "HostFederationAccess", cause: errors.New("embedding host shutdown"), wantStatus: 500},
		{name: "mixed joined error on client cancel", op: "AuthorizeFederationToken", err: errors.Join(errors.New("disk I/O"), context.Canceled), cancelFirst: true, wantStatus: 500},
		{name: "real HostFederationAccess error before disconnect", op: "HostFederationAccess", err: errors.New("policy down"), cancelOp2: "ProjectAccessRevision#2", wantStatus: 500},
		{name: "real DB error before disconnect", op: "ReadFederation", err: errors.New("sqlite busy"), cancelFirst: true, wantStatus: 500},
		{name: "real DB error before shutdown", op: "ReadFederation", err: errors.New("sqlite busy"), cause: api.ErrShuttingDown, cancelFirst: true, wantStatus: 500, wantCode: "internal"},
		{name: "withHostAccess deadline exceeded", op: "HostAccess", path: "/api/v1/projects", principal: httpd.PrincipalHost, err: context.DeadlineExceeded, wantStatus: 503, wantCode: "access_unavailable"},
		{name: "real HostAccess error before disconnect", op: "HostAccess", path: "/api/v1/projects", principal: httpd.PrincipalHost, err: errors.New("host policy down"), cancelOp2: "ProjectAccessRevision#2", wantStatus: 500},
		{name: "scoped real 5xx before release disconnect stays 5xx", op: "IssueScopedMembers", path: "/api/v1/projects", principal: httpd.PrincipalDBToken, err: errors.New("db down"), cancelOp2: "APITokenByID#2", wantStatus: 500},
	})

	t.Run("custom cancel cause on BaseContext stays 500 on held watch", func(t *testing.T) {
		faultStore := &cancelFaultStore{Storage: f.store, onRead: make(chan struct{}, 1)}
		srv := testenv.NewServer(httpd.Config{DB: faultStore})
		t.Cleanup(func() { _ = srv.Close() })

		hostShutdownErr := errors.New("embedding host shutdown")
		baseCtx, cancelBase := context.WithCancelCause(t.Context())
		statusCh := make(chan int, 1)
		ts := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, r)
			statusCh <- rec.Code
			w.WriteHeader(rec.Code)
		}))
		ts.Config.BaseContext = func(net.Listener) context.Context { return baseCtx }
		ts.Start()
		t.Cleanup(func() { cancelBase(hostShutdownErr); ts.Close() })

		clientDone := make(chan struct{})
		go func() {
			defer close(clientDone)
			if resp, err := ts.Client().Do(f.fedReq(t.Context(), http.MethodPost, ts.URL+f.watchPath+"30", f.watchBody)); err == nil { //nolint:gosec // test-owned loopback server
				_ = resp.Body.Close()
			}
		}()

		waitRecv(t, faultStore.onRead, "caught-up watch read")
		cancelBase(hostShutdownErr)
		assert.GreaterOrEqual(t, waitRecv(t, statusCh, "held watch status"), 500)
		waitRecv(t, clientDone, "client request completion")
	})
}

// Ingest admission failures must retain their cause in the configured daemon log.
func TestIngestAuthorizationFailureLogging(t *testing.T) {
	f := newCancelFixture(t)
	for _, listener := range []httpd.ListenerKind{httpd.ListenerSocket, httpd.ListenerFederation} {
		for _, tc := range []struct {
			name   string
			err    error
			cancel bool
			status int
			logged bool
		}{
			{"storage", errors.New("synthetic disk failure"), false, 500, true},
			{"deadline", context.DeadlineExceeded, false, 500, true},
			{"mixed", errors.Join(errors.New("synthetic disk failure"), context.Canceled), true, 500, true},
			{"disconnect", context.Canceled, true, 499, false},
		} {
			t.Run(fmt.Sprintf("%v/%s", listener, tc.name), func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				var logs bytes.Buffer
				faults := map[string]func(context.Context) error{"AnonymousAccessibleProjectUIDs": func(context.Context) error {
					if tc.cancel {
						cancel()
					}
					return tc.err
				}}
				srv := testenv.NewServer(httpd.Config{DB: &cancelFaultStore{Storage: f.store, fault: faults}, HostAccess: funcHostAccess(func(context.Context, httpd.HostAccessRequest) (httpd.HostAccessDecision, error) {
					return httpd.HostAccessDecision{}, nil
				}), Logger: slog.New(slog.NewTextHandler(&logs, nil))})
				t.Cleanup(func() { _ = srv.Close() })
				handler, err := srv.HandlerFor(httpd.ListenerPolicy{Kind: listener})
				require.NoError(t, err)
				path := fmt.Sprintf("/api/v1/projects/%d/federation/events:ingest", f.project.ID)
				req := f.fedReq(ctx, http.MethodPost, path+"?secret=hidden", "{}")
				rec := httptest.NewRecorder()
				handler.ServeHTTP(rec, req)
				code, message := "internal", "internal error"
				if tc.status == api.StatusClientClosedRequest {
					code, message = api.CodeClientClosed, "client closed request"
				}
				assertErrorEnvelope(t, rec, tc.status, code)
				var env api.ErrorEnvelope
				require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &env))
				require.Equal(t, message, env.Error.Message)
				require.NotContains(t, rec.Body.String(), tc.err.Error())
				if tc.logged {
					require.Contains(t, logs.String(), strings.Split(tc.err.Error(), "\n")[0])
					require.Contains(t, logs.String(), path)
				} else {
					require.NotContains(t, logs.String(), "authorization failed")
				}
				require.NotContains(t, logs.String(), "secret=hidden")
			})
		}
	}
}

func TestAuthorizationFailureLoggingFixture(t *testing.T) {
	f := newCancelFixture(t)
	failure := errors.New("synthetic disk failure")
	wrapped := fmt.Errorf("synthetic disk failure: %w", api.NewError(http.StatusForbidden, "forbidden", "private detail", "", nil))
	for _, listener := range []httpd.ListenerKind{httpd.ListenerSocket, httpd.ListenerFederation} {
		t.Run(string(listener), func(t *testing.T) {
			cases := []cancelScenario{
				{name: "cursor", op: "MaxEventID", path: "/api/v1/events/stream", err: failure, listener: listener, wantStatus: 500, wantCode: "internal", wantMessage: "internal error", wantLog: "read event cursor", forbidBody: failure.Error()},
				{name: "revision", op: "ProjectAccessRevision#1", path: "/api/v1/projects", err: failure, listener: listener, wantStatus: 500, wantCode: "internal", wantMessage: "internal error", wantLog: "read project access revision", forbidBody: failure.Error()},
				{name: "anonymous", op: "AnonymousAccessibleProjectUIDs", path: "/api/v1/projects", err: failure, listener: listener, wantStatus: 500, wantCode: "internal", wantMessage: "internal error", wantLog: "admit projects", forbidBody: failure.Error()},
				{name: "url watch", op: "AnonymousProjectAccess", err: failure, listener: listener, wantStatus: 500, wantCode: "internal", wantMessage: "internal error", wantLog: "admit projects", forbidBody: failure.Error()},
				{name: "project lookup", op: "ProjectByID", scope: `["id:` + strconv.FormatInt(f.project.ID, 10) + `"]`, err: wrapped, listener: listener, wantStatus: 500, wantCode: "internal", wantMessage: "internal error", wantLog: "synthetic disk failure", forbidBody: "private detail"},
				{name: "project release", op: "ProjectAccessRevision#2", path: "/api/v1/projects", principal: httpd.PrincipalTrustedProxy, err: failure, listener: listener, wantStatus: 500, wantCode: "internal", wantMessage: "internal error", wantLog: "revalidate project response"},
			}
			if listener == httpd.ListenerSocket {
				cases = append(cases, []cancelScenario{
					{name: "scoped token", op: "APITokenByID#1", path: "/api/v1/projects", principal: httpd.PrincipalDBToken, err: failure, listener: listener, wantStatus: 500, wantCode: "internal", wantLog: "revalidate scoped principal"},
					{name: "scoped token release", op: "APITokenByID#2", path: "/api/v1/projects", principal: httpd.PrincipalDBToken, err: failure, listener: listener, wantStatus: 500, wantCode: "internal", wantMessage: failure.Error(), wantLog: "revalidate scoped response"},
					{name: "live canceled", op: "APITokenByID#1", path: "/api/v1/projects", principal: httpd.PrincipalDBToken, err: context.Canceled, listener: listener, wantStatus: 500, wantCode: "internal", wantLog: "context canceled"},
					{name: "deadline", op: "APITokenByID#1", path: "/api/v1/projects", principal: httpd.PrincipalDBToken, err: context.DeadlineExceeded, listener: listener, wantStatus: 500, wantCode: "internal", wantLog: "context deadline exceeded"},
					{name: "joined", op: "APITokenByID#1", path: "/api/v1/projects", principal: httpd.PrincipalDBToken, err: errors.Join(failure, context.Canceled), cancelFirst: true, listener: listener, wantStatus: 500, wantCode: "internal", wantLog: "synthetic disk failure"},
					{name: "disconnect", op: "APITokenByID#1", path: "/api/v1/projects", principal: httpd.PrincipalDBToken, err: context.Canceled, cancelFirst: true, listener: listener, wantStatus: 499, wantCode: api.CodeClientClosed, quiet: true},
				}...)
			}
			f.run(t, cases)
		})
	}
}

func TestServeShutdownAnswersHeldWatchWithShuttingDown(t *testing.T) {
	f := newCancelFixture(t)
	faultStore := &cancelFaultStore{Storage: f.store, onRead: make(chan struct{}, 1)}
	srv := testenv.NewServer(httpd.Config{DB: faultStore})
	t.Cleanup(func() { _ = srv.Close() })
	listener, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	serveCtx, stop := context.WithCancel(t.Context())
	served := make(chan error, 1)
	go func() { served <- srv.Serve(serveCtx, listener) }()
	t.Cleanup(func() { stop(); _ = listener.Close() })

	type reply struct {
		status int
		body   api.ErrorEnvelope
		err    error
	}
	replies := make(chan reply, 1)
	go func() {
		resp, err := http.DefaultClient.Do(f.fedReq(t.Context(), http.MethodPost, "http://"+listener.Addr().String()+f.watchPath+"30", f.watchBody)) //nolint:gosec // test-owned loopback server
		if err != nil {
			replies <- reply{err: err}
			return
		}
		defer func() { _ = resp.Body.Close() }()
		got := reply{status: resp.StatusCode}
		got.err = json.UnmarshalRead(resp.Body, &got.body)
		replies <- got
	}()

	waitRecv(t, faultStore.onRead, "caught-up watch read")
	stop()
	got := waitRecv(t, replies, "held watch reply")
	require.NoError(t, got.err)
	assert.Equal(t, http.StatusServiceUnavailable, got.status)
	assert.Equal(t, "shutting_down", got.body.Error.Code)
	require.NoError(t, waitRecv(t, served, "server exit"))
}
