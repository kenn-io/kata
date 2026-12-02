package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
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
	initial, err := config.ReadDaemonConfig()
	require.NoError(t, err)
	var applied []config.BackupConfig
	settings := newDaemonSettings(*initial, "0123456789ab", func(cfg config.BackupConfig) error {
		applied = append(applied, cfg)
		return nil
	})
	var zones []string
	settings.recurrences = func(zone string) error { zones = append(zones, zone); return nil }
	var notified []string
	settings.notifyRecurrences = func() { notified = append(notified, settings.Timezone()) }
	zone, keep, folder := "America/New_York", 3, filepath.Join(home, "backups")

	status, err := settings.Save(t.Context(), api.DaemonSettingsInput{Timezone: &zone, Backup: &api.DaemonBackupInput{Dir: folder + " ", Interval: "24h", Keep: &keep}})

	require.NoError(t, err)
	_, err = os.Stat(filepath.Join(folder, "0123456789ab"))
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
	require.Equal(t, api.DaemonBackupSettings{Interval: "24h", Retain: "3"}, status.Backup, "a blank folder turns backups off")
	require.Equal(t, config.BackupConfig{Interval: "24h", Retain: "3"}, applied[len(applied)-1])
	require.Equal(t, []string{"America/New_York"}, zones)
	zone = ""
	_, err = settings.Save(t.Context(), api.DaemonSettingsInput{Timezone: &zone})
	require.NoError(t, err)
	require.Equal(t, []string{"America/New_York", ""}, zones)
	require.Equal(t, zones, notified)
}

func TestDaemonSettingsSaveBackupIntervals(t *testing.T) {
	for _, tc := range []struct {
		name, current, interval string
		valid                   bool
	}{
		{"default", "", "", true}, {"1h", "", "1h", true}, {"6h", "", "6h", true},
		{"12h", "", "12h", true}, {"24h", "", "24h", true}, {"168h", "", "168h", true},
		{"new custom", "", "2h", false}, {"unchanged custom", "2h", "2h", true}, {"custom to short", "2h", "1s", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			original := ""
			current := config.BackupConfig{}
			if tc.current != "" {
				original = "[backup]\ndir = '/old'\ninterval = '2h'\n"
				current = config.BackupConfig{Dir: "/old", Interval: tc.current}
			}
			home, path := settingsHome(t, original)
			settings := newDaemonSettings(config.DaemonConfig{Backup: current}, "0123456789ab", func(config.BackupConfig) error { return nil })
			folder, keep := filepath.Join(home, "backups"), 3
			status, err := settings.Save(t.Context(), api.DaemonSettingsInput{Backup: &api.DaemonBackupInput{Dir: folder, Interval: tc.interval, Keep: &keep}})
			if tc.valid {
				require.NoError(t, err)
				wantInterval := tc.interval
				if wantInterval == "" {
					wantInterval = "24h"
				}
				require.Equal(t, api.DaemonBackupSettings{Dir: folder, Interval: wantInterval, Retain: "3"}, status.Backup)
				cfg, readErr := config.ReadDaemonConfig()
				require.NoError(t, readErr)
				require.Equal(t, config.BackupConfig{Dir: folder, Interval: tc.interval, Retain: "3"}, cfg.Backup)
				return
			}
			var validation *api.APIError
			require.ErrorAs(t, err, &validation)
			require.Equal(t, 422, validation.Status)
			require.Equal(t, "backup.interval", validation.Data["field"])
			data, _, readErr := readDaemonConfig(path)
			require.NoError(t, readErr)
			require.Equal(t, original, string(data))
		})
	}
}

