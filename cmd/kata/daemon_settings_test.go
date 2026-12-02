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
	var zones []string
	settings.recurrences = func(zone string) error { zones = append(zones, zone); return nil }
	zone, keep, folder := "America/New_York", 3, filepath.Join(home, "backups")

	status, err := settings.Save(t.Context(), api.DaemonSettingsInput{Timezone: &zone, Backup: &api.DaemonBackupInput{Dir: folder, Interval: "24h", Keep: &keep}})

	require.NoError(t, err)
	require.Equal(t, api.DaemonSettings{Timezone: zone, Backup: api.DaemonBackupSettings{Dir: folder, Interval: "24h", Retain: "3"}}, status)
	require.Equal(t, zone, settings.Timezone())
	require.Equal(t, []config.BackupConfig{{Dir: folder, Interval: "24h", Retain: "3"}}, applied)
	cfg, err := config.ReadDaemonConfig()
	require.NoError(t, err)
	require.Equal(t, zone, cfg.Timezone)
	require.Equal(t, config.BackupConfig{Dir: folder, Interval: "24h", Retain: "3"}, cfg.Backup)

	status, err = settings.Save(t.Context(), api.DaemonSettingsInput{Backup: &api.DaemonBackupInput{}})
	require.NoError(t, err)
	require.Equal(t, api.DaemonBackupSettings{}, status.Backup, "a blank folder turns backups off")
	require.Equal(t, config.BackupConfig{}, applied[len(applied)-1])
	require.Equal(t, []string{"America/New_York"}, zones)
	zone = ""
	_, err = settings.Save(t.Context(), api.DaemonSettingsInput{Timezone: &zone})
	require.NoError(t, err)
	require.Equal(t, []string{"America/New_York", ""}, zones)
}

func TestDaemonSettingsSaveValidatesPersistedBackupFolder(t *testing.T) {
	home, _ := settingsHome(t, "")
	folder := filepath.Join(home, "backups")
	settings := newDaemonSettings(config.DaemonConfig{}, "0123456789ab", func(config.BackupConfig) error { return nil })
	status, err := settings.Save(t.Context(), api.DaemonSettingsInput{Backup: &api.DaemonBackupInput{Dir: folder + " ", Interval: "24h"}})
	require.NoError(t, err)
	require.Equal(t, folder, status.Backup.Dir)
	_, err = os.Stat(filepath.Join(folder, "0123456789ab"))
	require.NoError(t, err)
}

func TestDaemonSettingsSaveBackupIntervals(t *testing.T) {
	for _, tc := range []struct {
		interval string
		valid    bool
	}{
		{"", true}, {"1h", true}, {"6h", true}, {"12h", true}, {"24h", true}, {"168h", true},
		{"1s", false}, {"59m", false}, {"2h", false},
	} {
		t.Run(tc.interval, func(t *testing.T) {
			home, path := settingsHome(t, "")
			settings := newDaemonSettings(config.DaemonConfig{}, "0123456789ab", func(config.BackupConfig) error { return nil })
			_, err := settings.Save(t.Context(), api.DaemonSettingsInput{Backup: &api.DaemonBackupInput{Dir: filepath.Join(home, "backups"), Interval: tc.interval}})
			if tc.valid {
				require.NoError(t, err)
				return
			}
			var validation *api.APIError
			require.ErrorAs(t, err, &validation)
			require.Equal(t, 422, validation.Status)
			require.Equal(t, "backup.interval", validation.Data["field"])
			data, readErr := os.ReadFile(path)
			require.NoError(t, readErr)
			require.Empty(t, data)
		})
	}
}

