package config_test

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/config"
)

// Contract: backup env replaces TOML and durations are positive.
func TestDeploymentBackupConfiguration(t *testing.T) {
	for _, tc := range []struct {
		name, body, interval, retain string
		keep                         int
		wantError                    bool
	}{
		{name: "disabled"},
		{name: "defaults", body: "[backup]\ndir = %q\n", interval: "24h", retain: "720h"},
		{name: "explicit", body: "[backup]\ndir = %q\ninterval = \"2h\"\nretain = \"48h\"\n", interval: "2h", retain: "48h"},
		{name: "count", body: "[backup]\ndir = %q\nretain = \"3\"\n", interval: "24h", retain: "0s", keep: 3},
		{name: "zero count", body: "[backup]\ndir = %q\nretain = \"0\"\n", wantError: true},
		{name: "negative count", body: "[backup]\ndir = %q\nretain = \"-2\"\n", wantError: true},
		{name: "disabled with saved schedule", body: "[backup]\ninterval = \"1h\"\nretain = \"3\"\n"},
		{name: "disabled with invalid interval", body: "[backup]\ninterval = \"bad\"\n", wantError: true},
		{name: "invalid interval", body: "[backup]\ndir = %q\ninterval = \"bad\"\n", wantError: true},
		{name: "zero interval", body: "[backup]\ndir = %q\ninterval = \"0s\"\n", wantError: true},
		{name: "negative retention", body: "[backup]\ndir = %q\nretain = \"-1h\"\n", wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("KATA_HOME", home)
			body := tc.body
			if tc.interval != "" || (tc.wantError && tc.name != "disabled with invalid interval") {
				body = fmt.Sprintf(body, filepath.Join(home, "backups"))
			}
			require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(body), 0o600))
			cfg, err := config.ReadDaemonConfig()
			if tc.wantError {
				require.Error(t, err)
				if tc.name == "zero count" {
					require.ErrorContains(t, err, "positive duration or count")
				}
				return
			}
			require.NoError(t, err)
			if tc.interval == "" {
				require.Empty(t, cfg.Backup.Dir)
				return
			}
			interval, retain, keep, err := cfg.Backup.Durations()
			require.NoError(t, err)
			wantInterval, err := time.ParseDuration(tc.interval)
			require.NoError(t, err)
			wantRetain, err := time.ParseDuration(tc.retain)
			require.NoError(t, err)
			require.Equal(t, wantInterval, interval)
			require.Equal(t, wantRetain, retain)
			require.Equal(t, tc.keep, keep)
			t.Setenv("KATA_BACKUP_DIR", filepath.Join(home, "env-backups"))
			t.Setenv("KATA_BACKUP_INTERVAL", "3h")
			t.Setenv("KATA_BACKUP_RETAIN", "4")
			cfg, err = config.ReadDaemonConfig()
			require.NoError(t, err)
			require.Equal(t, filepath.Join(home, "env-backups"), cfg.Backup.Dir)
			require.Equal(t, "3h", cfg.Backup.Interval)
			require.Equal(t, "4", cfg.Backup.Retain)
		})
	}
}

func TestBackupDirectory(t *testing.T) {
	userHome := t.TempDir()
	t.Setenv("HOME", userHome)
	t.Setenv("USERPROFILE", userHome)
	for _, tc := range []struct{ file, env, want string }{
		{" ~/kata-backups ", "", "kata-backups"},
		{"relative", "~/env", "env"},
		{"~", "", ""},
		{"~/backups", "~", ""},
		{"relative", "", ""},
		{"~/backups", "./relative", ""},
	} {
		t.Run(tc.file+"_"+tc.env, func(t *testing.T) {
			t.Setenv("KATA_BACKUP_DIR", tc.env)
			body := fmt.Sprintf("[backup]\ndir = %q\n", tc.file)
			cfg, err := readConfigTOML(t, body)
			if tc.want == "" {
				var safe *config.SafeDiagnosticError
				require.ErrorAs(t, err, &safe)
				require.ErrorContains(t, safe, "backup.dir")
				require.ErrorContains(t, safe, "KATA_BACKUP_DIR")
				require.NotContains(t, safe.Error(), "relative")
				return
			}
			require.NoError(t, err)
			require.Equal(t, filepath.Join(userHome, tc.want), cfg.Backup.Dir)
		})
	}
}
