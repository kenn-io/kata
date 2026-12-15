package daemon

import (
	"context"
	"encoding/json/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humago"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/db"
)

type localEmbeddingsFixture struct {
	calls       int
	restarts    int
	busy        bool
	configured  bool
	restartable atomic.Bool
	restartErr  error
}

func (f *localEmbeddingsFixture) Status(context.Context) (api.LocalEmbeddingsStatus, error) {
	if f.restartable.Load() {
		return api.LocalEmbeddingsStatus{Provider: "built_in", Endpoint: "http://127.0.0.1:1234/v1", Model: "nomic-embed-text", Dimensions: 768, CanRestart: true, Job: &api.LocalEmbeddingsJob{State: "restart"}}, nil
	}
	if f.configured {
		return api.LocalEmbeddingsStatus{Provider: "other", Endpoint: "https://embeddings.example/v1", Model: "example-model", Dimensions: 768, CanTurnOff: true}, nil
	}
	return api.LocalEmbeddingsStatus{Provider: "none", CanChange: !f.busy, DownloadBytes: 290_000_000, Job: &api.LocalEmbeddingsJob{State: "failed", Error: "setup provider detail"}}, nil
}
func (f *localEmbeddingsFixture) TurnOn(context.Context) error {
	if f.busy {
		return ErrLocalEmbeddingsBusy
	}
	f.calls++
	return nil
}

func (f *localEmbeddingsFixture) TurnOff(context.Context) error {
	if f.busy {
		return ErrLocalEmbeddingsBusy
	}
	if !f.configured {
		return ErrLocalEmbeddingsOff
	}
	f.calls++
	return nil
}

func (f *localEmbeddingsFixture) Restart(context.Context) error { f.restarts++; return f.restartErr }

func TestLocalEmbeddingsIssueTokenRedactsProvider(t *testing.T) {
	store := openAuthTestDB(t)
	project, err := store.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	issue := createScopedAuthIssue(t, store, project.ID, "Example issue", nil)
	expires := time.Now().Add(time.Hour)
	_, _, err = store.CreateAPIToken(t.Context(), db.CreateAPITokenParams{
		PlaintextToken: "scoped-token", Actor: "worker-a", AdminActor: db.BootstrapActor,
		Scope:     &db.APITokenScope{Kind: db.APITokenScopeIssueSubtree, ProjectUID: project.UID, RootIssueUID: issue.UID},
		ExpiresAt: &expires,
	})
	require.NoError(t, err)
	server := NewServer(ServerConfig{DB: store, Auth: config.AuthConfig{Token: "owner-token", RequireTokenIdentity: true}, LocalEmbeddings: &localEmbeddingsFixture{configured: true}})
	t.Cleanup(func() { require.NoError(t, server.Close()) })
	for _, tc := range []struct {
		token   string
		visible bool
	}{{"owner-token", true}, {"scoped-token", false}} {
		t.Run(tc.token, func(t *testing.T) {
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/embeddings/local", nil)
			req.Header.Set("Authorization", "Bearer "+tc.token)
			response := httptest.NewRecorder()
			server.Handler().ServeHTTP(response, req)
			require.Equal(t, http.StatusOK, response.Code, response.Body.String())
			var status api.LocalEmbeddingsStatus
			require.NoError(t, json.Unmarshal(response.Body.Bytes(), &status))
			if tc.visible {
				require.Equal(t, "https://embeddings.example/v1", status.Endpoint)
				require.Equal(t, "example-model", status.Model)
				require.Equal(t, 768, status.Dimensions)
			} else {
				require.Empty(t, status.Endpoint)
				require.Empty(t, status.Model)
				require.Zero(t, status.Dimensions)
			}
		})
	}
}