func TestDaemonSettingsRefusesAndKeepsConfig(t *testing.T) {
	const original = "# config\ntimezone = 'UTC'\n[backup]\ndir = '/old'\nretain = '720h'\n"
	zero := 0
	folder := t.TempDir()
	for _, tc := range []struct {
		name          string
		zone          string
		backup        *api.DaemonBackupInput
		locked        bool
		applyErr      bool
		recurrenceErr bool
		unwritable    bool
		field         string
	}{
		{name: "bad zone", zone: "No/Such_Zone", field: "timezone"},
		{name: "local zone", zone: "Local", field: "timezone"},
		{name: "relative folder", backup: &api.DaemonBackupInput{Dir: "relative", Interval: "24h"}, field: "backup.dir"},
		{name: "keep below one", backup: &api.DaemonBackupInput{Dir: folder, Interval: "24h", Keep: &zero}, field: "backup.keep"},
		{name: "set by environment", backup: &api.DaemonBackupInput{}, locked: true, field: "backup"},
		{name: "unwritable folder", unwritable: true, field: "backup.dir"},
		{name: "apply failure", backup: &api.DaemonBackupInput{Dir: folder, Interval: "24h"}, applyErr: true, field: "backup.dir"},
		{name: "recurrence failure", zone: "Europe/Paris", backup: &api.DaemonBackupInput{Dir: folder, Interval: "24h"}, recurrenceErr: true},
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
			var applied []config.BackupConfig
			settings := newDaemonSettings(config.DaemonConfig{Timezone: "UTC", Backup: config.BackupConfig{Dir: "/old", Retain: "720h"}, Sources: map[string]string{}}, "0123456789ab", func(cfg config.BackupConfig) error {
				applied = append(applied, cfg)
				if tc.applyErr {
					return errors.New("backup directory: permission denied")
				}
				return nil
			})
			failure := errors.New("recurrence update failed")
			if tc.recurrenceErr {
				settings.recurrences = func(string) error { return failure }
			}
			if tc.locked {
				settings.config.Sources["backup_dir"] = "KATA_BACKUP_DIR"
			}
			var zone *string
			if tc.zone != "" {
				zone = &tc.zone
			}
			_, saveErr := settings.Save(t.Context(), api.DaemonSettingsInput{Timezone: zone, Backup: tc.backup})
			var validation *api.APIError
			if tc.recurrenceErr {
				require.ErrorIs(t, saveErr, failure)
				require.NotErrorAs(t, saveErr, &validation)
				require.Equal(t, []config.BackupConfig{{Dir: folder, Interval: "24h", Retain: "720h"}, {Dir: "/old", Retain: "720h"}}, applied)
			} else {
				require.ErrorAs(t, saveErr, &validation)
				require.Equal(t, 422, validation.Status)
				require.Equal(t, tc.field, validation.Data["field"])
			}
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
		{"table", "# header\ntimezone = 'UTC' # zone\n[backup]\ndir = '/old' # directory\nretain = '720h'\n[web]\nlisten = '127.0.0.1:0'\n", clearSettings, "", config.BackupConfig{Retain: "720h"}, true, true, nil},
		{"inline", "# header\ntimezone = 'UTC'\nbackup = { dir = '/old', retain = '720h' }\n[web]\nlisten = '127.0.0.1:0'\n", clearSettings, "", config.BackupConfig{Retain: "720h"}, true, true, nil},
		{"dotted", "# header\ntimezone = 'UTC'\nbackup.dir = '/old'\nbackup.retain = '720h'\n[web]\nlisten = '127.0.0.1:0'\n", clearSettings, "", config.BackupConfig{Retain: "720h"}, true, true, nil},
		{"subtable", "# header\ntimezone = 'UTC'\n[backup]\ndir = '/old'\nretain = '720h'\n[backup.extra]\nfuture = true\n[web]\nlisten = '127.0.0.1:0'\n", clearSettings, "", config.BackupConfig{Retain: "720h"}, true, true, map[string]any{"future": true}},
		{"crlf", "# header\r\ntimezone = 'UTC'\r\n[backup]\r\ndir = '/old'\r\nretain = '720h'\r\n[web]\r\nlisten = '127.0.0.1:0'\r\n", clearSettings, "", config.BackupConfig{Retain: "720h"}, true, true, nil},
		{"control character", "", api.DaemonSettingsInput{Backup: &api.DaemonBackupInput{Dir: "/example/backup\aarchive", Interval: "24h"}}, "", config.BackupConfig{Dir: "/example/backup\aarchive", Interval: "24h"}, false, false, nil},
		{"empty file", "", set(&keep), zone, config.BackupConfig{Dir: "/new", Interval: "6h", Retain: "4"}, false, false, nil},
		{"age retention", "[backup]\ndir = '/old'\nretain = '720h'\n[web]\nlisten = '127.0.0.1:0'\n", set(nil), zone, config.BackupConfig{Dir: "/new", Interval: "6h", Retain: "720h"}, false, true, nil},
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
				if backup, ok := raw["backup"].(map[string]any); ok && tc.input.Backup.Dir == "" {
					require.NotContains(t, backup, "dir")
					if tc.wantExtra != nil {
						require.Equal(t, tc.wantExtra, backup["extra"])
					}
				} else if !ok {
					require.Nil(t, tc.wantExtra)
				}
			}
		})
	}
}

