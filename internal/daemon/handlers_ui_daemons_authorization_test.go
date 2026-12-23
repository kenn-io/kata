package daemon

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/httpurl"
)

type observedDoneContext struct {
	context.Context
	observed chan struct{}
}

func (c observedDoneContext) Done() <-chan struct{} {
	select {
	case c.observed <- struct{}{}:
	default:
	}
	return c.Context.Done()
}

func TestWebDaemonHealthRetriesCanceledSharedProbe(t *testing.T) {
	started := make(chan struct{})
	var requests atomic.Int64
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) == 1 {
			close(started)
			<-r.Context().Done()
			return
		}
		_, _ = fmt.Fprintf(w, `{"web_ui_contract_version":%q}`, api.UISnapshotContractVersion)
	}))
	t.Cleanup(hub.Close)
	gateway := &webDaemonGateway{health: make(map[string]webDaemonHealthEntry), inflight: make(map[string]*webDaemonInflightProbe)}
	target := resolvedWebDaemon{id: "hub", baseURL: hub.URL, allowInsecure: true}
	owner, cancel := context.WithCancel(t.Context())
	defer cancel()
	ownerDone := make(chan string, 1)
	go func() { ownerDone <- gateway.daemonHealth(owner, target, true) }()
	<-started
	joined := make(chan struct{}, 1)
	waiterDone := make(chan string, 1)
	go func() {
		waiterDone <- gateway.daemonHealth(observedDoneContext{Context: t.Context(), observed: joined}, target, false)
	}()
	<-joined
	cancel()
	<-ownerDone
	assert.Equal(t, "connected", <-waiterDone)
	assert.EqualValues(t, 2, requests.Load())
}

func TestWebDaemonGatewayAppliesWebLocalProjectPolicyBeforeForwarding(t *testing.T) {
	var calls int
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/instance" {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"web_ui_contract_version": api.UISnapshotContractVersion,
				"web_ui_capabilities": api.UICapabilities{
					Writable: true, Updates: "poll", ActorPolicy: "request",
				},
			})
			return
		}
		calls++
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(upstream.Close)

	handler, manager := newAuthorizedWebDaemonGateway(t, false, true, config.CatalogDaemonConfig{
		Name: "example-remote", URL: upstream.URL, AllowInsecure: true,
	})
	issued, err := manager.IssueSession(Principal{Kind: PrincipalWebLocal}, "/kata")
	require.NoError(t, err)

	for _, test := range []struct {
		name string
		body string
		want int
	}{
		{name: "name only", body: `{"name":"example-project","actor":"user-a"}`, want: http.StatusNoContent},
		{name: "uppercase path", body: `{"START_PATH":" ","actor":"user-a"}`, want: http.StatusForbidden},
		{name: "alias", body: `{"name":"example-project","alias":{"kind":"local"},"actor":"user-a"}`, want: http.StatusForbidden},
		{name: "reassign", body: `{"name":"example-project","reassign":true,"actor":"user-a"}`, want: http.StatusForbidden},
		{name: "replace", body: `{"name":"example-project","replace":true,"actor":"user-a"}`, want: http.StatusForbidden},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := httptest.NewRequestWithContext(t.Context(), http.MethodPost,
				"http://127.0.0.1:27123/api/v1/ui/proxy/api/v1/projects", bytes.NewBufferString(test.body))
			request.Host = "127.0.0.1:27123"
			request.RemoteAddr = "127.0.0.1:40123"
			request.Header.Set("Content-Type", "application/json")
			request.Header.Set(webDaemonHeaderName, "example-remote")
			request.Header.Set(webSessionHeader, issued.Session)
			request.Header.Set(webCSRFHeader, issued.CSRF)
			request.Header.Set("Origin", "http://127.0.0.1:27123")
			request.AddCookie(manager.Cookie(issued.Cookie))
			response := httptest.NewRecorder()

			handler.ServeHTTP(response, request)

			assert.Equal(t, test.want, response.Code, response.Body.String())
		})
	}
	linkResponse := authorizedGatewayRequest(t, handler, manager, issued, http.MethodPost,
		"/api/v1/projects/7/issues/abc4/attachments/links",
		strings.NewReader(`{"node_id":42,"actor":"user-a"}`), "")
	assert.Equal(t, http.StatusNoContent, linkResponse.Code, linkResponse.Body.String())
	assert.Equal(t, 2, calls)
}

func TestWebDaemonRestrictedRosterFallsBackToLocalMux(t *testing.T) {
	localMux := http.NewServeMux()
	localMux.HandleFunc("GET /api/v1/ui/snapshot", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "local snapshot")
	})
	gateway := &webDaemonGateway{
		catalog:  []config.CatalogDaemonConfig{{Name: "local", URL: "https://daemon.example"}},
		localMux: localMux,
	}
	ctx := db.WithAuthorizedProjects(
		WithPrincipal(t.Context(), Principal{Kind: PrincipalWebLocal}),
		[]string{"example-project-uid"},
	)
	request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://127.0.0.1/api/v1/ui/daemons", nil).WithContext(ctx)
	roster := httptest.NewRecorder()
	gateway.list(roster, request)
	require.Equal(t, http.StatusOK, roster.Code)
	var listed webDaemonRosterResponse
	require.NoError(t, json.Unmarshal(roster.Body.Bytes(), &listed))
	require.Len(t, listed.Daemons, 1,
		"a project-scoped browser must retain access to its authorized local daemon when all configured targets are remote")
	assert.Equal(t, "local-local", listed.Daemons[0].ID,
		"the local fallback id must not collide with a configured remote daemon")
	assert.True(t, listed.Daemons[0].Local)
	assert.True(t, listed.Daemons[0].Default)

	proxyRequest := httptest.NewRequestWithContext(t.Context(), http.MethodGet,
		"http://127.0.0.1/api/v1/ui/snapshot", nil).WithContext(ctx)
	proxyRequest.Header.Set(webDaemonHeaderName, listed.Daemons[0].ID)
	proxyResponse := httptest.NewRecorder()
	gateway.ServeHTTP(proxyResponse, proxyRequest)
	assert.Equal(t, http.StatusOK, proxyResponse.Code, proxyResponse.Body.String())
	assert.Equal(t, "local snapshot", proxyResponse.Body.String())
}

func TestWebDaemonDefaultsToCurrentHomeWithRemoteCatalog(t *testing.T) {
	gateway := &webDaemonGateway{catalog: []config.CatalogDaemonConfig{{Name: "team", URL: "https://team.example"}}}
	ctx := WithPrincipal(t.Context(), Principal{Kind: PrincipalWebLocal})
	selected, err := gateway.selectDaemon(ctx, "")
	require.NoError(t, err)
	assert.True(t, selected.local)
	selected, err = gateway.selectDaemon(ctx, "team")
	require.NoError(t, err)
	assert.Equal(t, "team", selected.id)
}