func TestLocalEmbeddingsReadonlyProviderDetails(t *testing.T) {
	server := NewServer(ServerConfig{DB: openAuthTestDB(t), InsecureReadonly: true, LocalEmbeddings: &localEmbeddingsFixture{configured: true}})
	t.Cleanup(func() { require.NoError(t, server.Close()) })
	for _, tc := range []struct {
		name, remote string
		local        net.Addr
		visible      bool
	}{
		{name: "loopback", local: &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 7777}, remote: "127.0.0.1:54321", visible: true},
		{name: "remote", local: &net.TCPAddr{IP: net.ParseIP("192.0.2.1"), Port: 7777}, remote: "192.0.2.2:54321"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/embeddings/local", nil)
			req.RemoteAddr = tc.remote
			req = req.WithContext(context.WithValue(req.Context(), http.LocalAddrContextKey, tc.local))
			rec := httptest.NewRecorder()
			server.Handler().ServeHTTP(rec, req)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			var status api.LocalEmbeddingsStatus
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &status))
			if tc.visible {
				require.Equal(t, "https://embeddings.example/v1", status.Endpoint)
				require.Equal(t, "example-model", status.Model)
				require.Equal(t, 768, status.Dimensions)
			} else {
				require.Empty(t, status.Endpoint)
				require.Empty(t, status.Model)
				require.Zero(t, status.Dimensions)
			}
		})
	}
}

func TestLocalEmbeddingsAdministration(t *testing.T) {
	for _, tc := range []struct {
		name     string
		kind     PrincipalKind
		readonly bool
		sessions bool
		allowed  bool
	}{
		{"owner local", PrincipalWebLocal, false, false, true}, {"bootstrap", PrincipalBootstrap, false, false, true}, {"static token", PrincipalStaticToken, false, false, true}, {"member", PrincipalDBToken, false, false, false}, {"readonly", PrincipalWebLocal, true, false, false}, {"read-only sessions", PrincipalWebLocal, false, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := &localEmbeddingsFixture{}
			mux := http.NewServeMux()
			cfg := ServerConfig{LocalEmbeddings: fixture, InsecureReadonly: tc.readonly, ReconcilerHealth: func() ReconcilerHealth {
				return ReconcilerHealth{Configured: true, Backlog: 2, LastError: "private detail", FailureCause: "Preparation failed."}
			}}
			if tc.sessions {
				manager := newDeterministicSessionManager(t, "http://127.0.0.1:27123", "readonly")
				manager.writable = false
				cfg.WebSessions = manager
			}
			registerLocalEmbeddingsHandlers(humago.New(mux, huma.DefaultConfig("test", "1")), cfg)
			for _, method := range []string{http.MethodGet, http.MethodPost} {
				req := httptest.NewRequestWithContext(WithPrincipal(t.Context(), Principal{Kind: tc.kind}), method, "/api/v1/embeddings/local", nil)
				response := httptest.NewRecorder()
				mux.ServeHTTP(response, req)
				if method == http.MethodPost && !tc.allowed {
					require.Equal(t, 403, response.Code)
					require.Zero(t, fixture.calls)
					continue
				}
				want := 200
				if method == http.MethodPost {
					want = 202
				}
				require.Equal(t, want, response.Code, response.Body.String())
				var got api.LocalEmbeddingsStatus
				require.NoError(t, json.Unmarshal(response.Body.Bytes(), &got))
				require.Equal(t, tc.allowed, got.CanChange)
				require.NotNil(t, got.Indexing)
				if tc.allowed {
					require.Equal(t, int64(2), got.Indexing.Total)
					require.Equal(t, "setup provider detail", got.Job.Error)
				} else {
					require.Zero(t, got.Indexing.Total)
					require.Empty(t, got.Indexing.Cause)
					require.NotContains(t, got.Job.Error, "setup provider detail")
				}
				if method == http.MethodPost {
					require.Equal(t, 1, fixture.calls)
				}
			}
			fixture.restartable.Store(true)
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, httptest.NewRequestWithContext(WithPrincipal(t.Context(), Principal{Kind: tc.kind}), http.MethodGet, "/api/v1/embeddings/local", nil))
			require.Equal(t, http.StatusOK, rec.Code)
			var restartStatus api.LocalEmbeddingsStatus
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &restartStatus))
			require.Equal(t, tc.allowed, restartStatus.CanRestart)
			require.Equal(t, tc.allowed, restartStatus.Endpoint != "", "endpoint")
			require.Equal(t, tc.allowed, restartStatus.Model != "", "model")
			require.Equal(t, tc.allowed, restartStatus.Dimensions != 0, "dimensions")
			response := httptest.NewRecorder()
			mux.ServeHTTP(response, httptest.NewRequestWithContext(WithPrincipal(t.Context(), Principal{Kind: tc.kind}), http.MethodPost, "/api/v1/embeddings/local/restart", nil))
			if tc.allowed {
				require.Equal(t, http.StatusAccepted, response.Code)
				require.Equal(t, 1, fixture.restarts)
			} else {
				require.Equal(t, http.StatusForbidden, response.Code)
				require.Zero(t, fixture.restarts)
			}
		})
	}
	t.Run("unavailable", func(t *testing.T) {
		mux := http.NewServeMux()
		registerLocalEmbeddingsHandlers(humago.New(mux, huma.DefaultConfig("test", "1")), ServerConfig{})
		for _, method := range []string{"GET", "POST"} {
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), method, "/api/v1/embeddings/local", nil))
			require.Equal(t, 404, rec.Code)
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequestWithContext(WithPrincipal(t.Context(), Principal{Kind: PrincipalWebLocal}), http.MethodPost, "/api/v1/embeddings/local/restart", nil))
		require.Equal(t, http.StatusNotFound, rec.Code)
	})
	t.Run("busy", func(t *testing.T) {
		mux := http.NewServeMux()
		registerLocalEmbeddingsHandlers(humago.New(mux, huma.DefaultConfig("test", "1")), ServerConfig{LocalEmbeddings: &localEmbeddingsFixture{busy: true, restartErr: ErrLocalEmbeddingsBusy}})
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequestWithContext(WithPrincipal(t.Context(), Principal{Kind: PrincipalWebLocal}), "POST", "/api/v1/embeddings/local", nil))
		require.Equal(t, 409, rec.Code)
		rec = httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequestWithContext(WithPrincipal(t.Context(), Principal{Kind: PrincipalWebLocal}), http.MethodPost, "/api/v1/embeddings/local/restart", nil))
		require.Equal(t, http.StatusConflict, rec.Code)
	})
}

