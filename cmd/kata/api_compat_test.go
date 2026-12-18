package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/daemon"
)

func TestFilteredReadyAllRejectsOldDaemonBeforeQuery(t *testing.T) {
	var readyCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/health":
			_, _ = w.Write([]byte(`{"ok":true,"api_schema_version":"0.7.0"}`))
		case "/api/v1/ready":
			readyCalls.Add(1)
			_, _ = w.Write([]byte(`{"issues":[]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)

	_, _, err := executeRootCapture(t,
		contextWithBaseURL(t.Context(), server.URL),
		"ready", "--all", "--label", "handoff")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "requires daemon API 0.8.0 or newer")
	assert.Contains(t, err.Error(), "reports 0.7.0")
	assert.Contains(t, err.Error(), "upgrade the daemon")
	assert.Zero(t, readyCalls.Load(), "the unfiltered old endpoint must not be queried")
}

func TestMoveDryRunRejectsOldDaemonBeforePreview(t *testing.T) {
	var moveCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/projects/resolve":
			_, _ = w.Write([]byte(`{"project":{"id":1,"name":"example-project","uid":"01TESTPROJECTAAAAAAAAAAAAAA"}}`))
		case "/api/v1/health":
			_, _ = w.Write([]byte(`{"ok":true,"api_schema_version":"0.22.0"}`))
		case "/api/v1/projects/1/issues/abc1/actions/move":
			moveCalls.Add(1)
			_, _ = w.Write([]byte(`{}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)

	_, _, err := executeRootCapture(t,
		contextWithBaseURL(t.Context(), server.URL),
		"--project", "example-project", "move", "abc1", "target-project", "--dry")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "requires daemon API 0.23.0 or newer")
	assert.Contains(t, err.Error(), "reports 0.22.0")
	assert.Zero(t, moveCalls.Load(), "the old daemon must not receive the new request field")
}

func TestFilteredSearchRejectsOldDaemonBeforeQuery(t *testing.T) {
	var searchCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/health":
			_, _ = w.Write([]byte(`{"ok":true,"api_schema_version":"0.7.0"}`))
		case "/api/v1/projects/resolve":
			_, _ = w.Write([]byte(`{"project":{"id":1,"name":"example-project"}}`))
		case "/api/v1/projects/1/search":
			searchCalls.Add(1)
			_, _ = w.Write([]byte(`{"query":"handoff","mode":"lexical","results":[]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)

	_, _, err := executeRootCapture(t,
		contextWithBaseURL(t.Context(), server.URL),
		"--project", "example-project", "search", "handoff", "--no-label", "parked")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "requires daemon API 0.8.0 or newer")
	assert.Contains(t, err.Error(), "reports 0.7.0")
	assert.Zero(t, searchCalls.Load(), "the unfiltered old endpoint must not be queried")
}

func TestFilteredListAllRejectsDaemonBeforeGlobalListFilters(t *testing.T) {
	var listCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/health":
			_, _ = w.Write([]byte(`{"ok":true,"api_schema_version":"0.8.0"}`))
		case "/api/v1/issues":
			listCalls.Add(1)
			_, _ = w.Write([]byte(`{"issues":[]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)

	_, _, err := executeRootCapture(t,
		contextWithBaseURL(t.Context(), server.URL),
		"list", "--all", "--unowned")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "requires daemon API 0.9.0 or newer")
	assert.Contains(t, err.Error(), "reports 0.8.0")
	assert.Zero(t, listCalls.Load(), "the unfiltered old endpoint must not be queried")
}

func TestCloseRetryFlagsMakeOldDaemonRejectCloseBeforeMutation(t *testing.T) {
	var closeCalls, mutations atomic.Int32
	var retryProtocol string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/projects/resolve":
			_, _ = w.Write([]byte(`{"project":{"id":1,"name":"example-project"}}`))
		case "/api/v1/projects/1/issues/abc1/actions/close":
			closeCalls.Add(1)
			var body map[string]any
			require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			retryProtocol, _ = body["retry_protocol"].(string)
			if retryProtocol != "" {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"status":400,"error":{"code":"validation","message":"retry_protocol: unexpected property"}}`))
				return
			}
			mutations.Add(1)
			_, _ = w.Write([]byte(`{"changed":true}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)

	_, _, err := executeRootCapture(t,
		contextWithBaseURL(t.Context(), server.URL),
		"--project", "example-project", "close", "abc1",
		"--wontfix",
		"--message", "Reviewed the request and recorded why the work should stop here.",
		"--idempotency-key", "close-request-1")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "retry_protocol")
	assert.Equal(t, "close-v1", retryProtocol)
	assert.Equal(t, int32(1), closeCalls.Load())
	assert.Zero(t, mutations.Load(), "the legacy request schema must reject before mutation")
}