func TestWebDaemonGatewayKeepsAutomaticLocalFallbackAfterRecovery(t *testing.T) {
	var ready atomic.Bool
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if !ready.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = fmt.Fprintf(w, `{"web_ui_contract_version":%q}`, api.UISnapshotContractVersion)
	}))
	t.Cleanup(hub.Close)
	gateway := &webDaemonGateway{catalog: []config.CatalogDaemonConfig{{Name: "hub", URL: hub.URL, AllowInsecure: true}}, syncHubs: map[string]bool{"hub": true}, health: make(map[string]webDaemonHealthEntry), inflight: make(map[string]*webDaemonInflightProbe)}
	ctx := WithPrincipal(t.Context(), Principal{Kind: PrincipalWebLocal})
	down := httptest.NewRecorder()
	gateway.list(down, httptest.NewRequestWithContext(ctx, http.MethodGet, "http://127.0.0.1/api/v1/ui/daemons", nil))
	require.Contains(t, down.Body.String(), `"id":"local"`)
	ready.Store(true)
	roster := httptest.NewRecorder()
	gateway.list(roster, httptest.NewRequestWithContext(ctx, http.MethodGet, "http://127.0.0.1/api/v1/ui/daemons", nil))
	var listed webDaemonRosterResponse
	require.NoError(t, json.Unmarshal(roster.Body.Bytes(), &listed))
	require.Len(t, listed.Daemons, 2)
	assert.Equal(t, "local", listed.Daemons[1].ID)
}