func TestLocalEmbeddingsInitialIndexingProgress(t *testing.T) {
	health := ReconcilerHealth{Configured: true}
	mux := http.NewServeMux()
	registerLocalEmbeddingsHandlers(humago.New(mux, huma.DefaultConfig("test", "1")), ServerConfig{LocalEmbeddings: &localEmbeddingsFixture{}, ReconcilerHealth: func() ReconcilerHealth { return health }})
	for _, tc := range []struct {
		name             string
		health           ReconcilerHealth
		done, total      int64
		failed, complete bool
	}{
		{name: "coverage not read", health: ReconcilerHealth{Configured: true}},
		{name: "backfill", health: ReconcilerHealth{Configured: true, Embedded: 40, Skipped: 3, Backlog: 172}, done: 43, total: 215},
		{name: "shared issues deferred", health: ReconcilerHealth{Configured: true, LastSuccessAt: new(time.Time), Embedded: 1, Backlog: 1}, done: 1, total: 2},
		{name: "failed first pass", health: ReconcilerHealth{Configured: true, LastError: "provider reflected example issue text", FailureCause: "Preparation failed.", Backlog: 3}, total: 3, failed: true},
		{name: "refresh failed after success", health: ReconcilerHealth{Configured: true, LastSuccessAt: new(time.Time), LastError: "provider reflected example issue text", FailureCause: "Preparation failed.", Embedded: 1}, done: 1, total: 1, failed: true},
		{name: "recovered", health: ReconcilerHealth{Configured: true, LastSuccessAt: new(time.Time)}, complete: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			health = tc.health
			response := httptest.NewRecorder()
			mux.ServeHTTP(response, httptest.NewRequestWithContext(WithPrincipal(t.Context(), Principal{Kind: PrincipalWebLocal}), "GET", "/api/v1/embeddings/local", nil))
			require.Equal(t, 200, response.Code)
			var status api.LocalEmbeddingsStatus
			require.NoError(t, json.Unmarshal(response.Body.Bytes(), &status))
			require.NotContains(t, response.Body.String(), "provider reflected")
			if tc.complete {
				require.Nil(t, status.Indexing)
				return
			}
			require.NotNil(t, status.Indexing)
			require.Equal(t, tc.failed, status.Indexing.Failed)
			require.Equal(t, tc.health.FailureCause, status.Indexing.Cause)
			require.Equal(t, tc.done, status.Indexing.Done)
			require.Equal(t, tc.total, status.Indexing.Total)
		})
	}
}

