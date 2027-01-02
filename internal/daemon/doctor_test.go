package daemon_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/agentsview"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/diagnostics"
	"go.kenn.io/kata/internal/testenv"
)

func TestDoctorEndpointRequiresOperatorAuthorityBeforeCollection(t *testing.T) {
	for _, tc := range []struct {
		name, token, bearer string
		readonly, private   bool
		principal           httpd.PrincipalKind
		want                int
	}{
		{name: "owner local", want: 200},
		{name: "static bearer", token: "tok", bearer: "tok", want: 200},
		{name: "missing bearer", token: "tok", want: 401},
		{name: "anonymous readonly", readonly: true, want: 403},
		{name: "tokenless private", private: true, want: 403},
		{name: "identity principal", principal: httpd.PrincipalDBToken, want: 403},
		{name: "browser local", principal: httpd.PrincipalWebLocal, want: 403},
		{name: "trusted proxy", principal: httpd.PrincipalTrustedProxy, want: 403},
		{name: "bootstrap", principal: httpd.PrincipalBootstrap, want: 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := daemontest.OpenTestDB(t)
			sink := &daemontest.DoctorSink{}
			ts := daemontest.StartTestServer(t, httpd.Config{DB: d.Db, StartedAt: d.Now, Hooks: sink, Auth: config.AuthConfig{Token: tc.token, AllowUnauthenticatedPrivateNetworkWrites: tc.private}, InsecureReadonly: tc.readonly})
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/doctor", nil)
			if tc.bearer != "" {
				req.Header.Set("Authorization", "Bearer "+tc.bearer)
			}
			if tc.principal != "" {
				req = req.WithContext(httpd.WithPrincipal(req.Context(), httpd.Principal{Kind: tc.principal}))
			}
			rr := httptest.NewRecorder()
			ts.Config.Handler.ServeHTTP(rr, req)
			require.Equal(t, tc.want, rr.Code, rr.Body.String())
			if tc.want == 200 {
				var body struct {
					Hooks diagnostics.Hooks `json:"hooks"`
				}
				require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &body))
				require.True(t, body.Hooks.Available)
				require.EqualValues(t, 1, sink.Reads.Load())
			} else {
				require.Zero(t, sink.Reads.Load(), "denied callers must not collect operator diagnostics")
			}
		})
	}
}

func TestAnonymousReadonlyBrowserCannotReadDoctorDiagnostics(t *testing.T) {
	for _, tc := range []struct {
		name             string
		kind             httpd.ListenerKind
		backendAuthority string
	}{
		{name: "dedicated browser listener", kind: httpd.ListenerBrowser},
		{name: "browser-marked shared listener", kind: httpd.ListenerSharedTCP, backendAuthority: "127.0.0.1:27123"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := daemontest.OpenTestDB(t)
			sink := &daemontest.DoctorSink{}
			origin := "http://127.0.0.1:27123"
			manager, err := httpd.NewWebSessionManager(httpd.WebSessionManagerConfig{
				Origin: origin, InstanceID: "exampleinstance", Writable: false,
			})
			require.NoError(t, err)
			server := testenv.NewServer(httpd.Config{
				DB: d.Db, StartedAt: d.Now, Hooks: sink, WebSessions: manager, InsecureReadonly: true,
			})
			t.Cleanup(func() { _ = server.Close() })
			handler, err := server.HandlerFor(httpd.ListenerPolicy{
				Kind: tc.kind, Origin: origin, BackendAuthority: tc.backendAuthority,
				RequireBrowserSession: true, AllowLocalSession: true,
			})
			require.NoError(t, err)

			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, origin+"/api/v1/doctor", nil)
			req.Host = "127.0.0.1:27123"
			req.RemoteAddr = "127.0.0.1:54321"
			req.Header.Set("Origin", origin)
			req.Header.Set("Sec-Fetch-Site", "same-origin")
			req = req.WithContext(context.WithValue(req.Context(), http.LocalAddrContextKey,
				&net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 27123}))
			rr := httptest.NewRecorder()
			handler.ServeHTTP(rr, req)

			require.Equal(t, http.StatusUnauthorized, rr.Code, rr.Body.String())
			require.Zero(t, sink.Reads.Load(), "anonymous browser requests must not collect operator diagnostics")
		})
	}
}