func TestDaemonSettingsSaveKeepsExistingCustomInterval(t *testing.T) {
	for _, tc := range []struct {
		name, interval string
		valid          bool
	}{
		{"unchanged custom interval", "2h", true},
		{"new short interval", "1s", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home, path := settingsHome(t, "[backup]\ndir = '/old'\ninterval = '2h'\n")
			current := config.BackupConfig{Dir: "/old", Interval: "2h"}
			settings := newDaemonSettings(config.DaemonConfig{Backup: current}, "0123456789ab", func(config.BackupConfig) error { return nil })
			folder := filepath.Join(home, "backups")
			keep := 3
			status, err := settings.Save(t.Context(), api.DaemonSettingsInput{Backup: &api.DaemonBackupInput{Dir: folder, Interval: tc.interval, Keep: &keep}})
			if !tc.valid {
				var validation *api.APIError
				require.ErrorAs(t, err, &validation)
				require.Equal(t, "backup.interval", validation.Data["field"])
				data, readErr := os.ReadFile(path)
				require.NoError(t, readErr)
				require.Equal(t, "[backup]\ndir = '/old'\ninterval = '2h'\n", string(data))
				return
			}
			require.NoError(t, err)
			require.Equal(t, api.DaemonBackupSettings{Dir: folder, Interval: "2h", Retain: "3"}, status.Backup)
			cfg, readErr := config.ReadDaemonConfig()
			require.NoError(t, readErr)
			require.Equal(t, config.BackupConfig{Dir: folder, Interval: "2h", Retain: "3"}, cfg.Backup)
		})
	}
}

func TestDaemonSettingsSaveReportsRecurrenceFailure(t *testing.T) {
	const original = "timezone = 'UTC'\n"
	home, path := settingsHome(t, original)
	var applied []config.BackupConfig
	settings := newDaemonSettings(config.DaemonConfig{Timezone: "UTC"}, "0123456789ab", func(cfg config.BackupConfig) error {
		applied = append(applied, cfg)
		return nil
	})
	failure := errors.New("recurrence update failed")
	settings.recurrences = func(string) error { return failure }
	zone := "Europe/Paris"
	folder := filepath.Join(home, "backups")
	_, err := settings.Save(t.Context(), api.DaemonSettingsInput{Timezone: &zone, Backup: &api.DaemonBackupInput{Dir: folder, Interval: "24h"}})
	require.ErrorIs(t, err, failure)
	var validation *api.APIError
	require.NotErrorAs(t, err, &validation)
	require.Equal(t, []config.BackupConfig{{Dir: folder, Interval: "24h"}, {}}, applied)
	require.Equal(t, "UTC", settings.Timezone())
	data, readErr := os.ReadFile(path)
	require.NoError(t, readErr)
	require.Equal(t, original, string(data))
}

func TestDaemonSettingsRewriteBackupFolderControlCharacter(t *testing.T) {
	folder := "/example/backup\aarchive"
	result, err := rewriteSettingsTOML(nil, api.DaemonSettingsInput{Backup: &api.DaemonBackupInput{Dir: folder, Interval: "24h"}})
	require.NoError(t, err)
	var doc config.DaemonConfig
	_, err = toml.Decode(string(result), &doc)
	require.NoError(t, err)
	require.Equal(t, folder, doc.Backup.Dir)
}