func TestLocalEmbeddingsTurnOffAdministration(t *testing.T) {
	for _, tc := range []struct {
		name             string
		kind             PrincipalKind
		configured, busy bool
		want             int
	}{
		{"administrator", PrincipalWebLocal, true, false, http.StatusAccepted},
		{"member", PrincipalDBToken, true, false, http.StatusForbidden},
		{"off", PrincipalWebLocal, false, false, http.StatusConflict},
		{"busy", PrincipalWebLocal, true, true, http.StatusConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := &localEmbeddingsFixture{configured: tc.configured, busy: tc.busy}
			mux := http.NewServeMux()
			registerLocalEmbeddingsHandlers(humago.New(mux, huma.DefaultConfig("test", "1")), ServerConfig{LocalEmbeddings: fixture})
			response := httptest.NewRecorder()
			if tc.name == "administrator" || tc.name == "member" {
				status := httptest.NewRecorder()
				mux.ServeHTTP(status, httptest.NewRequestWithContext(WithPrincipal(t.Context(), Principal{Kind: tc.kind}), http.MethodGet, "/api/v1/embeddings/local", nil))
				var snapshot api.LocalEmbeddingsStatus
				require.NoError(t, json.Unmarshal(status.Body.Bytes(), &snapshot))
				require.True(t, snapshot.CanTurnOff)
			}
			mux.ServeHTTP(response, httptest.NewRequestWithContext(WithPrincipal(t.Context(), Principal{Kind: tc.kind}), http.MethodDelete, "/api/v1/embeddings/local", nil))
			require.Equal(t, tc.want, response.Code, response.Body.String())
		})
	}
}

type hubSuppliedEmbeddings struct{ localEmbeddingsFixture }

func (hubSuppliedEmbeddings) Status(context.Context) (api.LocalEmbeddingsStatus, error) {
	return api.LocalEmbeddingsStatus{Provider: "none", CanTurnOff: true}, nil
}

// A member reading a direct spoke whose hub supplies search by meaning must
// still see it as on; only the administrator-only actions are withheld.
func TestLocalEmbeddingsMemberStillSeesSearchByMeaningOn(t *testing.T) {
	mux := http.NewServeMux()
	registerLocalEmbeddingsHandlers(humago.New(mux, huma.DefaultConfig("test", "1")), ServerConfig{LocalEmbeddings: &hubSuppliedEmbeddings{}})
	response := httptest.NewRecorder()
	mux.ServeHTTP(response, httptest.NewRequestWithContext(WithPrincipal(t.Context(), Principal{Kind: PrincipalDBToken}), http.MethodGet, "/api/v1/embeddings/local", nil))
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	var snapshot api.LocalEmbeddingsStatus
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &snapshot))
	require.True(t, snapshot.CanTurnOff, "state the viewer needs to see search by meaning as on")
	require.False(t, snapshot.CanChange)
	require.False(t, snapshot.CanRestart)
}