func TestWebDaemonRosterListsRecoveredHubAndKeepsLocalFallback(t *testing.T) {
	var ready atomic.Bool
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if !ready.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"web_ui_contract_version":%q}`, api.UISnapshotContractVersion)
	}))
	t.Cleanup(hub.Close)
	localMux := http.NewServeMux()
	localMux.HandleFunc("GET /api/v1/ui/snapshot", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "local snapshot")
	})
	gateway := &webDaemonGateway{
		active: "socket",
		catalog: []config.CatalogDaemonConfig{
			{Name: "socket", URL: "unix:///tmp/kata.sock"},
			{Name: "hub", URL: hub.URL, AllowInsecure: true},
		},
		syncHubs: map[string]bool{"hub": true},
		localMux: localMux,
		health:   make(map[string]webDaemonHealthEntry),
		inflight: make(map[string]*webDaemonInflightProbe),
		proxies:  make(map[string]http.Handler),
	}
	ctx := WithPrincipal(t.Context(), Principal{Kind: PrincipalWebLocal})
	roster := func() []webDaemonResponse {
		request := httptest.NewRequestWithContext(ctx, http.MethodGet, "http://127.0.0.1/api/v1/ui/daemons", nil)
		response := httptest.NewRecorder()
		gateway.list(response, request)
		require.Equal(t, http.StatusOK, response.Code)
		var listed webDaemonRosterResponse
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &listed))
		return listed.Daemons
	}
	readLocal := func() {
		request := httptest.NewRequestWithContext(ctx, http.MethodGet, "http://127.0.0.1/api/v1/ui/snapshot", nil)
		request.Header.Set(webDaemonHeaderName, "local")
		response := httptest.NewRecorder()
		gateway.ServeHTTP(response, request)
		assert.Equal(t, "local snapshot", response.Body.String())
	}

	down := roster()
	require.Len(t, down, 1)
	assert.Equal(t, "local", down[0].ID)
	assert.True(t, down[0].Default)

	ready.Store(true)
	recovered := roster()
	require.Len(t, recovered, 2)
	assert.Equal(t, "hub", recovered[0].ID)
	assert.Equal(t, "connected", recovered[0].Health)
	assert.True(t, recovered[0].Default)
	assert.Equal(t, "local", recovered[1].ID)
	assert.False(t, recovered[1].Default)
	readLocal()
}

func TestWebDaemonGatewayIntersectsSnapshotAuthorityAndPreservesConditionalReads(t *testing.T) {
	var snapshotReads int
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		snapshotReads++
		if r.Header.Get("If-None-Match") == `"remote-snapshot"` {
			w.Header().Set("ETag", `"remote-snapshot"`)
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("ETag", `"remote-snapshot"`)
		_ = json.NewEncoder(w).Encode(api.UISnapshotResponseBody{
			ContractVersion: api.UISnapshotContractVersion,
			Cursor:          7,
			Capabilities: api.UICapabilities{
				Writable: true, Updates: "sse", ActorPolicy: "request", TokenAuditRead: true, AccessAdmin: true,
			},
		})
	}))
	t.Cleanup(upstream.Close)

	handler, manager := newAuthorizedWebDaemonGateway(t, false, true, config.CatalogDaemonConfig{
		Name: "example-remote", URL: upstream.URL, Token: "target-token", AllowInsecure: true,
	})
	issued, err := manager.IssueSession(Principal{Kind: PrincipalBootstrap}, "/kata")
	require.NoError(t, err)

	first := authorizedGatewayRequest(t, handler, manager, issued, http.MethodGet,
		"/api/v1/ui/snapshot", nil, "")
	require.Equal(t, http.StatusOK, first.Code, first.Body.String())
	var snapshot api.UISnapshotResponseBody
	require.NoError(t, json.Unmarshal(first.Body.Bytes(), &snapshot))
	assert.False(t, snapshot.Capabilities.Writable)
	assert.Equal(t, "poll", snapshot.Capabilities.Updates)
	assert.False(t, snapshot.Capabilities.TokenAuditRead)
	assert.False(t, snapshot.Capabilities.AccessAdmin)
	gatewayETag := first.Header().Get("ETag")
	require.NotEmpty(t, gatewayETag)
	assert.NotEqual(t, `"remote-snapshot"`, gatewayETag)

	second := authorizedGatewayRequest(t, handler, manager, issued, http.MethodGet,
		"/api/v1/ui/snapshot", nil, gatewayETag)
	assert.Equal(t, http.StatusNotModified, second.Code, second.Body.String())
	assert.Equal(t, gatewayETag, second.Header().Get("ETag"))
	assert.Equal(t, 2, snapshotReads)
}

func TestWebDaemonSnapshotTimingDoesNotForwardUntrustedFields(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Server-Timing", `store;dur=12, private-sentinel;desc="issue data"`)
		w.Header().Set("X-Kata-Snapshot-Trace", "private-sentinel")
		w.Header().Set("ETag", `"synthetic-snapshot"`)
		if r.Header.Get("If-None-Match") == `"synthetic-snapshot"` {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		_ = json.NewEncoder(w).Encode(api.UISnapshotResponseBody{
			ContractVersion: api.UISnapshotContractVersion,
		})
	}))
	t.Cleanup(upstream.Close)
	var logs bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logs, nil))
	handler, manager := newAuthorizedWebDaemonGateway(t, false, true, config.CatalogDaemonConfig{
		Name: "example-remote", URL: upstream.URL, Token: "target-token", AllowInsecure: true,
	}, logger)
	issued, err := manager.IssueSession(Principal{Kind: PrincipalBootstrap}, "/kata")
	require.NoError(t, err)
	response := authorizedGatewayRequest(t, handler, manager, issued, http.MethodGet,
		"/api/v1/ui/snapshot", nil, "")
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	timing := response.Header().Get("Server-Timing")
	require.Contains(t, timing, "upstream;dur=")
	require.Contains(t, timing, "target_store;dur=12")
	require.Contains(t, timing, "body;dur=")
	require.Contains(t, timing, "rewrite;dur=")
	require.NotContains(t, timing, "private-sentinel")
	require.NotContains(t, logs.String(), "private-sentinel")
	require.Regexp(t, `^[0-9a-f]{32}$`, response.Header().Get("X-Kata-Snapshot-Trace"))
	unchanged := authorizedGatewayRequest(t, handler, manager, issued, http.MethodGet,
		"/api/v1/ui/snapshot", nil, response.Header().Get("ETag"))
	require.Equal(t, http.StatusNotModified, unchanged.Code)
	require.Contains(t, unchanged.Header().Get("Server-Timing"), "upstream;dur=")
	require.NotContains(t, unchanged.Header().Get("Server-Timing"), "private-sentinel")
}

func TestWebDaemonSnapshotCompletionLogsActualHop(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(api.UISnapshotResponseBody{ContractVersion: api.UISnapshotContractVersion})
	}))
	t.Cleanup(upstream.Close)
	for _, tc := range []struct {
		name   string
		target config.CatalogDaemonConfig
		hop    string
	}{
		{"local", config.CatalogDaemonConfig{Name: "example-remote", Local: true}, "direct"},
		{"remote", config.CatalogDaemonConfig{Name: "example-remote", URL: upstream.URL, Token: "target-token", AllowInsecure: true}, "proxy"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			logger := slog.New(slog.NewJSONHandler(&logs, nil))
			handler, manager := newAuthorizedWebDaemonGateway(t, false, true, tc.target, logger)
			issued, err := manager.IssueSession(Principal{Kind: PrincipalBootstrap}, "/kata")
			require.NoError(t, err)
			response := authorizedGatewayRequest(t, handler, manager, issued, http.MethodGet, "/api/v1/ui/snapshot", nil, "")
			require.Equal(t, http.StatusOK, response.Code, response.Body.String())
			require.Contains(t, logs.String(), `"hop":"`+tc.hop+`"`)
			if tc.name == "local" {
				require.Contains(t, logs.String(), `"encode_measured":true`)
			}
		})
	}
}

func TestWebDaemonSnapshotCompletionLogsCorrelateConcurrentHops(t *testing.T) {
	var targetLogs, gatewayLogs bytes.Buffer
	targetLogger := slog.New(slog.NewJSONHandler(&targetLogs, nil))
	upstream := httptest.NewServer(withSnapshotTiming(ServerConfig{Logger: targetLogger}, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(api.UISnapshotResponseBody{ContractVersion: api.UISnapshotContractVersion})
	})))
	t.Cleanup(upstream.Close)
	logger := slog.New(slog.NewJSONHandler(&gatewayLogs, nil))
	handler, manager := newAuthorizedWebDaemonGateway(t, false, true, config.CatalogDaemonConfig{
		Name: "example-remote", URL: upstream.URL, Token: "target-token", AllowInsecure: true,
	}, logger)
	issued, err := manager.IssueSession(Principal{Kind: PrincipalBootstrap}, "/kata")
	require.NoError(t, err)
	responses := make([]*httptest.ResponseRecorder, 2)
	var group sync.WaitGroup
	for i := range responses {
		group.Go(func() {
			responses[i] = authorizedGatewayRequest(t, handler, manager, issued, http.MethodGet, "/api/v1/ui/snapshot", nil, "")
		})
	}
	group.Wait()
	ids := make(map[string]bool)
	for _, response := range responses {
		require.Equal(t, http.StatusOK, response.Code)
		id := response.Header().Get("X-Kata-Snapshot-Trace")
		require.Regexp(t, `^[0-9a-f]{32}$`, id)
		require.False(t, ids[id])
		ids[id] = true
	}
	parse := func(raw string) []map[string]any {
		decoder := json.NewDecoder(strings.NewReader(raw))
		var entries []map[string]any
		for decoder.More() {
			var entry map[string]any
			require.NoError(t, decoder.Decode(&entry))
			entries = append(entries, entry)
		}
		return entries
	}
	targets := parse(targetLogs.String())
	gateways := parse(gatewayLogs.String())
	require.Len(t, targets, 2)
	require.Len(t, gateways, 2)
	targetIDs := make(map[string]bool)
	for _, entry := range targets {
		id, ok := entry["trace_id"].(string)
		require.True(t, ok)
		targetIDs[id] = true
	}
	for _, entry := range gateways {
		id, ok := entry["trace_id"].(string)
		require.True(t, ok)
		require.True(t, ids[id])
		upstreamID, ok := entry["upstream_trace_id"].(string)
		require.True(t, ok)
		require.True(t, targetIDs[upstreamID])
		delete(targetIDs, upstreamID)
		require.Contains(t, entry, "bytes")
	}
	require.Empty(t, targetIDs)
}

func TestWebDaemonGatewayPreservesIdentitySourceAttribution(t *testing.T) {
	var mutationCalls int
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isMutation(r.Method) {
			mutationCalls++
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(api.UISnapshotResponseBody{
			ContractVersion: api.UISnapshotContractVersion,
			Cursor:          7,
			Capabilities: api.UICapabilities{
				Writable: true, Updates: "sse", ActorPolicy: "request",
			},
		})
	}))
	t.Cleanup(upstream.Close)

	handler, manager := newAuthorizedWebDaemonGateway(t, false, true, config.CatalogDaemonConfig{
		Name: "example-remote", URL: upstream.URL, Token: "target-token", AllowInsecure: true,
	})
	issued, err := manager.IssueSession(Principal{Kind: PrincipalTrustedProxy, Actor: "user-a"}, "/kata")
	require.NoError(t, err)

	snapshotResponse := authorizedGatewayRequest(t, handler, manager, issued, http.MethodGet,
		"/api/v1/ui/snapshot", nil, "")
	require.Equal(t, http.StatusOK, snapshotResponse.Code, snapshotResponse.Body.String())
	var snapshot api.UISnapshotResponseBody
	require.NoError(t, json.Unmarshal(snapshotResponse.Body.Bytes(), &snapshot))
	assert.False(t, snapshot.Capabilities.Writable)
	assert.Equal(t, "identity", snapshot.Capabilities.ActorPolicy)

	mutationResponse := authorizedGatewayRequest(t, handler, manager, issued, http.MethodDelete,
		"/api/v1/projects/7/recurrences/01J00000000000000000000001", nil, "")
	assert.Equal(t, http.StatusForbidden, mutationResponse.Code, mutationResponse.Body.String())
	assert.Equal(t, 0, mutationCalls)
}

// A request-actor browser may write through a hub token bound to an account.
// The hub records those writes as the token's account, as it does for the CLI,
// so the gateway reports that identity policy and the page omits its own actor.
func TestWebDaemonGatewayLetsRequestActorSourceWriteThroughAccountBoundTarget(t *testing.T) {
	for _, test := range []struct {
		name            string
		target          api.UICapabilities
		wantWritable    bool
		wantActorPolicy string
	}{
		{
			name:         "account bound target",
			target:       api.UICapabilities{Writable: true, Updates: "sse", ActorPolicy: "identity", Account: "member-one"},
			wantWritable: true, wantActorPolicy: "identity",
		},
		{
			name:         "request actor target",
			target:       api.UICapabilities{Writable: true, Updates: "sse", ActorPolicy: "request"},
			wantWritable: true, wantActorPolicy: "request",
		},
		{
			name:            "read only account bound target",
			target:          api.UICapabilities{Writable: false, Updates: "sse", ActorPolicy: "identity"},
			wantActorPolicy: "identity",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(api.UISnapshotResponseBody{
					ContractVersion: api.UISnapshotContractVersion,
					Cursor:          7,
					Capabilities:    test.target,
				})
			}))
			t.Cleanup(upstream.Close)

			handler, manager := newAuthorizedWebDaemonGateway(t, false, true, config.CatalogDaemonConfig{
				Name: "example-remote", URL: upstream.URL, Token: "target-token", AllowInsecure: true,
			})
			issued, err := manager.IssueSession(Principal{Kind: PrincipalWebLocal}, "/kata")
			require.NoError(t, err)

			response := authorizedGatewayRequest(t, handler, manager, issued, http.MethodGet,
				"/api/v1/ui/snapshot", nil, "")
			require.Equal(t, http.StatusOK, response.Code, response.Body.String())
			var snapshot api.UISnapshotResponseBody
			require.NoError(t, json.Unmarshal(response.Body.Bytes(), &snapshot))
			assert.Equal(t, test.wantWritable, snapshot.Capabilities.Writable)
			assert.Equal(t, test.wantActorPolicy, snapshot.Capabilities.ActorPolicy)
			assert.Equal(t, test.target.Account, snapshot.Capabilities.Account)
		})
	}
}

// A write through an account-bound hub token lands as that account even when
// the browser sends another actor, so the gateway grants no actor forgery.
func TestWebDaemonGatewayAccountBoundTargetAttributesWritesToTokenAccount(t *testing.T) {
	targetStore := openAuthTestDB(t)
	project, err := targetStore.CreateProject(t.Context(), "example-workspace")
	require.NoError(t, err)
	_, _, err = targetStore.CreateAPIToken(t.Context(), db.CreateAPITokenParams{
		PlaintextToken: "member-token", Actor: "member-one", AdminActor: db.BootstrapActor,
	})
	require.NoError(t, err)
	targetDaemon := NewServer(ServerConfig{
		DB: targetStore, StartedAt: time.Now().UTC(),
		Auth: config.AuthConfig{Token: "bootstrap-token", RequireTokenIdentity: true},
	})
	t.Cleanup(func() { _ = targetDaemon.Close() })
	target := httptest.NewServer(targetDaemon.Handler())
	t.Cleanup(target.Close)

	handler, manager := newAuthorizedWebDaemonGateway(t, false, true, config.CatalogDaemonConfig{
		Name: "example-remote", URL: target.URL, Token: "member-token", AllowInsecure: true,
	})
	issued, err := manager.IssueSession(Principal{Kind: PrincipalWebLocal}, "/kata")
	require.NoError(t, err)

	response := authorizedGatewayRequest(t, handler, manager, issued, http.MethodPost,
		fmt.Sprintf("/api/v1/projects/%d/issues", project.ID),
		bytes.NewBufferString(`{"title":"written from the switcher","actor":"forged"}`), "")

	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	var created struct {
		Issue struct {
			ID     int64  `json:"id"`
			Author string `json:"author"`
		} `json:"issue"`
	}
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &created))
	got, err := targetStore.IssueByID(t.Context(), created.Issue.ID)
	require.NoError(t, err)
	assert.Equal(t, "member-one", got.Author)
}

// The lower gateway layer also preserves identity policy when a trusted host
// supplies an otherwise admitted source; a target never upgrades it to writes.
func TestDelegatedWebDaemonPolicyPreservesIdentitySourceAttribution(t *testing.T) {
	gateway := &webDaemonGateway{}
	source := gateway.sourcePolicy(WithPrincipal(t.Context(), Principal{Kind: PrincipalTrustedProxy, Actor: "user-a"}))
	require.True(t, source.writable)
	delegated := delegatedWebDaemonSourcePolicy(source)
	assert.Equal(t, "identity", delegated.actorPolicy)
	assert.False(t, delegated.writable)
}

func TestWebDaemonGatewayChecksTargetAuthorityBeforeMutation(t *testing.T) {
	for _, test := range []struct {
		name         string
		contract     string
		capabilities api.UICapabilities
		want         int
		wantMutation int
	}{
		{
			name: "previous contract", contract: "2",
			capabilities: api.UICapabilities{Writable: true, Updates: "poll", ActorPolicy: "request"},
			want:         http.StatusBadGateway,
		},
		{
			name: "read only target",
			capabilities: api.UICapabilities{
				Writable: false, Updates: "poll", ActorPolicy: "request",
			},
			want: http.StatusForbidden,
		},
		{
			name: "account bound target",
			capabilities: api.UICapabilities{
				Writable: true, Updates: "poll", ActorPolicy: "identity",
			},
			want: http.StatusNoContent, wantMutation: 1,
		},
		{
			name: "compatible request actor target",
			capabilities: api.UICapabilities{
				Writable: true, Updates: "poll", ActorPolicy: "request",
			},
			want: http.StatusNoContent, wantMutation: 1,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			var capabilityReads, mutationCalls int
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/v1/instance" {
					assert.Equal(t, "Bearer target-token", r.Header.Get("Authorization"))
					capabilityReads++
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(map[string]any{
						"web_ui_contract_version": cmp.Or(test.contract, api.UISnapshotContractVersion),
						"web_ui_capabilities":     test.capabilities,
					})
					return
				}
				mutationCalls++
				w.WriteHeader(http.StatusNoContent)
			}))
			t.Cleanup(upstream.Close)

			handler, manager := newAuthorizedWebDaemonGateway(t, false, true, config.CatalogDaemonConfig{
				Name: "example-remote", URL: upstream.URL, Token: "target-token", AllowInsecure: true,
			})
			issued, err := manager.IssueSession(Principal{Kind: PrincipalWebLocal}, "/kata")
			require.NoError(t, err)

			response := authorizedGatewayRequest(t, handler, manager, issued, http.MethodDelete,
				"/api/v1/projects/7/recurrences/01J00000000000000000000001", nil, "")

			assert.Equal(t, test.want, response.Code, response.Body.String())
			assert.Equal(t, 1, capabilityReads)
			assert.Equal(t, test.wantMutation, mutationCalls)
		})
	}
}

func TestWebDaemonGatewayCannotProxyTUIBypassToLoopbackTarget(t *testing.T) {
	targetStore := openAuthTestDB(t)
	project, err := targetStore.CreateProject(t.Context(), "example-workspace")
	require.NoError(t, err)
	issue, _, err := targetStore.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: project.ID,
		Title:     "close me",
		Author:    "setup",
	})
	require.NoError(t, err)
	targetDaemon := NewServer(ServerConfig{
		DB: targetStore, StartedAt: time.Now().UTC(),
		Auth: config.AuthConfig{Token: "target-token"},
	})
	t.Cleanup(func() { _ = targetDaemon.Close() })
	target := httptest.NewServer(targetDaemon.Handler())
	t.Cleanup(target.Close)

	handler, manager := newAuthorizedWebDaemonGateway(t, false, true, config.CatalogDaemonConfig{
		Name: "example-remote", URL: target.URL, Token: "target-token", AllowInsecure: true,
	})
	issued, err := manager.IssueSession(Principal{Kind: PrincipalWebLocal}, "/kata")
	require.NoError(t, err)
	body := bytes.NewBufferString(`{"actor":"forged","source":"tui","reason":"done"}`)
	request := httptest.NewRequestWithContext(t.Context(), http.MethodPost,
		fmt.Sprintf("http://127.0.0.1:27123/api/v1/ui/proxy/api/v1/projects/%d/issues/%s/actions/close",
			project.ID, issue.ShortID), body)
	request.Host = "127.0.0.1:27123"
	request.RemoteAddr = "127.0.0.1:40123"
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set(webDaemonHeaderName, "example-remote")
	request.Header.Set(webSessionHeader, issued.Session)
	request.Header.Set(webCSRFHeader, issued.CSRF)
	request.Header.Set("Origin", "http://127.0.0.1:27123")
	request.AddCookie(manager.Cookie(issued.Cookie))
	response := httptest.NewRecorder()

	handler.ServeHTTP(response, request)

	assert.Equal(t, http.StatusForbidden, response.Code, response.Body.String())
	assert.Contains(t, response.Body.String(), "web_daemon_operation_forbidden")
	got, err := targetStore.IssueByID(t.Context(), issue.ID)
	require.NoError(t, err)
	assert.Equal(t, "open", got.Status)
}

func TestWebDaemonGatewayForwardsNonBypassCloseBodiesUnchanged(t *testing.T) {
	var forwardedBodies []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/instance" {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"web_ui_contract_version": api.UISnapshotContractVersion,
				"web_ui_capabilities": api.UICapabilities{
					Writable: true, Updates: "poll", ActorPolicy: "request",
				},
			})
			return
		}
		body, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		forwardedBodies = append(forwardedBodies, string(body))
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(upstream.Close)

	handler, manager := newAuthorizedWebDaemonGateway(t, false, true, config.CatalogDaemonConfig{
		Name: "example-remote", URL: upstream.URL, Token: "target-token", AllowInsecure: true,
	})
	issued, err := manager.IssueSession(Principal{Kind: PrincipalWebLocal}, "/kata")
	require.NoError(t, err)
	bodies := []string{
		`{"actor":"agent","reason":"done","message":"A substantive close message that remains intact."}`,
		`{"actor":"agent","source":"tui","reason":"wontfix","message":"A valid non-bypass TUI close remains intact."}`,
	}
	for _, body := range bodies {
		response := authorizedGatewayRequest(t, handler, manager, issued, http.MethodPost,
			"/api/v1/projects/7/issues/abcd/actions/close", strings.NewReader(body), "")
		assert.Equal(t, http.StatusNoContent, response.Code, response.Body.String())
	}
	assert.Equal(t, bodies, forwardedBodies)
}

func TestWebDaemonGatewayForwardsLabelSwapAndRefusesNeighbouringRoutes(t *testing.T) {
	var forwarded []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/instance" {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"web_ui_contract_version": api.UISnapshotContractVersion,
				"web_ui_capabilities": api.UICapabilities{
					Writable: true, Updates: "poll", ActorPolicy: "request",
				},
			})
			return
		}
		forwarded = append(forwarded, r.Method+" "+r.URL.Path)
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(upstream.Close)

	handler, manager := newAuthorizedWebDaemonGateway(t, false, true, config.CatalogDaemonConfig{
		Name: "example-remote", URL: upstream.URL, Token: "target-token", AllowInsecure: true,
	})
	issued, err := manager.IssueSession(Principal{Kind: PrincipalWebLocal}, "/kata")
	require.NoError(t, err)
	body := `{"actor":"agent","add":["ready-for-human"],"remove":["ready-for-agent"]}`

	allowed := authorizedGatewayRequest(t, handler, manager, issued, http.MethodPatch,
		"/api/v1/projects/7/issues/abcd/labels", strings.NewReader(body), "")
	assert.Equal(t, http.StatusNoContent, allowed.Code, allowed.Body.String())
	assert.Equal(t, []string{"PATCH /api/v1/projects/7/issues/abcd/labels"}, forwarded)

	refused := authorizedGatewayRequest(t, handler, manager, issued, http.MethodPatch,
		"/api/v1/projects/7/issues/abcd/labels/bug", strings.NewReader(body), "")
	assert.Equal(t, http.StatusForbidden, refused.Code, refused.Body.String())
	assert.Len(t, forwarded, 1, "a neighbouring route must not reach the target")
}

func TestWebDaemonGatewayRejectsOversizedCloseBeforeContactingTarget(t *testing.T) {
	var targetCalls int
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		targetCalls++
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(upstream.Close)

	handler, manager := newAuthorizedWebDaemonGateway(t, false, true, config.CatalogDaemonConfig{
		Name: "example-remote", URL: upstream.URL, Token: "target-token", AllowInsecure: true,
	})
	issued, err := manager.IssueSession(Principal{Kind: PrincipalWebLocal}, "/kata")
	require.NoError(t, err)
	body := `{"message":"` + strings.Repeat("x", (1<<20)+1) + `"}`
	response := authorizedGatewayRequest(t, handler, manager, issued, http.MethodPost,
		"/api/v1/projects/7/issues/abcd/actions/close", strings.NewReader(body), "")

	assert.Equal(t, http.StatusRequestEntityTooLarge, response.Code, response.Body.String())
	assert.Contains(t, response.Body.String(), "close_request_too_large")
	assert.Equal(t, 0, targetCalls)
}

func TestWebDaemonGatewayBoundsTargetAuthorityCheck(t *testing.T) {
	previousTimeout := webDaemonProbeTimeout
	webDaemonProbeTimeout = 100 * time.Millisecond
	t.Cleanup(func() { webDaemonProbeTimeout = previousTimeout })
	var mutationCalls int
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/instance" {
			select {
			case <-r.Context().Done():
			case <-time.After(time.Second):
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"web_ui_contract_version": api.UISnapshotContractVersion,
				"web_ui_capabilities": api.UICapabilities{
					Writable: true, Updates: "poll", ActorPolicy: "request",
				},
			})
			return
		}
		mutationCalls++
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(upstream.Close)

	handler, manager := newAuthorizedWebDaemonGateway(t, false, true, config.CatalogDaemonConfig{
		Name: "example-remote", URL: upstream.URL, Token: "target-token", AllowInsecure: true,
	})
	issued, err := manager.IssueSession(Principal{Kind: PrincipalWebLocal}, "/kata")
	require.NoError(t, err)

	response := authorizedGatewayRequest(t, handler, manager, issued, http.MethodDelete,
		"/api/v1/projects/7/recurrences/01J00000000000000000000001", nil, "")

	assert.Equal(t, http.StatusBadGateway, response.Code, response.Body.String())
	assert.Contains(t, response.Body.String(), "daemon_authority_unavailable")
	assert.Equal(t, 0, mutationCalls)
}

func TestWebDaemonGatewayRejectsMutationsForNonWritableSourcePrincipals(t *testing.T) {
	var calls int
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(upstream.Close)

	gateway := &webDaemonGateway{
		catalog: []config.CatalogDaemonConfig{{
			Name: "example-remote", URL: upstream.URL, Token: "target-token", AllowInsecure: true,
		}},
		health: make(map[string]webDaemonHealthEntry), inflight: make(map[string]*webDaemonInflightProbe),
		proxies: make(map[string]http.Handler),
	}
	for _, principal := range []Principal{
		{Kind: PrincipalBootstrap},
		{Kind: PrincipalTrustedProxyAbsent},
	} {
		t.Run(string(principal.Kind), func(t *testing.T) {
			lookup := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/projects/resolve",
				bytes.NewBufferString(`{"name":"example-project"}`))
			lookup.Header.Set(webDaemonHeaderName, "example-remote")
			lookup.Header.Set("Content-Type", "application/json")
			lookup = lookup.WithContext(WithPrincipal(lookup.Context(), principal))
			lookupResponse := httptest.NewRecorder()

			gateway.ServeHTTP(lookupResponse, lookup)

			assert.Equal(t, http.StatusNoContent, lookupResponse.Code, lookupResponse.Body.String())

			request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/projects/7/metadata",
				bytes.NewBufferString(`{}`))
			request.Header.Set(webDaemonHeaderName, "example-remote")
			request.Header.Set("Content-Type", "application/json")
			request = request.WithContext(WithPrincipal(request.Context(), principal))
			response := httptest.NewRecorder()

			gateway.ServeHTTP(response, request)

			assert.Equal(t, http.StatusForbidden, response.Code, response.Body.String())
		})
	}
	assert.Equal(t, 2, calls)
}

func TestWebDaemonGatewayRejectsNestedProxyRoutesWithoutContactingTarget(t *testing.T) {
	var calls int
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(upstream.Close)

	gateway := &webDaemonGateway{
		catalog: []config.CatalogDaemonConfig{{
			Name: "example-remote", URL: upstream.URL, Token: "target-token", AllowInsecure: true,
		}},
		health: make(map[string]webDaemonHealthEntry), inflight: make(map[string]*webDaemonInflightProbe),
		proxies: make(map[string]http.Handler),
	}
	mux := http.NewServeMux()
	mux.Handle(webDaemonProxyPrefix+"/", http.StripPrefix(webDaemonProxyPrefix, gateway))
	request := httptest.NewRequestWithContext(t.Context(), http.MethodGet,
		webDaemonProxyPrefix+webDaemonProxyPrefix+pathEventsStreamPath, nil)
	request.Header.Set(webDaemonHeaderName, "example-remote")
	response := httptest.NewRecorder()

	mux.ServeHTTP(response, request)

	assert.Equal(t, http.StatusForbidden, response.Code, response.Body.String())
	assert.Equal(t, 0, calls)
}

func TestResolveWebDaemonRequiresCanonicalRootOrigin(t *testing.T) {
	t.Run("canonicalizes origin", func(t *testing.T) {
		resolved, err := resolveWebDaemon(config.CatalogDaemonConfig{
			Name: "example-remote", URL: "https://DAEMON.EXAMPLE:443/",
		})
		require.NoError(t, err)
		assert.Equal(t, "https://daemon.example", resolved.baseURL)
	})

	t.Run("rejects path prefix", func(t *testing.T) {
		resolved, err := resolveWebDaemon(config.CatalogDaemonConfig{
			Name: "example-remote", URL: "https://daemon.example/gateway",
		})
		require.NoError(t, err)
		assert.Empty(t, resolved.baseURL)
	})
}

func TestWebDaemonBearerTransportRequiresExplicitPlaintextTrust(t *testing.T) {
	resolved, err := resolveWebDaemon(config.CatalogDaemonConfig{
		Name: "example-remote", URL: "http://100.64.0.5:7777", Token: "target-token",
	})

	require.NoError(t, err)
	_, err = webDaemonBearerTransport(resolved, false)
	require.Error(t, err)

	_, err = webDaemonBearerTransport(resolved, true)
	require.NoError(t, err)

	resolved, err = resolveWebDaemon(config.CatalogDaemonConfig{
		Name: "example-remote", URL: "http://daemon.example", Token: "target-token",
		AllowInsecure: true,
	})
	require.NoError(t, err)
	_, err = webDaemonBearerTransport(resolved, false)
	require.NoError(t, err)
}

func TestWebDaemonBearerTransportValidatesEmptyTokenTarget(t *testing.T) {
	tests := []struct {
		name              string
		daemon            resolvedWebDaemon
		trustPrivate      bool
		wantErr           bool
		wantBaseTransport bool
	}{
		{
			name:    "strict unsafe target rejected",
			daemon:  resolvedWebDaemon{baseURL: "http://daemon.example"},
			wantErr: true,
		},
		{
			name:              "loopback target accepted",
			daemon:            resolvedWebDaemon{baseURL: "http://127.0.0.1:7777"},
			wantBaseTransport: true,
		},
		{
			name: "plaintext private target accepted with trust",
			daemon: resolvedWebDaemon{
				baseURL: "http://192.168.10.5:7777",
			},
			trustPrivate:      true,
			wantBaseTransport: true,
		},
		{
			name: "plaintext hostname accepted with allow insecure",
			daemon: resolvedWebDaemon{
				baseURL: "http://daemon.example", allowInsecure: true,
			},
			wantBaseTransport: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			transport, err := webDaemonBearerTransport(tt.daemon, tt.trustPrivate)
			if tt.wantErr {
				require.Error(t, err)
				assert.Nil(t, transport)
				return
			}
			require.NoError(t, err)
			if tt.wantBaseTransport {
				assert.Same(t, httpurl.TransportFor(tt.daemon.baseURL), transport,
					"an empty token must preserve the base transport")
			}
		})
	}
}

func TestWebDaemonGatewayRejectsNullSnapshotEnvelope(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, "null")
	}))
	t.Cleanup(upstream.Close)

	handler, manager := newAuthorizedWebDaemonGateway(t, false, true, config.CatalogDaemonConfig{
		Name: "example-remote", URL: upstream.URL, AllowInsecure: true,
	})
	issued, err := manager.IssueSession(Principal{Kind: PrincipalWebLocal}, "/kata")
	require.NoError(t, err)

	response := authorizedGatewayRequest(t, handler, manager, issued, http.MethodGet,
		"/api/v1/ui/snapshot", nil, "")

	assert.Equal(t, http.StatusBadGateway, response.Code, response.Body.String())
}

func TestWebDaemonGatewayRejectsIncompatibleUIContracts(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w,
			`{"contract_version":"legacy","capabilities":{"writable":true,"updates":"sse","actor_policy":"request"}}`)
	}))
	t.Cleanup(upstream.Close)

	handler, manager := newAuthorizedWebDaemonGateway(t, false, true, config.CatalogDaemonConfig{
		Name: "example-remote", URL: upstream.URL, AllowInsecure: true,
	})
	issued, err := manager.IssueSession(Principal{Kind: PrincipalWebLocal}, "/kata")
	require.NoError(t, err)

	for _, path := range []string{"/api/v1/ui/snapshot", "/api/v1/ui/references"} {
		response := authorizedGatewayRequest(t, handler, manager, issued, http.MethodGet, path, nil, "")

		assert.Equal(t, http.StatusBadGateway, response.Code, response.Body.String())
		assert.JSONEq(t, `{"error":{"code":"daemon_upgrade_required"}}`, response.Body.String())
	}
}

func TestWebDaemonGatewayRejectsRemoteStreamsAndCredentialedReadonlyTargets(t *testing.T) {
	var calls int
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"capabilities":{"writable":true,"updates":"sse","actor_policy":"request"}}`)
	}))
	t.Cleanup(upstream.Close)

	handler, manager := newAuthorizedWebDaemonGateway(t, false, true, config.CatalogDaemonConfig{
		Name: "example-remote", URL: upstream.URL, Token: "target-token", AllowInsecure: true,
	})
	issued, err := manager.IssueSession(Principal{Kind: PrincipalWebLocal}, "/kata")
	require.NoError(t, err)
	stream := authorizedGatewayRequest(t, handler, manager, issued, http.MethodGet,
		pathEventsStreamPath, nil, "")
	assert.Equal(t, http.StatusForbidden, stream.Code)

	readonlyHandler, _ := newAuthorizedWebDaemonGateway(t, true, false, config.CatalogDaemonConfig{
		Name: "example-remote", URL: upstream.URL, Token: "target-token", AllowInsecure: true,
	})
	request := httptest.NewRequestWithContext(t.Context(), http.MethodGet,
		"http://127.0.0.1:27123/api/v1/ui/proxy/api/v1/ui/snapshot", nil)
	request.Host = "127.0.0.1:27123"
	request.RemoteAddr = "127.0.0.1:40123"
	request.Header.Set(webDaemonHeaderName, "example-remote")
	response := httptest.NewRecorder()
	readonlyHandler.ServeHTTP(response, request)
	assert.Equal(t, http.StatusForbidden, response.Code, response.Body.String())
	assert.Equal(t, 0, calls)

	localHandler, _ := newAuthorizedWebDaemonGateway(t, true, false, config.CatalogDaemonConfig{
		Name: "example-local", Local: true,
	})
	request = httptest.NewRequestWithContext(t.Context(), http.MethodGet,
		"http://127.0.0.1:27123/api/v1/ui/proxy/api/v1/events/stream", nil)
	request.Host = "127.0.0.1:27123"
	request.RemoteAddr = "127.0.0.1:40123"
	request.Header.Set(webDaemonHeaderName, "example-local")
	response = httptest.NewRecorder()
	localHandler.ServeHTTP(response, request)
	assert.Equal(t, http.StatusForbidden, response.Code, response.Body.String())
}

