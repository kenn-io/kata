package recurrenceclient

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	_ "time/tzdata"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/pkg/client/generated"
)

func TestStartFallbackTimezone(t *testing.T) {
	for _, tc := range []struct {
		name         string
		zone         string
		version      string
		wantFallback bool
		wantZone     string
		fallback     string
		wantError    bool
	}{
		{name: "explicit zone", zone: "Europe/Paris", fallback: "Asia/Tokyo", wantZone: "Europe/Paris"},
		{name: "daemon default", version: "0.80.0", fallback: "Asia/Tokyo", wantFallback: true},
		{name: "older daemon", version: "0.79.0", fallback: "Asia/Tokyo", wantZone: "Asia/Tokyo"},
		{name: "older daemon without local zone", version: "0.79.0", wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/v1/health" {
					_ = json.NewEncoder(w).Encode(map[string]string{"api_schema_version": tc.version})
					return
				}
				var body map[string]any
				require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
				if tc.wantFallback {
					assert.Equal(t, "Asia/Tokyo", body["fallback_timezone"])
				} else {
					assert.NotContains(t, body, "fallback_timezone")
				}
				if tc.wantZone != "" {
					assert.Equal(t, tc.wantZone, body["timezone"])
				} else {
					assert.NotContains(t, body, "timezone")
				}
				assert.False(t, tc.wantError, "unexpected recurrence creation")
				w.WriteHeader(http.StatusCreated)
			}))
			defer srv.Close()
			api, err := generated.NewDefaultClient(srv.URL)
			require.NoError(t, err)
			err = Start(t.Context(), api, 1, "abcd", Template{Title: "Example"}, Terms{Zone: tc.zone, FallbackZone: tc.fallback}, nil)
			if tc.wantError {
				require.ErrorContains(t, err, "--timezone")
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestChangeFallbackTimezone(t *testing.T) {
	for _, tc := range []struct {
		name, version, fallback string
		wantZone                bool
	}{{"older", "0.79.0", "Asia/Tokyo", true}, {"current", "0.80.0", "Asia/Tokyo", false}, {"unknown local zone", "0.80.0", "", false}} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/v1/health" {
					_ = json.NewEncoder(w).Encode(map[string]string{"api_schema_version": tc.version})
					return
				}
				var body map[string]any
				require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
				if tc.wantZone {
					assert.Equal(t, tc.fallback, body["timezone"])
					assert.NotContains(t, body, "fallback_timezone")
				} else {
					assert.NotContains(t, body, "timezone")
					assert.Equal(t, tc.fallback, body["fallback_timezone"])
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"changed":true}`))
			}))
			defer srv.Close()
			api, err := generated.NewDefaultClient(srv.URL)
			require.NoError(t, err)
			changed, err := Change(t.Context(), api, 1, View{UID: "repeat", Revision: 1}, Terms{FallbackZone: tc.fallback})
			require.NoError(t, err)
			require.True(t, changed)
		})
	}
}

func TestResolveLocalZone(t *testing.T) {
	link := func(t *testing.T, target string) string {
		t.Helper()
		path := filepath.Join(t.TempDir(), "localtime")
		require.NoError(t, os.Symlink(target, path))
		return path
	}
	missing := filepath.Join(t.TempDir(), "absent")

	assert.Equal(t, "Europe/Paris", ResolveLocalZone("Europe/Paris", true, link(t, "/usr/share/zoneinfo/Asia/Tokyo")),
		"TZ wins over the localtime link")
	assert.Equal(t, "Europe/Paris", ResolveLocalZone(":Europe/Paris", true, missing), "POSIX leading colon")
	assert.Equal(t, "Asia/Tokyo", ResolveLocalZone("", false, link(t, "../usr/share/zoneinfo/Asia/Tokyo")))
	assert.Equal(t, "America/Argentina/Buenos_Aires",
		ResolveLocalZone("", false, link(t, "/var/db/timezone/zoneinfo/America/Argentina/Buenos_Aires")))
	assert.Equal(t, "Asia/Tokyo", ResolveLocalZone("CET-1", true, link(t, "/usr/share/zoneinfo/Asia/Tokyo")),
		"a TZ that is not an IANA name falls back to the link")
	assert.Equal(t, "Asia/Tokyo", ResolveLocalZone("Local", true, link(t, "/usr/share/zoneinfo/Asia/Tokyo")),
		"Local names no zone")
	assert.Equal(t, "UTC", ResolveLocalZone("", true, link(t, "/usr/share/zoneinfo/Asia/Tokyo")),
		"TZ set but empty means UTC")
	assert.Empty(t, ResolveLocalZone("", false, missing), "no zone known: the daemon decides")
	assert.Empty(t, ResolveLocalZone("", false, link(t, "/etc/some-other-file")))
}

func TestLocalZoneUsesEnvironmentAndLocaltimeLink(t *testing.T) {
	path := filepath.Join(t.TempDir(), "localtime")
	require.NoError(t, os.Symlink("/usr/share/zoneinfo/Asia/Tokyo", path))

	t.Setenv("TZ", "")
	assert.Equal(t, "UTC", LocalZone(path), "TZ set but empty means UTC, not the localtime link")
	require.NoError(t, os.Unsetenv("TZ"))
	assert.Equal(t, "Asia/Tokyo", LocalZone(path))
	t.Setenv("TZ", "Europe/Paris")
	assert.Equal(t, "Europe/Paris", LocalZone(path))
}
