package main

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	_ "time/tzdata"

	"github.com/BurntSushi/toml"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/config"
)

// settingsHome points KATA_HOME at a temporary folder with config.toml
// holding original, and clears the backup environment.
func settingsHome(t *testing.T, original string) (string, string) {
	t.Helper()
	home := clearLocalEmbeddingsEnv(t)
	t.Setenv("KATA_HOME", filepath.Join(home, "kata"))
	for _, key := range []string{"KATA_BACKUP_DIR", "KATA_BACKUP_INTERVAL", "KATA_BACKUP_RETAIN"} {
		t.Setenv(key, "")
	}
	path := filepath.Join(home, "kata", "config.toml")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(t, os.WriteFile(path, []byte(original), 0o600))
	return home, path
}

func TestDaemonSettingsSaveAppliesWithoutRestart(t *testing.T) {
	home, _ := settingsHome(t, "timezone = 'UTC'\n[backup]\ndir = '/old'\nretain = '720h'\n")
	var applied []config.BackupConfig
	settings := newDaemonSettings(config.DaemonConfig{Timezone: "UTC"}, "0123456789ab", func(cfg config.BackupConfig) error {
		applied = append(applied, cfg)
		return nil
	})
	zone, keep, folder := "America/New_York", 3, filepath.Join(home, "backups")

	status, err := settings.Save(t.Context(), api.DaemonSettingsInput{Timezone: &zone, Backup: &api.DaemonBackupInput{Dir: folder, Interval: "6h", Keep: &keep}})

	require.NoError(t, err)
	require.Equal(t, api.DaemonSettings{Timezone: zone, Backup: api.DaemonBackupSettings{Dir: folder, Interval: "6h", Retain: "3"}}, status)
	require.Equal(t, zone, settings.Timezone())
	require.Equal(t, []config.BackupConfig{{Dir: folder, Interval: "6h", Retain: "3"}}, applied)
	cfg, err := config.ReadDaemonConfig()
	require.NoError(t, err)
	require.Equal(t, zone, cfg.Timezone)
	require.Equal(t, config.BackupConfig{Dir: folder, Interval: "6h", Retain: "3"}, cfg.Backup)

	status, err = settings.Save(t.Context(), api.DaemonSettingsInput{Backup: &api.DaemonBackupInput{}})
	require.NoError(t, err)
	require.Equal(t, api.DaemonBackupSettings{}, status.Backup, "a blank folder turns backups off")
	require.Equal(t, config.BackupConfig{}, applied[len(applied)-1])
}

func TestDaemonSettingsPreservesInlineAgeAndCustomInterval(t *testing.T) {
	home, path := settingsHome(t, "")
	folder := filepath.Join(home, "backups")
	require.NoError(t, os.WriteFile(path, []byte("backup = { dir = '"+folder+"', interval = '48h', retain = '8760h' }\n"), 0o600))
	settings := newDaemonSettings(config.DaemonConfig{}, "0123456789ab", func(config.BackupConfig) error { return nil })
	status, err := settings.Save(t.Context(), api.DaemonSettingsInput{Backup: &api.DaemonBackupInput{Dir: folder, Interval: "48h"}})
	require.NoError(t, err)
	require.Equal(t, "8760h", status.Backup.Retain)
	require.Equal(t, "48h", status.Backup.Interval)
}

func TestDaemonSettingsRecomputesInheritedRecurrences(t *testing.T) {
	settingsHome(t, "timezone = 'UTC'\n")
	settings := newDaemonSettings(config.DaemonConfig{Timezone: "UTC"}, "0123456789ab", func(config.BackupConfig) error { return nil })
	var zones []string
	settings.recurrences = func(zone string) error { zones = append(zones, zone); return nil }
	zone := "Europe/Paris"
	_, err := settings.Save(t.Context(), api.DaemonSettingsInput{Timezone: &zone})
	require.NoError(t, err)
	require.Equal(t, []string{"Europe/Paris"}, zones)
	zone = ""
	_, err = settings.Save(t.Context(), api.DaemonSettingsInput{Timezone: &zone})
	require.NoError(t, err)
	require.Equal(t, []string{"Europe/Paris", ""}, zones)
}

func TestDaemonSettingsRefusesAndKeepsConfig(t *testing.T) {
	const original = "# config\ntimezone = 'UTC'\n[backup]\ndir = '/old'\nretain = '720h'\n"
	zero := 0
	for _, tc := range []struct {
		name     string
		zone     string
		backup   *api.DaemonBackupInput
		locked   bool
		applyErr bool
		field    string
	}{
		{name: "bad zone", zone: "No/Such_Zone", field: "timezone"},
		{name: "local zone", zone: "Local", field: "timezone"},
		{name: "relative folder", backup: &api.DaemonBackupInput{Dir: "relative", Interval: "24h"}, field: "backup.dir"},
		{name: "bad interval", backup: &api.DaemonBackupInput{Dir: "/example", Interval: "invalid"}, field: "backup.interval"},
		{name: "keep below one", backup: &api.DaemonBackupInput{Dir: "/example", Interval: "24h", Keep: &zero}, field: "backup.keep"},
		{name: "set by environment", backup: &api.DaemonBackupInput{}, locked: true, field: "backup"},
		{name: "apply failure", backup: &api.DaemonBackupInput{}, applyErr: true, field: "backup.dir"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, path := settingsHome(t, original)
			settings := newDaemonSettings(config.DaemonConfig{Timezone: "UTC", Sources: map[string]string{}}, "0123456789ab", func(config.BackupConfig) error {
				if tc.applyErr {
					return errors.New("backup directory: permission denied")
				}
				return nil
			})
			if tc.locked {
				settings.config.Sources["backup_dir"] = "KATA_BACKUP_DIR"
			}
			var zone *string
			if tc.zone != "" {
				zone = &tc.zone
			}
			_, saveErr := settings.Save(t.Context(), api.DaemonSettingsInput{Timezone: zone, Backup: tc.backup})
			var validation *api.APIError
			require.ErrorAs(t, saveErr, &validation)
			require.Equal(t, 422, validation.Status)
			require.Equal(t, tc.field, validation.Data["field"])
			data, _, err := readDaemonConfig(path)
			require.NoError(t, err)
			require.Equal(t, original, string(data))
			require.Equal(t, "UTC", settings.Timezone())
		})
	}
}