func TestSharedTCPBearerUISnapshotAcceptsCanonicalPublicAuthority(t *testing.T) {
	store := openAuthTestDB(t)
	manager, err := NewWebSessionManager(WebSessionManagerConfig{
		Origin: "https://daemon.example", InstanceID: "instance_a", Writable: true,
		Auth: config.AuthConfig{Token: "configured-token"}, DB: store,
	})
	require.NoError(t, err)
	server := NewServer(ServerConfig{
		DB: store, StartedAt: time.Now().UTC(), WebSessions: manager,
		Auth: config.AuthConfig{Token: "configured-token"},
	})
	t.Cleanup(func() { _ = server.Close() })
	handler, err := server.HandlerFor(ListenerPolicy{
		Kind: ListenerSharedTCP, Origin: "https://daemon.example", BackendAuthority: "127.0.0.1:7777",
		RequireBrowserSession: true,
	})
	require.NoError(t, err)

	for _, test := range []struct {
		name  string
		token string
		want  int
	}{
		{name: "valid", token: "configured-token", want: http.StatusOK},
		{name: "invalid", token: "wrong-token", want: http.StatusForbidden},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "https://daemon.example/api/v1/ui/snapshot?view=all-open", nil)
			request.Host = "daemon.example"
			request.RemoteAddr = "127.0.0.1:40123"
			request.Header.Set("Authorization", "Bearer "+test.token)
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			assert.Equal(t, test.want, response.Code, response.Body.String())
		})
	}
}