func TestListAllDefaultsToUnlimited(t *testing.T) {
	var sentLimit atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/issues" {
			http.NotFound(w, r)
			return
		}
		if r.URL.Query().Get("include_total") == "" { // Skip the empty-list status count.
			sentLimit.Store(r.URL.Query().Has("limit"))
		}
		_, _ = w.Write([]byte(`{"issues":[]}`))
	}))
	t.Cleanup(server.Close)

	_, _, err := executeRootCapture(t,
		contextWithBaseURL(t.Context(), server.URL), "list", "--all")
	require.NoError(t, err)
	assert.False(t, sentLimit.Load(), "list --all must not silently cap a fleet scan at 200 rows")
}

func TestListSortDaemonCompatibility(t *testing.T) {
	tests := []struct {
		name            string
		version         string
		args            []string
		wantError       string
		wantListCalls   int32
		wantHealthCalls int32
		wantSort        string
	}{
		{name: "omitted sort reaches old daemon", version: "0.20.0", args: []string{"list", "--all"}, wantListCalls: 1},
		{name: "empty sort reaches old daemon", version: "0.20.0", args: []string{"list", "--all", "--sort="}, wantListCalls: 1},
		{name: "missing version rejects oldest", version: "", args: []string{"list", "--all", "--sort", "oldest"}, wantError: "requires daemon API 0.21.0 or newer", wantHealthCalls: 1},
		{name: "malformed version rejects oldest", version: "development", args: []string{"list", "--all", "--sort", "oldest"}, wantError: "requires daemon API 0.21.0 or newer", wantHealthCalls: 1},
		{name: "old version rejects oldest", version: "0.20.0", args: []string{"list", "--all", "--sort", "oldest"}, wantError: "requires daemon API 0.21.0 or newer", wantHealthCalls: 1},
		{name: "current version sends oldest", version: "0.21.0", args: []string{"list", "--all", "--sort", "oldest"}, wantListCalls: 1, wantHealthCalls: 1, wantSort: "oldest"},
		{name: "old version rejects created", version: "0.26.0", args: []string{"list", "--all", "--sort", "created"}, wantError: "requires daemon API 0.27.0 or newer", wantHealthCalls: 1},
		{name: "current version sends created", version: "0.27.0", args: []string{"list", "--all", "--sort", "created"}, wantListCalls: 1, wantHealthCalls: 1, wantSort: "created"},
		{name: "old version rejects unset", version: "0.26.0", args: []string{"list", "--all", "--priority-unset"}, wantError: "requires daemon API 0.27.0 or newer", wantHealthCalls: 1},
		{name: "old version rejects total", version: "0.26.0", args: []string{"list", "--all", "--include-total"}, wantError: "requires daemon API 0.27.0 or newer", wantHealthCalls: 1},
		{name: "invalid value fails locally", version: "0.21.0", args: []string{"list", "--all", "--sort", "newest"}, wantError: "--sort must be oldest"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var listCalls, healthCalls atomic.Int32
			var observedSort string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/v1/health":
					healthCalls.Add(1)
					if tt.version == "" {
						_, _ = w.Write([]byte(`{"ok":true}`))
						return
					}
					_, _ = w.Write([]byte(`{"ok":true,"api_schema_version":"` + tt.version + `"}`))
				case "/api/v1/issues":
					if r.URL.Query().Get("include_total") == "" { // Skip the empty-list status count.
						listCalls.Add(1)
						observedSort = r.URL.Query().Get("sort")
					}
					_, _ = w.Write([]byte(`{"issues":[]}`))
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(server.Close)

			_, _, err := executeRootCapture(t,
				contextWithBaseURL(t.Context(), server.URL), tt.args...)
			if tt.wantError == "" {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantError)
			}
			assert.Equal(t, tt.wantListCalls, listCalls.Load())
			assert.Equal(t, tt.wantHealthCalls, healthCalls.Load())
			assert.Equal(t, tt.wantSort, observedSort)
		})
	}
}

func TestNextPriorityDaemonCompatibility(t *testing.T) {
	for _, version := range []string{"0.41.0", "0.40.0"} {
		for _, scope := range []struct {
			name    string
			all     bool
			unowned bool
		}{
			{name: "project"},
			{name: "all", all: true},
			{name: "all-unowned", all: true, unowned: true},
		} {
			if scope.all && version != "0.41.0" {
				continue
			}
			t.Run(version+"/"+scope.name, func(t *testing.T) {
				var readyCalls, healthCalls atomic.Int32
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch r.URL.Path {
					case "/api/v1/health":
						healthCalls.Add(1)
						_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "api_schema_version": version})
					case "/api/v1/projects/resolve":
						_, _ = w.Write([]byte(`{"project":{"id":1,"name":"example-project","uid":"01TESTPROJECTAAAAAAAAAAAAAA"}}`))
					case "/api/v1/projects/1/ready", "/api/v1/ready":
						readyCalls.Add(1)
						if scope.unowned {
							assert.Equal(t, "true", r.URL.Query().Get("unowned"))
						}
						if scope.all {
							assert.Equal(t, "/api/v1/ready", r.URL.Path)
						} else {
							assert.Equal(t, "/api/v1/projects/1/ready", r.URL.Path)
						}
						if version == "0.41.0" {
							assert.Equal(t, "1", r.URL.Query().Get("limit"))
							assert.Equal(t, "priority", r.URL.Query().Get("sort"))
							_, _ = w.Write([]byte(`{"issues":[{"short_id":"best","title":"priority pick","priority":1,"project_name":"example-project"}]}`))
						} else {
							assert.Empty(t, r.URL.Query().Get("limit"))
							assert.Empty(t, r.URL.Query().Get("sort"))
							_, _ = w.Write([]byte(`{"issues":[{"short_id":"newer","title":"unprioritized"},{"short_id":"best","title":"priority pick","priority":1,"project_name":"example-project"}]}`))
						}
					default:
						http.NotFound(w, r)
					}
				}))
				t.Cleanup(server.Close)
				args := []string{"--agent", "next"}
				if scope.all {
					args = append(args, "--all")
				} else {
					args = append(args, "--project", "example-project")
				}
				if scope.unowned {
					args = append(args, "--unowned")
				}
				out, _, err := executeRootCapture(t, contextWithBaseURL(t.Context(), server.URL), args...)
				require.NoError(t, err)
				assert.Contains(t, out, `best priority=1 title="priority pick"`)
				assert.Equal(t, int32(1), readyCalls.Load())
				assert.Equal(t, int32(1), healthCalls.Load())
			})
		}
	}
}