func TestDaemonSettingsKeepsBackupPolicyWhenDisabled(t *testing.T) {
	settingsHome(t, "[backup]\ndir = '/old'\ninterval = '6h'\nretain = '2160h'\n")
	cfg, err := config.ReadDaemonConfig()
	require.NoError(t, err)
	s := newDaemonSettings(*cfg, "012345abcdef", func(config.BackupConfig) error { return nil })
	_, err = s.Save(t.Context(), api.DaemonSettingsInput{Backup: &api.DaemonBackupInput{}})
	require.NoError(t, err)
	disabled, err := config.ReadDaemonConfig()
	require.NoError(t, err)
	require.Equal(t, config.BackupConfig{Interval: "6h", Retain: "2160h"}, disabled.Backup)
	got, err := s.Save(t.Context(), api.DaemonSettingsInput{Backup: &api.DaemonBackupInput{Dir: t.TempDir(), Interval: "6h"}})
	require.NoError(t, err)
	require.Equal(t, "2160h", got.Backup.Retain)
	keep := 5
	_, err = s.Save(t.Context(), api.DaemonSettingsInput{Backup: &api.DaemonBackupInput{Interval: "12h", Keep: &keep}})
	require.NoError(t, err)
	disabled, err = config.ReadDaemonConfig()
	require.NoError(t, err)
	require.Equal(t, config.BackupConfig{Interval: "12h", Retain: "5"}, disabled.Backup)
	_, err = s.Save(t.Context(), api.DaemonSettingsInput{Backup: &api.DaemonBackupInput{Interval: "invalid"}})
	require.Error(t, err)
	keep = 0
	_, err = s.Save(t.Context(), api.DaemonSettingsInput{Backup: &api.DaemonBackupInput{Keep: &keep}})
	require.Error(t, err)
}

func TestDaemonSettingsReloadsPeer(t *testing.T) {
	settingsHome(t, "timezone = 'UTC'\n")
	cfg, err := config.ReadDaemonConfig()
	require.NoError(t, err)
	var applied config.BackupConfig
	peer := newDaemonSettings(*cfg, "fedcba543210", func(cfg config.BackupConfig) error { applied = cfg; return nil })
	s := newDaemonSettings(*cfg, "012345abcdef", func(config.BackupConfig) error { return nil })
	s.notifyPeers = func() { require.NoError(t, peer.Reload()) }
	zone := "Europe/Paris"
	dir := t.TempDir()
	_, err = s.Save(t.Context(), api.DaemonSettingsInput{Timezone: &zone, Backup: &api.DaemonBackupInput{Dir: dir, Interval: "6h"}})
	require.NoError(t, err)
	require.Equal(t, zone, peer.Timezone())
	require.Equal(t, dir, applied.Dir)
	require.Equal(t, "6h", applied.Interval)
}

func TestDaemonSettingsConcurrentSaves(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(fmt.Sprint(fail), func(t *testing.T) {
			_, _ = settingsHome(t, "timezone = 'UTC'\n")
			initial, err := config.ReadDaemonConfig()
			require.NoError(t, err)
			entered, release := make(chan struct{}), make(chan struct{})
			a := newDaemonSettings(*initial, "0123456789ab", func(config.BackupConfig) error { return nil })
			a.recurrences = func(string) error {
				close(entered)
				<-release
				if fail {
					return errors.New("apply failed")
				}
				return nil
			}
			b := newDaemonSettings(*initial, "0123456789ab", func(config.BackupConfig) error { return nil })
			first, second := make(chan error, 1), make(chan error, 1)
			zone := "Europe/Paris"
			go func() { _, err := a.Save(t.Context(), api.DaemonSettingsInput{Timezone: &zone}); first <- err }()
			<-entered
			go func() {
				_, err := b.Save(t.Context(), api.DaemonSettingsInput{Backup: &api.DaemonBackupInput{Interval: "1h"}})
				second <- err
			}()
			select {
			case err := <-second:
				t.Fatalf("second save finished before first: %v", err)
			case <-time.After(100 * time.Millisecond): //nolint:kennlint // deadlinetest: confirm the second real file lock remains blocked.
			}
			close(release)
			err = <-first
			if fail {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			require.NoError(t, <-second)
			cfg, err := config.ReadDaemonConfig()
			require.NoError(t, err)
			require.Equal(t, "1h", cfg.Backup.Interval)
			if fail {
				require.Equal(t, "UTC", cfg.Timezone)
			} else {
				require.Equal(t, zone, cfg.Timezone)
			}
		})
	}
}