func TestWebDaemonLogValueSanitizesControlCharacters(t *testing.T) {
	assert.Equal(t, `remote\ninjected`, webDaemonLogValue("remote\ninjected"))
	assert.Equal(t, "remoteinjected", webDaemonLogValue("remote\x1b[2Jinjected"))
}

func newAuthorizedWebDaemonGateway(
	t *testing.T, insecureReadonly, writable bool, target config.CatalogDaemonConfig, loggers ...*slog.Logger,
) (http.Handler, *WebSessionManager) {
	t.Helper()
	store := openAuthTestDB(t)
	manager, err := NewWebSessionManager(WebSessionManagerConfig{
		Origin: "http://127.0.0.1:27123", InstanceID: "instance_a", Writable: writable,
		Updates: "sse", DB: store,
	})
	require.NoError(t, err)
	var logger *slog.Logger
	if len(loggers) > 0 {
		logger = loggers[0]
	}
	server := NewServer(ServerConfig{
		DB: store, StartedAt: time.Now().UTC(), WebSessions: manager,
		InsecureReadonly: insecureReadonly, WebDaemons: []config.CatalogDaemonConfig{target}, Logger: logger,
	})
	t.Cleanup(func() { _ = server.Close() })
	handler, err := server.HandlerFor(ListenerPolicy{
		Kind: ListenerBrowser, Origin: "http://127.0.0.1:27123",
		RequireBrowserSession: true, AllowLocalSession: true,
	})
	require.NoError(t, err)
	return handler, manager
}