func TestAPIVersionAtLeast(t *testing.T) {
	tests := []struct {
		reported string
		required string
		want     bool
		valid    bool
	}{
		{reported: "0.8.0", required: "0.8.0", want: true, valid: true},
		{reported: "0.9.0", required: "0.8.0", want: true, valid: true},
		{reported: "1.0.0", required: "0.9.0", want: true, valid: true},
		{reported: "0.7.9", required: "0.8.0", want: false, valid: true},
		{reported: "0.9.0-dev", required: "0.9.0", want: true, valid: true},
		{reported: "", required: "0.8.0", want: false, valid: false},
		{reported: "not-semver", required: "0.8.0", want: false, valid: false},
	}
	for _, tt := range tests {
		t.Run(tt.reported+"_requires_"+tt.required, func(t *testing.T) {
			got, valid := apiVersionAtLeast(tt.reported, tt.required)
			assert.Equal(t, tt.want, got)
			assert.Equal(t, tt.valid, valid)
		})
	}
}

func TestNextClaimDaemonCompatibility(t *testing.T) {
	for _, version := range []string{"0.134.0", "0.135.0", "0.136.0", "0.137.0", "0.138.0"} {
		t.Run(version, func(t *testing.T) {
			var claims atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/v1/health":
					_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "api_schema_version": version})
				case "/api/v1/projects/resolve":
					_, _ = w.Write([]byte(`{"project":{"id":1,"name":"example-project","uid":"01TESTPROJECTAAAAAAAAAAAAAA"}}`))
				case "/api/v1/projects/1/ready/actions/claim":
					claims.Add(1)
					assert.Equal(t, http.MethodPost, r.Method)
					assert.Equal(t, "job-2", r.Header.Get("Idempotency-Key"))
					var body struct {
						TTL int64 `json:"ttl_seconds"`
					}
					assert.NoError(t, json.NewDecoder(r.Body).Decode(&body))
					assert.Equal(t, int64(86400), body.TTL)
					_, _ = w.Write([]byte(`{"changed":false,"held":true,"events":[],"issue":{"short_id":"abc4","title":"work","status":"open","owner":"alice","assignment_expires_on":"2035-01-02T12:00:00Z"}}`))
				default:
					t.Errorf("unexpected request %s %s", r.Method, r.URL)
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(server.Close)
			out, _, err := executeRootCapture(t, contextWithBaseURL(t.Context(), server.URL), "next", "--project", "example-project", "--claim", "--ttl", "24h", "--idempotency-key", "job-2")
			if version != "0.137.0" && version != "0.138.0" {
				var cliErr *cliError
				require.ErrorAs(t, err, &cliErr)
				assert.Equal(t, "daemon_api_too_old", cliErr.Code)
				assert.Zero(t, claims.Load())
				return
			}
			require.NoError(t, err)
			assert.Contains(t, out, "○ abc4")
			assert.Contains(t, out, "work (alice until 2035-01-02T12:00:00Z)")
			assert.Equal(t, int32(1), claims.Load())
		})
	}
}

func TestNextClaimVersionOrder(t *testing.T) {
	require.Equal(t, "0.137.0", api.NextClaimAPIVersion)
	require.Equal(t, "0.138.0", api.NextClaimForwardAPIVersion)
	for _, pair := range [][2]string{{daemon.APISchemaVersion, api.NextClaimForwardAPIVersion}, {api.NextClaimForwardAPIVersion, api.NextClaimAPIVersion}} {
		ok, valid := apiVersionAtLeast(pair[0], pair[1])
		require.True(t, valid && ok, "%s must support %s", pair[0], pair[1])
	}
	for _, version := range []string{api.NextClaimAPIVersion, api.NextClaimForwardAPIVersion} {
		require.Equal(t, 1, strings.Count(newNextCmd().Long, version))
	}
}