func TestDaemonSettingsRefusesAndKeepsConfig(t *testing.T) {
	const original = "# config\ntimezone = 'UTC'\n[backup]\ndir = '/old'\nretain = '720h'\n"
	zero := 0
	folder := t.TempDir()
	for _, tc := range []struct {
		name       string
		zone       string
		backup     *api.DaemonBackupInput
		locked     bool
		applyErr   bool
		unwritable bool
		field      string
	}{
		{name: "bad zone", zone: "No/Such_Zone", field: "timezone"},
		{name: "local zone", zone: "Local", field: "timezone"},
		{name: "relative folder", backup: &api.DaemonBackupInput{Dir: "relative", Interval: "24h"}, field: "backup.dir"},
		{name: "bad interval", backup: &api.DaemonBackupInput{Dir: folder, Interval: "invalid"}, field: "backup.interval"},
		{name: "keep below one", backup: &api.DaemonBackupInput{Dir: folder, Interval: "24h", Keep: &zero}, field: "backup.keep"},
		{name: "set by environment", backup: &api.DaemonBackupInput{}, locked: true, field: "backup"},
		{name: "unwritable folder", unwritable: true, field: "backup.dir"},
		{name: "apply failure", backup: &api.DaemonBackupInput{Dir: folder, Interval: "24h"}, applyErr: true, field: "backup.dir"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.unwritable && (runtime.GOOS == "windows" || os.Geteuid() == 0) {
				t.Skip("needs a folder the test user can't write to")
			}
			home, path := settingsHome(t, original)
			if tc.unwritable {
				dir := filepath.Join(home, "read-only")
				require.NoError(t, os.MkdirAll(dir, 0o700))
				require.NoError(t, os.Chmod(dir, 0o500))       // #nosec G302 -- exercise an unwritable directory
				t.Cleanup(func() { _ = os.Chmod(dir, 0o700) }) // #nosec G302 -- restore access for cleanup
				tc.backup = &api.DaemonBackupInput{Dir: dir, Interval: "24h"}
			}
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

func TestDaemonSettingsRewrite(t *testing.T) {
	zone, empty, keep := "Europe/Paris", "", 4
	clearSettings := api.DaemonSettingsInput{Timezone: &empty, Backup: &api.DaemonBackupInput{}}
	set := func(k *int) api.DaemonSettingsInput {
		return api.DaemonSettingsInput{Timezone: &zone, Backup: &api.DaemonBackupInput{Dir: "/new", Interval: "6h", Keep: k}}
	}
	for _, tc := range []struct {
		name, original      string
		input               api.DaemonSettingsInput
		wantZone            string
		wantBackup          config.BackupConfig
		wantHeader, wantWeb bool
		wantExtra           map[string]any
	}{
		{"table", "# header\ntimezone = 'UTC' # zone\n[backup]\ndir = '/old' # directory\nretain = '720h'\n[web]\nlisten = '127.0.0.1:0'\n", clearSettings, "", config.BackupConfig{}, true, true, nil},
		{"inline", "# header\ntimezone = 'UTC'\nbackup = { dir = '/old', retain = '720h' }\n[web]\nlisten = '127.0.0.1:0'\n", clearSettings, "", config.BackupConfig{}, true, true, nil},
		{"dotted", "# header\ntimezone = 'UTC'\nbackup.dir = '/old'\nbackup.retain = '720h'\n[web]\nlisten = '127.0.0.1:0'\n", clearSettings, "", config.BackupConfig{}, true, true, nil},
		{"subtable", "# header\ntimezone = 'UTC'\n[backup]\ndir = '/old'\nretain = '720h'\n[backup.extra]\nfuture = true\n[web]\nlisten = '127.0.0.1:0'\n", clearSettings, "", config.BackupConfig{}, true, true, map[string]any{"future": true}},
		{"crlf", "# header\r\ntimezone = 'UTC'\r\n[backup]\r\ndir = '/old'\r\nretain = '720h'\r\n[web]\r\nlisten = '127.0.0.1:0'\r\n", clearSettings, "", config.BackupConfig{}, true, true, nil},
		{"empty file", "", set(&keep), zone, config.BackupConfig{Dir: "/new", Interval: "6h", Retain: "4"}, false, false, nil},
		{"age retention", "[backup]\ndir = '/old'\nretain = '720h'\n[web]\nlisten = '127.0.0.1:0'\n", set(nil), zone, config.BackupConfig{Dir: "/new", Interval: "6h", Retain: "720h"}, false, true, nil},
		{"inline retention", "backup = { dir = '/old', interval = '48h', retain = '8760h' }\n", set(nil), zone, config.BackupConfig{Dir: "/new", Interval: "6h", Retain: "8760h"}, false, false, nil},
		{"dotted retention", "backup.retain = '720h'\n", set(nil), zone, config.BackupConfig{Dir: "/new", Interval: "6h", Retain: "720h"}, false, false, nil},
		{"no trailing newline", "[web]\nlisten = '127.0.0.1:0'", set(&keep), zone, config.BackupConfig{Dir: "/new", Interval: "6h", Retain: "4"}, false, true, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result, err := rewriteSettingsTOML([]byte(tc.original), tc.input)
			require.NoError(t, err)
			var doc config.DaemonConfig
			_, err = toml.Decode(string(result), &doc)
			require.NoError(t, err, string(result))
			require.Equal(t, tc.wantZone, doc.Timezone)
			require.Equal(t, tc.wantBackup, doc.Backup)
			if tc.wantHeader {
				require.Contains(t, string(result), "# header")
			}
			if tc.wantWeb {
				require.Contains(t, string(result), "listen = '127.0.0.1:0'")
			}
			if tc.wantZone == "" {
				var raw map[string]any
				_, err = toml.Decode(string(result), &raw)
				require.NoError(t, err)
				require.NotContains(t, raw, "timezone")
				if backup, ok := raw["backup"].(map[string]any); ok {
					require.NotContains(t, backup, "dir")
					require.NotContains(t, backup, "retain")
					if tc.wantExtra != nil {
						require.Equal(t, tc.wantExtra, backup["extra"])
					}
				} else {
					require.Nil(t, tc.wantExtra)
				}
			}
		})
	}
}