func authorizedGatewayRequest(
	t *testing.T,
	handler http.Handler,
	manager *WebSessionManager,
	issued IssuedWebSession,
	method, innerPath string,
	body io.Reader,
	ifNoneMatch string,
) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequestWithContext(t.Context(), method,
		"http://127.0.0.1:27123/api/v1/ui/proxy"+innerPath, body)
	request.Host = "127.0.0.1:27123"
	request.RemoteAddr = "127.0.0.1:40123"
	request.Header.Set(webDaemonHeaderName, "example-remote")
	request.Header.Set(webSessionHeader, issued.Session)
	request.Header.Set(webCSRFHeader, issued.CSRF)
	request.Header.Set("Origin", "http://127.0.0.1:27123")
	request.Header.Set("If-None-Match", ifNoneMatch)
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	request.AddCookie(manager.Cookie(issued.Cookie))
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	return response
}

// A browser whose session is backed by an ordinary database token selects the
// local daemon through the switcher, so its event stream arrives on the
// gateway path. The stream must flush live frames there exactly as it does on
// the direct path; a buffered read-withholding response cannot carry SSE.
func TestWebDaemonGatewayStreamsEventsForTokenSessionOnLocalTarget(t *testing.T) {
	store := openAuthTestDB(t)
	//nolint:gosec // This is a deterministic fixture credential, never an operational secret.
	token, _, err := store.CreateAPIToken(t.Context(), db.CreateAPITokenParams{PlaintextToken: "member-test-token", Actor: "member", AdminActor: "admin"})
	require.NoError(t, err)
	manager, err := NewWebSessionManager(WebSessionManagerConfig{
		Origin: "http://127.0.0.1:27123", InstanceID: "instance_a", Writable: true, Updates: "sse", DB: store,
	})
	require.NoError(t, err)
	server := NewServer(ServerConfig{
		DB: store, StartedAt: time.Now().UTC(), WebSessions: manager,
		WebDaemons: []config.CatalogDaemonConfig{{Name: "example-local", Local: true}},
	})
	t.Cleanup(func() { _ = server.Close() })
	handler, err := server.HandlerFor(ListenerPolicy{
		Kind: ListenerBrowser, Origin: "http://127.0.0.1:27123", RequireBrowserSession: true, AllowLocalSession: true,
	})
	require.NoError(t, err)
	listener := httptest.NewServer(handler)
	t.Cleanup(listener.Close)
	issued, err := manager.IssueSession(Principal{Kind: PrincipalDBToken, Actor: "member", TokenID: token.ID}, "/kata")
	require.NoError(t, err)

	for _, path := range []string{pathEventsStreamPath, webDaemonProxyPrefix + pathEventsStreamPath} {
		t.Run(path, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			request, err := http.NewRequestWithContext(ctx, http.MethodGet, listener.URL+path, nil)
			require.NoError(t, err)
			request.Host = "127.0.0.1:27123"
			request.Header.Set("Accept", "text/event-stream")
			request.Header.Set(webDaemonHeaderName, "example-local")
			request.Header.Set(webSessionHeader, issued.Session)
			request.Header.Set(webCSRFHeader, issued.CSRF)
			request.Header.Set("Origin", "http://127.0.0.1:27123")
			request.AddCookie(manager.Cookie(issued.Cookie))
			response, err := listener.Client().Do(request)
			require.NoError(t, err)
			defer func() { _ = response.Body.Close() }()
			require.Equal(t, http.StatusOK, response.StatusCode)
			require.Equal(t, "text/event-stream", response.Header.Get("Content-Type"))
			handshake := make([]byte, 16)
			n, err := response.Body.Read(handshake)
			require.NoError(t, err)
			require.Contains(t, string(handshake[:n]), ": connected", "the stream flushes its handshake before any event")
		})
	}
}