func TestDoctorBrowserListenerAllowsConfiguredOperatorBearer(t *testing.T) {
	d := daemontest.OpenTestDB(t)
	sink := &daemontest.DoctorSink{}
	origin := "http://127.0.0.1:27123"
	manager, err := httpd.NewWebSessionManager(httpd.WebSessionManagerConfig{
		Origin: origin, InstanceID: "exampleinstance", Writable: false,
	})
	require.NoError(t, err)
	server := testenv.NewServer(httpd.Config{
		DB: d.Db, StartedAt: d.Now, Hooks: sink, WebSessions: manager,
		Auth: config.AuthConfig{Token: "operator-token"}, InsecureReadonly: true,
	})
	t.Cleanup(func() { _ = server.Close() })
	handler, err := server.HandlerFor(httpd.ListenerPolicy{
		Kind: httpd.ListenerBrowser, Origin: origin,
		RequireBrowserSession: true, AllowLocalSession: true,
	})
	require.NoError(t, err)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, origin+"/api/v1/doctor", nil)
	req.Host = "127.0.0.1:27123"
	req.Header.Set("Authorization", "Bearer operator-token")
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)

	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	require.EqualValues(t, 1, sink.Reads.Load())
}

func TestDoctorAllowsOwnerLocalRequestWithTokenlessPrivateWritesEnabled(t *testing.T) {
	d := daemontest.OpenTestDB(t)
	sink := &daemontest.DoctorSink{}
	ts := daemontest.StartTestServer(t, httpd.Config{
		DB: d.Db, StartedAt: d.Now, Hooks: sink,
		Auth: config.AuthConfig{AllowUnauthenticatedPrivateNetworkWrites: true},
	})
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL+"/api/v1/doctor", nil)
	req = req.WithContext(context.WithValue(req.Context(), http.LocalAddrContextKey, &net.UnixAddr{Name: "/tmp/kata.sock", Net: "unix"}))
	rr := httptest.NewRecorder()
	ts.Config.Handler.ServeHTTP(rr, req)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	require.EqualValues(t, 1, sink.Reads.Load())
}

func TestDoctorAllowsOwnerLocalRequestInInsecureReadonlyMode(t *testing.T) {
	for _, tc := range []struct {
		name      string
		localAddr net.Addr
		remote    string
	}{
		{name: "unix socket", localAddr: &net.UnixAddr{Name: "/tmp/daemon-test.sock", Net: "unix"}},
		{name: "loopback TCP", localAddr: &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 7777}, remote: "127.0.0.1:54321"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := daemontest.OpenTestDB(t)
			sink := &daemontest.DoctorSink{}
			ts := daemontest.StartTestServer(t, httpd.Config{
				DB: d.Db, StartedAt: d.Now, Hooks: sink, InsecureReadonly: true,
			})
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/doctor", nil)
			if tc.remote != "" {
				req.RemoteAddr = tc.remote
			}
			req = req.WithContext(context.WithValue(req.Context(), http.LocalAddrContextKey, tc.localAddr))
			rr := httptest.NewRecorder()
			ts.Config.Handler.ServeHTTP(rr, req)
			require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
			require.EqualValues(t, 1, sink.Reads.Load())
		})
	}
}

type doctorOpaqueSink struct{}

func (doctorOpaqueSink) Enqueue(db.Event) {}

func TestDoctorEndpointDoesNotInventCustomSinkHealth(t *testing.T) {
	d := daemontest.OpenTestDB(t)
	ts := daemontest.StartTestServer(t, httpd.Config{DB: d.Db, StartedAt: d.Now, Hooks: doctorOpaqueSink{}})
	resp, body := daemontest.GetStatusBody(t, ts, "/api/v1/doctor")
	require.Equal(t, 200, resp.StatusCode)
	var result struct {
		Hooks diagnostics.Hooks `json:"hooks"`
	}
	require.NoError(t, json.Unmarshal(body, &result))
	require.False(t, result.Hooks.Available)
}

func TestDoctorAgentsViewSource(t *testing.T) {
	env := testenv.New(t)
	var calls, version atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/version" {
			_, _ = fmt.Fprintf(w, `{"api_version":%d}`, version.Load())
			return
		}
		calls.Add(1)
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":{"code":"session_not_found","message":"not found"}}`))
	}))
	t.Cleanup(upstream.Close)
	for _, tc := range []struct {
		name, url, want string
		version         int32
		calls           int32
	}{
		{"off", "", `{"state":"off"}`, 0, 0},
		{"on", upstream.URL, `{"state":"ok"}`, 15, 1},
		{"older", upstream.URL, `{"state":"unsupported_version","api_version":12}`, 12, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			version.Store(tc.version)
			calls.Store(0)
			service, err := agentsview.NewService(config.ResolvedAgentsView{URL: tc.url, BrowserURL: tc.url}, false)
			require.NoError(t, err)
			server := testenv.NewServer(httpd.Config{DB: env.DB, AgentsView: service})
			t.Cleanup(func() { _ = server.Close() })
			out := httptest.NewRecorder()
			server.Handler().ServeHTTP(out, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/doctor", nil))
			require.Equal(t, http.StatusOK, out.Code, out.Body.String())
			require.Contains(t, out.Body.String(), `"agentsview":`+tc.want)
			require.Equal(t, tc.calls, calls.Load())
		})
	}
}