func TestDaemonSettingsRefusesUnwritableFolder(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs a folder the test user can't write to")
	}
	home, path := settingsHome(t, "")
	folder := filepath.Join(home, "read-only")
	require.NoError(t, os.MkdirAll(folder, 0o700))
	require.NoError(t, os.Chmod(folder, 0o500))       // #nosec G302 -- a folder the test user can't write to
	t.Cleanup(func() { _ = os.Chmod(folder, 0o700) }) // #nosec G302 -- let the temporary folder be removed
	settings := newDaemonSettings(config.DaemonConfig{}, "0123456789ab", func(config.BackupConfig) error { return nil })

	_, err := settings.Save(t.Context(), api.DaemonSettingsInput{Backup: &api.DaemonBackupInput{Dir: folder, Interval: "24h"}})

	var validation *api.APIError
	require.ErrorAs(t, err, &validation)
	require.Equal(t, "backup.dir", validation.Data["field"])
	data, _, err := readDaemonConfig(path)
	require.NoError(t, err)
	require.Empty(t, data)
}

func TestDaemonSettingsReloadAppliesConfigFile(t *testing.T) {
	home, path := settingsHome(t, "timezone = 'UTC'\n")
	var applied config.BackupConfig
	settings := newDaemonSettings(config.DaemonConfig{Timezone: "UTC"}, "0123456789ab", func(cfg config.BackupConfig) error {
		applied = cfg
		return nil
	})
	folder := filepath.Join(home, "backups")
	require.NoError(t, os.WriteFile(path, []byte("timezone = 'Asia/Tokyo'\n[backup]\ndir = '"+filepath.ToSlash(folder)+"'\n"), 0o600))

	require.NoError(t, settings.Reload())

	require.Equal(t, "Asia/Tokyo", settings.Timezone())
	require.Equal(t, filepath.ToSlash(folder), applied.Dir)
	require.NoError(t, os.WriteFile(path, []byte("timezone = 'No/Such_Zone'\n"), 0o600))
	require.Error(t, settings.Reload())
	require.Equal(t, "Asia/Tokyo", settings.Timezone(), "a bad file keeps the applied values")
}

func TestDaemonSettingsRewritePreservesConfig(t *testing.T) {
	for _, tc := range []struct{ name, original string }{
		{"table", "# header\ntimezone = 'UTC' # zone\n[backup]\ndir = '/old' # directory\nretain = '720h'\n[web]\nlisten = '127.0.0.1:0'\n"},
		{"inline", "# header\ntimezone = 'UTC'\nbackup = { dir = '/old', retain = '720h' }\n[web]\nlisten = '127.0.0.1:0'\n"},
		{"dotted", "# header\ntimezone = 'UTC'\nbackup.dir = '/old'\nbackup.retain = '720h'\n[web]\nlisten = '127.0.0.1:0'\n"},
		{"subtable", "# header\ntimezone = 'UTC'\n[backup]\ndir = '/old'\nretain = '720h'\n[backup.extra]\nfuture = true\n[web]\nlisten = '127.0.0.1:0'\n"},
		{"crlf", "# header\r\ntimezone = 'UTC'\r\n[backup]\r\ndir = '/old'\r\nretain = '720h'\r\n[web]\r\nlisten = '127.0.0.1:0'\r\n"},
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
				require.NotContains(t, b, "dir")
				require.NotContains(t, b, "retain")
			}
			if tc.name == "subtable" {
				b, ok := doc["backup"].(map[string]any)
				require.True(t, ok)
				require.Equal(t, map[string]any{"future": true}, b["extra"])
			}
		})
	}
}

func TestDaemonSettingsRewriteSetsValues(t *testing.T) {
	zone, keep := "Europe/Paris", 4
	for _, tc := range []struct {
		name, original string
		keep           *int
		want           config.BackupConfig
	}{
		{"empty file", "", &keep, config.BackupConfig{Dir: "/new", Interval: "6h", Retain: "4"}},
		{"keeps age retention", "[backup]\ndir = '/old'\nretain = '720h'\n[web]\nlisten = '127.0.0.1:0'\n", nil, config.BackupConfig{Dir: "/new", Interval: "6h", Retain: "720h"}},
		{"no trailing newline", "[web]\nlisten = '127.0.0.1:0'", &keep, config.BackupConfig{Dir: "/new", Interval: "6h", Retain: "4"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result, err := rewriteSettingsTOML([]byte(tc.original), api.DaemonSettingsInput{Timezone: &zone, Backup: &api.DaemonBackupInput{Dir: "/new", Interval: "6h", Keep: tc.keep}})
			require.NoError(t, err)
			var doc config.DaemonConfig
			_, err = toml.Decode(string(result), &doc)
			require.NoError(t, err, string(result))
			require.Equal(t, zone, doc.Timezone)
			require.Equal(t, tc.want, doc.Backup)
		})
	}
}