func TestWebDaemonGatewayRestrictsEmbeddingsByViewer(t *testing.T) {
	for _, administrator := range []bool{false, true} {
		t.Run(fmt.Sprintf("viewer administrator=%t", administrator), func(t *testing.T) {
			fixture := &localEmbeddingsFixture{configured: true}
			targetDaemon := NewServer(ServerConfig{
				DB: openAuthTestDB(t), StartedAt: time.Now().UTC(),
				Auth:            config.AuthConfig{Token: "target-token"},
				LocalEmbeddings: fixture,
				ReconcilerHealth: func() ReconcilerHealth {
					return ReconcilerHealth{Configured: true, Embedded: 40, Backlog: 172, ETASeconds: new(int64(30))}
				},
			})
			t.Cleanup(func() { _ = targetDaemon.Close() })
			target := httptest.NewServer(targetDaemon.Handler())
			t.Cleanup(target.Close)
			handler, manager := newAuthorizedWebDaemonGateway(t, false, true, config.CatalogDaemonConfig{
				Name: "example-remote", URL: target.URL, Token: "target-token", AllowInsecure: true,
			})
			principal := Principal{Kind: PrincipalBootstrap}
			if !administrator {
				token, _, err := manager.db.CreateAPIToken(t.Context(), db.CreateAPITokenParams{
					PlaintextToken: "member-token", Actor: "member", AdminActor: db.BootstrapActor,
				})
				require.NoError(t, err)
				principal = Principal{Kind: PrincipalDBToken, Actor: "member", TokenID: token.ID}
			}
			issued, err := manager.IssueSession(principal, "/kata")
			require.NoError(t, err)
			response := authorizedGatewayRequest(t, handler, manager, issued, http.MethodGet, "/api/v1/embeddings/local", nil, "")
			require.Equal(t, http.StatusOK, response.Code, response.Body.String())
			var got api.LocalEmbeddingsStatus
			require.NoError(t, json.Unmarshal(response.Body.Bytes(), &got))
			assert.False(t, got.CanChange)
			assert.True(t, got.CanTurnOff, "state, not permission: the remote search by meaning is on")
			fixture.restartable.Store(true)
			response = authorizedGatewayRequest(t, handler, manager, issued, http.MethodGet, "/api/v1/embeddings/local", nil, "")
			require.Equal(t, http.StatusOK, response.Code, response.Body.String())
			var restartStatus api.LocalEmbeddingsStatus
			require.NoError(t, json.Unmarshal(response.Body.Bytes(), &restartStatus))
			assert.False(t, restartStatus.CanRestart)
			assert.Empty(t, restartStatus.Endpoint)
			assert.Empty(t, restartStatus.Model)
			assert.Zero(t, restartStatus.Dimensions)
			require.NotNil(t, got.Indexing)
			assert.Empty(t, got.Endpoint)
			assert.Empty(t, got.Model)
			assert.Zero(t, got.Dimensions)
			if administrator {
				assert.Equal(t, int64(212), got.Indexing.Total)
				require.NotNil(t, got.Indexing.ETASeconds)
				assert.Equal(t, int64(30), *got.Indexing.ETASeconds)
			} else {
				assert.Zero(t, got.Indexing.Total)
				assert.Nil(t, got.Indexing.ETASeconds)
			}
		})
	}
}
