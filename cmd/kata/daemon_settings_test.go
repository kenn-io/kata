package main

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	_ "time/tzdata"

	"github.com/BurntSushi/toml"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/config"
)

func TestDaemonSettingsSave(t *testing.T) {
	home := clearLocalEmbeddingsEnv(t)
	t.Setenv("KATA_HOME", filepath.Join(home, ".kata"))
	for _, key := range []string{"KATA_BACKUP_DIR", "KATA_BACKUP_INTERVAL", "KATA_BACKUP_RETAIN"} {
		t.Setenv(key, "")
	}
	path := filepath.Join(home, ".kata", "config.toml")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0700))
	require.NoError(t, os.WriteFile(path, []byte("# keep this\ntimezone = 'UTC'\n[backup]\ndir = '/old'\nretain = '720h'\n[web]\nlisten = '127.0.0.1:0'\n"), 0600))
	zone := "America/New_York"
	keep := 3
	calls := 0
	settings := daemonSettings{config: config.DaemonConfig{}, restart: func() error { calls++; return nil }, storageID: "0123456789ab"}
	err := settings.Save(t.Context(), api.DaemonSettingsInput{Timezone: &zone, Backup: &api.DaemonBackupInput{Dir: filepath.Join(home, "backups"), Interval: "24h", Keep: &keep}})
	require.NoError(t, err)
	data, exists, err := readDaemonConfig(path)
	require.NoError(t, err)
	require.True(t, exists)
	require.Contains(t, string(data), "# keep this")
	cfg, err := config.ReadDaemonConfig()
	require.NoError(t, err)
	require.Equal(t, zone, cfg.Timezone)
	require.Equal(t, "3", cfg.Backup.Retain)
	require.Equal(t, 1, calls)
}

func TestDaemonSettingsRejectsInvalidAndRestores(t *testing.T) {
	home := clearLocalEmbeddingsEnv(t)
	t.Setenv("KATA_HOME", filepath.Join(home, "kata"))
	for _, key := range []string{"KATA_BACKUP_DIR", "KATA_BACKUP_INTERVAL", "KATA_BACKUP_RETAIN"} {
		t.Setenv(key, "")
	}
	path, err := config.DaemonConfigPath()
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0700))
	original := []byte("# config\ntimezone = 'UTC'\n[backup]\ndir = '/old'\nretain = '720h'\n")
	require.NoError(t, os.WriteFile(path, original, 0600))
	for _, tc := range []struct {
		name       string
		zone       string
		backup     *api.DaemonBackupInput
		locked     bool
		restartErr bool
		field      string
	}{
		{name: "bad zone", zone: "No/Such_Zone", field: "timezone"},
		{name: "relative folder", backup: &api.DaemonBackupInput{Dir: "relative", Interval: "24h"}, field: "backup.dir"},
		{name: "bad interval", backup: &api.DaemonBackupInput{Dir: "/example", Interval: "5m"}, field: "backup.interval"},
		{name: "locked", backup: &api.DaemonBackupInput{}, locked: true, field: "backup"},
		{name: "restart failure", zone: "Europe/Paris", restartErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			settings := daemonSettings{config: config.DaemonConfig{Sources: map[string]string{}}, storageID: "0123456789ab", restart: func() error {
				if tc.restartErr {
					return errors.New("restart failed")
				}
				return nil
			}}
			if tc.locked {
				settings.config.Sources["backup_dir"] = "KATA_BACKUP_DIR"
			}
			var zone *string
			if tc.zone != "" {
				zone = &tc.zone
			}
			saveErr := settings.Save(t.Context(), api.DaemonSettingsInput{Timezone: zone, Backup: tc.backup})
			require.Error(t, saveErr)
			var validation *api.APIError
			if tc.field == "" {
				require.False(t, errors.As(saveErr, &validation))
			} else {
				require.ErrorAs(t, saveErr, &validation)
				require.Equal(t, 422, validation.Status)
				require.Equal(t, tc.field, validation.Data["field"])
			}
			data, exists, err := readDaemonConfig(path)
			require.NoError(t, err)
			require.True(t, exists)
			require.Equal(t, original, data)
		})
	}
}

func TestDaemonSettingsRewritePreservesConfig(t *testing.T) {
	for _, tc := range []struct{ name, original string }{
		{"table", "# header\ntimezone = 'UTC' # zone\n[backup]\ndir = '/old' # directory\nretain = '720h'\n[web]\nlisten = '127.0.0.1:0'\n"},
		{"inline", "# header\ntimezone = 'UTC'\nbackup = { dir = '/old', retain = '720h' }\n[web]\nlisten = '127.0.0.1:0'\n"},
		{"dotted", "# header\ntimezone = 'UTC'\nbackup.dir = '/old'\nbackup.retain = '720h'\n[web]\nlisten = '127.0.0.1:0'\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			empty := ""
			result, err := rewriteSettingsTOML([]byte(tc.original), api.DaemonSettingsInput{Timezone: &empty, Backup: &api.DaemonBackupInput{}})
			require.NoError(t, err)
			require.Contains(t, string(result), "# header")
			require.Contains(t, string(result), "listen = '127.0.0.1:0'")
			var doc map[string]any
			_, err = toml.Decode(string(result), &doc)
			require.NoError(t, err)
			require.NotContains(t, doc, "timezone")
			if b, ok := doc["backup"].(map[string]any); ok {
				require.Empty(t, b)
			}
		})
	}
}
