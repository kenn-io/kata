package recurrenceclient

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	_ "time/tzdata"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	kataclient "go.kenn.io/kata/pkg/client"
)

func TestDaemonZoneHealth(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   string
		fail   bool
	}{
		{"configured", 200, `{"default_timezone":"Europe/Paris"}`, "Europe/Paris", false},
		{"older daemon", 200, `{}`, "", false},
		{"failed lookup", 500, `{}`, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer server.Close()
			client, err := kataclient.NewWithHTTPClient(server.URL, server.Client())
			require.NoError(t, err)
			zone, err := DaemonZone(t.Context(), client.Client)
			if tc.fail {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, tc.want, zone)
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

func TestResolveZoneDefaults(t *testing.T) {
	for _, tc := range []struct {
		name, explicit, recurrence, issue, daemon, local string
		want, invalidZone                                string
		wantLocal                                        bool
		wantErr                                          error
	}{
		{name: "portable daemon", daemon: "America/New_York", want: "America/New_York"},
		{name: "explicit over daemon", explicit: "UTC", daemon: "Japan", want: "UTC"},
		{name: "recurrence over daemon", recurrence: "UTC", daemon: "Japan", want: "UTC"},
		{name: "issue over daemon", issue: "Europe/Paris", daemon: "Japan", want: "Europe/Paris"},
		{name: "explicit abbreviation", explicit: "EST", want: "EST"},
		{name: "stored recurrence abbreviation", recurrence: "EST", want: "EST"},
		{name: "daemon alias", daemon: "Japan", invalidZone: "Japan"},
		{name: "daemon abbreviation", daemon: "EST", invalidZone: "EST"},
		{name: "daemon host zone", daemon: "Example/Office", invalidZone: "Example/Office"},
		{name: "daemon Local uses local zone", daemon: "Local", local: "America/New_York", want: "America/New_York", wantLocal: true},
		{name: "daemon Local rejects local alias", daemon: "Local", local: "Japan", invalidZone: "Japan", wantLocal: true},
		{name: "issue abbreviation", issue: "EST", daemon: "Europe/Paris", invalidZone: "EST"},
		{name: "issue Local", issue: "Local", daemon: "Europe/Paris", invalidZone: "Local"},
		{name: "local alias", local: "Japan", invalidZone: "Japan", wantLocal: true},
		{name: "explicit Local", explicit: "Local", wantErr: ErrLocalZone},
		{name: "local fallback", local: "Asia/Tokyo", want: "Asia/Tokyo", wantLocal: true},
		{name: "UTC fallback", want: "UTC", wantLocal: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			zone, err := ResolveZone(tc.explicit, tc.recurrence, tc.issue, tc.daemon, func() string {
				if !tc.wantLocal {
					t.Fatal("unexpected local timezone lookup")
				}
				return tc.local
			})
			switch {
			case tc.wantErr != nil:
				require.ErrorIs(t, err, tc.wantErr)
			case tc.invalidZone != "":
				require.ErrorContains(t, err, tc.invalidZone)
				require.ErrorContains(t, err, "portable IANA timezone")
			default:
				require.NoError(t, err)
				require.Equal(t, tc.want, zone)
			}
		})
	}
}

func TestNextText(t *testing.T) {
	const conditional = "next 2027-01-11 once the latest task is done"
	skipped := new("wontfix")
	next := new("2027-01-11")
	for _, tc := range []struct {
		name, uid, status string
		reason, date      *string
		want              string
	}{
		{"done", "latest", "closed", new("done"), next, conditional},
		{"older", "older", "closed", skipped, next, conditional},
		{"unknown reason", "latest", "closed", nil, next, conditional},
		{"exhausted", "latest", "closed", skipped, nil, "next none"},
		{"skipped", "latest", "closed", skipped, next, "stopped: closed as wontfix; reopen this task and close it as done to resume"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := View{LastMaterializedUID: new("latest"), NextOccurrenceKey: tc.date}
			assert.Equal(t, tc.want, r.NextText(tc.uid, tc.status, tc.reason))
		})
	}
}
