package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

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
	zone = ""
	_, err = settings.Save(t.Context(), api.DaemonSettingsInput{Timezone: &zone})
	require.NoError(t, err)
	require.Empty(t, settings.Timezone())
	cfg, err = config.ReadDaemonConfig()
	require.NoError(t, err)
	require.Empty(t, cfg.Timezone)
}

func TestDaemonSettingsSaveLeavesOtherFileEditsPending(t *testing.T) {
	_, path := settingsHome(t, "timezone = 'UTC'\n[backup]\ndir = '/running'\ninterval = '1h'\n")
	initial, err := config.ReadDaemonConfig()
	require.NoError(t, err)
	var applied []config.BackupConfig
	settings := newDaemonSettings(*initial, "0123456789ab", func(cfg config.BackupConfig) error {
		applied = append(applied, cfg)
		return nil
	})
	require.NoError(t, os.WriteFile(path, []byte("timezone = 'Asia/Tokyo'\n[backup]\ndir = '/pending'\ninterval = '6h'\n"), 0o600))
	zone := "Europe/Paris"
	status, err := settings.Save(t.Context(), api.DaemonSettingsInput{Timezone: &zone})
	require.NoError(t, err)
	require.Equal(t, "/running", status.Backup.Dir)
	require.Empty(t, applied)

	require.NoError(t, os.WriteFile(path, []byte("timezone = 'Asia/Tokyo'\n[backup]\ninterval = '6h'\n"), 0o600))
	status, err = settings.Save(t.Context(), api.DaemonSettingsInput{Backup: &api.DaemonBackupInput{Interval: "1h"}})
	require.NoError(t, err)
	require.Equal(t, zone, status.Timezone)
	require.Equal(t, zone, settings.Timezone())
}

func TestDaemonSettingsSaveBackupIntervals(t *testing.T) {
	for _, tc := range []struct {
		name, current, interval string
	}{
		{"default", "", ""}, {"1h", "", "1h"}, {"6h", "", "6h"},
		{"12h", "", "12h"}, {"168h", "", "168h"},
		{"unchanged custom", "2h", "2h"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			original := ""
			current := config.BackupConfig{}
			if tc.current != "" {
				original = "[backup]\ndir = '/old'\ninterval = '2h'\n"
				current = config.BackupConfig{Dir: "/old", Interval: tc.current}
			}
			home, _ := settingsHome(t, original)
			settings := newDaemonSettings(config.DaemonConfig{Backup: current}, "0123456789ab", func(config.BackupConfig) error { return nil })
			folder, keep := filepath.Join(home, "backups"), 3
			status, err := settings.Save(t.Context(), api.DaemonSettingsInput{Backup: &api.DaemonBackupInput{Dir: folder, Interval: tc.interval, Keep: &keep}})
			require.NoError(t, err)
			wantInterval := tc.interval
			if wantInterval == "" {
				wantInterval = "24h"
			}
			require.Equal(t, api.DaemonBackupSettings{Dir: folder, Interval: wantInterval, Retain: "3"}, status.Backup)
			cfg, readErr := config.ReadDaemonConfig()
			require.NoError(t, readErr)
			require.Equal(t, config.BackupConfig{Dir: folder, Interval: tc.interval, Retain: "3"}, cfg.Backup)
		})
	}
}

func TestDaemonSettingsRefusesAndKeepsConfig(t *testing.T) {
	const original = "# config\ntimezone = 'UTC'\n[backup]\ndir = '/old'\nretain = '720h'\n"
	zero := 0
	folder := t.TempDir()
	for _, tc := range []struct {
		name            string
		zone            string
		backup          *api.DaemonBackupInput
		locked          bool
		applyErr        bool
		unwritable      bool
		field           string
		currentInterval string
		original        string
	}{
		{name: "new custom", backup: &api.DaemonBackupInput{Dir: folder, Interval: "2h"}, field: "backup.interval"},
		{name: "custom to short", backup: &api.DaemonBackupInput{Dir: folder, Interval: "1s"}, currentInterval: "2h", field: "backup.interval"},
		{name: "bad zone", zone: "No/Such_Zone", field: "timezone"},
		{name: "local zone", zone: "Local", field: "timezone"},
		{name: "relative folder", backup: &api.DaemonBackupInput{Dir: "relative", Interval: "24h"}, field: "backup.dir"},
		{name: "keep below one", backup: &api.DaemonBackupInput{Dir: folder, Interval: "24h", Keep: &zero}, field: "backup.keep"},
		{name: "set by environment", backup: &api.DaemonBackupInput{}, locked: true, field: "backup"},
		{name: "unwritable folder", unwritable: true, field: "backup.dir"},
		{name: "apply failure", backup: &api.DaemonBackupInput{Dir: folder, Interval: "24h"}, applyErr: true, field: "backup.dir"},
		{name: "unknown inline backup fields", original: "backup = { dir = '/old', interval = '1h', future = true }\n", backup: &api.DaemonBackupInput{}, field: "backup"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.unwritable && (runtime.GOOS == "windows" || os.Geteuid() == 0) {
				t.Skip("needs a folder the test user can't write to")
			}
			configText := original
			if tc.original != "" {
				configText = tc.original
			}
			if tc.currentInterval != "" {
				configText += "interval = '2h'\n"
			}
			home, path := settingsHome(t, configText)
			if tc.unwritable {
				dir := filepath.Join(home, "read-only")
				require.NoError(t, os.MkdirAll(dir, 0o700))
				require.NoError(t, os.Chmod(dir, 0o500))       // #nosec G302 -- exercise an unwritable directory
				t.Cleanup(func() { _ = os.Chmod(dir, 0o700) }) // #nosec G302 -- restore access for cleanup
				tc.backup = &api.DaemonBackupInput{Dir: dir, Interval: "24h"}
			}
			settings := newDaemonSettings(config.DaemonConfig{Timezone: "UTC", Backup: config.BackupConfig{Dir: "/old", Retain: "720h", Interval: tc.currentInterval}, Sources: map[string]string{}}, "0123456789ab", func(_ config.BackupConfig) error {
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
			require.Equal(t, configText, string(data))
			require.Equal(t, "UTC", settings.Timezone())
		})
	}
}

func TestDaemonSettingsRequireTokenIdentity(t *testing.T) {
	_, path := settingsHome(t, "[auth]\ntoken = 'shared'\n")
	t.Setenv("KATA_AUTOSTART", "")
	t.Setenv("KATA_AUTH_TOKEN", "")
	t.Setenv("KATA_AUTH_TOKEN_FILE", "")
	initial, err := config.ReadDaemonConfig()
	require.NoError(t, err)
	settings := newDaemonSettings(*initial, "0123456789ab", nil)
	restarts := 0
	settings.restart = func(context.Context) error { restarts++; return nil }

	_, err = settings.Save(t.Context(), api.DaemonSettingsInput{RequireTokenIdentity: true})

	require.NoError(t, err)
	require.Equal(t, 1, restarts)
	data, _, err := readDaemonConfig(path)
	require.NoError(t, err)
	var doc config.DaemonConfig
	_, err = toml.Decode(string(data), &doc)
	require.NoError(t, err, string(data))
	require.True(t, doc.Auth.RequireTokenIdentity)
	require.Equal(t, "shared", doc.Auth.Token)
}

func TestDaemonSettingsRequireTokenIdentityAlreadyOn(t *testing.T) {
	const original = "[auth]\ntoken = 'shared'\nrequire_token_identity = true\n"
	_, path := settingsHome(t, original)
	settings := newDaemonSettings(config.DaemonConfig{Auth: config.AuthConfig{RequireTokenIdentity: true}}, "0123456789ab", nil)
	settings.restart = func(context.Context) error {
		t.Error("restarted a server that already uses per-person tokens")
		return nil
	}

	_, err := settings.Save(t.Context(), api.DaemonSettingsInput{RequireTokenIdentity: true})

	require.NoError(t, err)
	data, _, err := readDaemonConfig(path)
	require.NoError(t, err)
	require.Equal(t, original, string(data))
}

// Contract: a refused switch leaves config.toml byte for byte.
func TestDaemonSettingsRequireTokenIdentityRefuses(t *testing.T) {
	const original = "# keep\ntimezone = 'UTC'\nauth = { token = 'shared' }\n"
	const noRestart = "This server can't restart itself, so nothing changed."
	paris := "Europe/Paris"
	for _, tc := range []struct {
		name          string
		input         api.DaemonSettingsInput
		cannotRestart bool
		restartErr    error
		env           map[string]string
		message       string
	}{
		{name: "restart check fails", restartErr: errors.New("check replacement startup: exit status 1"), message: "Kata can't restart with per-person tokens, so nothing changed. The server log has the reason."},
		{name: "cannot restart itself", cannotRestart: true, message: noRestart},
		{name: "with a time zone", input: api.DaemonSettingsInput{Timezone: &paris}, message: "switch to per-person tokens on its own"},
		{name: "with a backup", input: api.DaemonSettingsInput{Backup: &api.DaemonBackupInput{}}, message: "switch to per-person tokens on its own"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, path := settingsHome(t, original)
			for _, key := range []string{"KATA_AUTOSTART", "KATA_AUTH_TOKEN", "KATA_AUTH_TOKEN_FILE"} {
				t.Setenv(key, tc.env[key])
			}
			settings := newDaemonSettings(config.DaemonConfig{Timezone: "UTC", Auth: config.AuthConfig{Token: "shared"}}, "0123456789ab", func(config.BackupConfig) error { return nil })
			if !tc.cannotRestart {
				settings.restart = func(context.Context) error { return tc.restartErr }
			}
			tc.input.RequireTokenIdentity = true

			_, err := settings.Save(t.Context(), tc.input)

			var refusal *api.APIError
			require.ErrorAs(t, err, &refusal)
			require.Equal(t, 422, refusal.Status)
			require.Equal(t, tc.message, refusal.Message)
			data, _, err := readDaemonConfig(path)
			require.NoError(t, err)
			require.Equal(t, original, string(data))
			require.Equal(t, "UTC", settings.Timezone())
		})
	}
}

func TestRewriteTokenIdentity(t *testing.T) {
	const web = "[web]\nlisten = '127.0.0.1:0'\n"
	for _, tc := range []struct {
		name, original string
		token          string
		trustPrivate   bool
		proxyHeader    string
		comments       []string
	}{
		{name: "no auth", original: "# header\n[web]\nlisten = '127.0.0.1:0'"},
		{name: "table with comments", original: "# header\n[auth] # who can sign in\ntoken = 'shared' # keep\n" + web, token: "shared", comments: []string{"# who can sign in", "# keep"}},
		{name: "only auth.proxy", original: "# header\n[auth.proxy]\ntrusted_actor_header = 'X-Actor'\n" + web, proxyHeader: "X-Actor"},
		{name: "set to false", original: "# header\n[auth]\ntoken = 'shared'\nrequire_token_identity = false\n" + web, token: "shared"},
		{name: "dotted", original: "# header\nauth.token = 'shared'\nauth.require_token_identity = false\n" + web, token: "shared"},
		{name: "inline", original: "# header\nauth = { token = 'shared', trust_private_network = true, require_token_identity = false, proxy = { trusted_actor_header = 'X-Actor' } }\n[web]\nlisten = '127.0.0.1:0'", token: "shared", trustPrivate: true, proxyHeader: "X-Actor"},
		{name: "byte order mark", original: "\ufeff# header\n" + web},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data, err := setAuthKeyTOML([]byte(tc.original), "require_token_identity", true)

			require.NoError(t, err)
			require.Equal(t, strings.HasPrefix(tc.original, "\ufeff"), strings.HasPrefix(string(data), "\ufeff"))
			var doc config.DaemonConfig
			_, err = toml.Decode(strings.TrimPrefix(string(data), "\ufeff"), &doc)
			require.NoError(t, err, string(data))
			require.True(t, doc.Auth.RequireTokenIdentity)
			require.Equal(t, "127.0.0.1:0", doc.Web.Listen)
			require.Contains(t, string(data), "# header")
			require.Equal(t, tc.token, doc.Auth.Token)
			require.Equal(t, tc.trustPrivate, doc.Auth.TrustPrivateNetwork)
			require.Equal(t, tc.proxyHeader, doc.Auth.Proxy.TrustedActorHeader)
			for _, comment := range tc.comments {
				require.Contains(t, string(data), comment)
			}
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
		{"disabled policy", "[backup]\ndir = '/old'\ninterval = '6h'\nretain = '2160h'\n", api.DaemonSettingsInput{Backup: &api.DaemonBackupInput{Interval: "12h", Keep: &keep}}, "", config.BackupConfig{Interval: "12h", Retain: "4"}, false, false, nil},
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

// Contract: when the restart helper fails after Save returned, the switch
// is turned back off so a later restart can't apply it, and a settings edit
// made in between stays.
func TestDaemonSettingsRevertsTokenIdentityAfterHelperFails(t *testing.T) {
	_, path := settingsHome(t, "# keep\ntimezone = 'UTC'\n[auth]\ntoken = 'shared'\n")
	t.Setenv("KATA_AUTOSTART", "")
	t.Setenv("KATA_AUTH_TOKEN", "")
	t.Setenv("KATA_AUTH_TOKEN_FILE", "")
	initial, err := config.ReadDaemonConfig()
	require.NoError(t, err)
	settings := newDaemonSettings(*initial, "0123456789ab", nil)
	var helperFailed func()
	settings.restart = func(context.Context) error { helperFailed = settings.revertTokenIdentity; return nil }

	_, err = settings.Save(t.Context(), api.DaemonSettingsInput{RequireTokenIdentity: true})
	require.NoError(t, err)
	saved, _, err := readDaemonConfig(path)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, append(saved, []byte("[web]\nlisten = '127.0.0.1:0'\n")...), 0o600))

	helperFailed()

	data, _, err := readDaemonConfig(path)
	require.NoError(t, err)
	after, err := config.ReadDaemonConfig()
	require.NoError(t, err)
	require.False(t, after.Auth.RequireTokenIdentity, string(data))
	require.Equal(t, "shared", after.Auth.Token)
	require.Equal(t, "127.0.0.1:0", after.Web.Listen)
	require.Contains(t, string(data), "# keep")
}

// Contract: a server running on its saved auth-token file keeps that token as
// the per-person bootstrap token by naming the file in config.toml, and a
// failed restart removes only that line, leaving a settings edit made since.
func TestDaemonSettingsSwitchPinsPersistedToken(t *testing.T) {
	home, path := settingsHome(t, "# keep\ntimezone = 'UTC'\n")
	t.Setenv("KATA_AUTOSTART", "")
	t.Setenv("KATA_AUTH_TOKEN", "")
	t.Setenv("KATA_AUTH_TOKEN_FILE", "")
	tokenPath := filepath.Join(home, "kata", "auth-token")
	writePrivateCredentialFixture(t, tokenPath, "running\n")
	settings := newDaemonSettings(config.DaemonConfig{Auth: config.AuthConfig{Token: "running", Source: "persisted_file"}}, "0123456789ab", nil)
	var helperFailed func()
	settings.restart = func(context.Context) error { helperFailed = settings.revertTokenIdentity; return nil }

	_, err := settings.Save(t.Context(), api.DaemonSettingsInput{RequireTokenIdentity: true})
	require.NoError(t, err)
	switched, err := config.ReadDaemonConfig()
	require.NoError(t, err)
	require.True(t, switched.Auth.RequireTokenIdentity)
	require.Equal(t, "running", switched.Auth.Token)
	saved, _, err := readDaemonConfig(path)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, append(saved, []byte("[web]\nlisten = '127.0.0.1:0'\n")...), 0o600))

	helperFailed()

	data, _, err := readDaemonConfig(path)
	require.NoError(t, err)
	after, err := config.ReadDaemonConfig()
	require.NoError(t, err)
	require.False(t, after.Auth.RequireTokenIdentity, string(data))
	require.Empty(t, after.Auth.TokenFile, string(data))
	require.Equal(t, "127.0.0.1:0", after.Web.Listen)
	require.Contains(t, string(data), "# keep")
}

// Contract: a failed restart keeps an auth.token_file the administrator chose
// after the switch added its own, since rollback must preserve later edits.
func TestDaemonSettingsRevertKeepsTokenFileEditedAfterSwitch(t *testing.T) {
	home, path := settingsHome(t, "timezone = 'UTC'\n")
	t.Setenv("KATA_AUTOSTART", "")
	t.Setenv("KATA_AUTH_TOKEN", "")
	t.Setenv("KATA_AUTH_TOKEN_FILE", "")
	writePrivateCredentialFixture(t, filepath.Join(home, "kata", "auth-token"), "running\n")
	chosen := filepath.Join(home, "chosen-token")
	writePrivateCredentialFixture(t, chosen, "chosen\n")
	settings := newDaemonSettings(config.DaemonConfig{Auth: config.AuthConfig{Token: "running", Source: "persisted_file"}}, "0123456789ab", nil)
	var helperFailed func()
	settings.restart = func(context.Context) error { helperFailed = settings.revertTokenIdentity; return nil }
	_, err := settings.Save(t.Context(), api.DaemonSettingsInput{RequireTokenIdentity: true})
	require.NoError(t, err)
	saved, _, err := readDaemonConfig(path)
	require.NoError(t, err)
	edited, err := setAuthKeyTOML(saved, "token_file", chosen)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, edited, 0o600))

	helperFailed()

	data, _, err := readDaemonConfig(path)
	require.NoError(t, err)
	after, err := config.ReadDaemonConfig()
	require.NoError(t, err)
	require.False(t, after.Auth.RequireTokenIdentity, string(data))
	require.Equal(t, chosen, after.Auth.TokenFile, string(data))
}

// Contract: the switch keeps the shared token the administrator knows working,
// so it is refused when the replacement would start with a different one.
func TestDaemonSettingsRequireTokenIdentityRefusesChangedToken(t *testing.T) {
	const message = "The saved config would start Kata with a different shared token, so nothing changed."
	for _, tc := range []struct {
		name   string
		config string
	}{
		{name: "config token edited", config: "[auth]\ntoken = 'edited'\n"},
		{name: "config token removed", config: "timezone = 'UTC'\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, path := settingsHome(t, tc.config)
			t.Setenv("KATA_AUTOSTART", "")
			t.Setenv("KATA_AUTH_TOKEN", "")
			t.Setenv("KATA_AUTH_TOKEN_FILE", "")
			settings := newDaemonSettings(config.DaemonConfig{Auth: config.AuthConfig{Token: "running"}}, "0123456789ab", nil)
			restarts := 0
			settings.restart = func(context.Context) error { restarts++; return nil }

			_, err := settings.Save(t.Context(), api.DaemonSettingsInput{RequireTokenIdentity: true})

			require.Zero(t, restarts, "restarted with a token that differs from the running one")
			var refusal *api.APIError
			require.ErrorAs(t, err, &refusal)
			require.Equal(t, 422, refusal.Status)
			require.Equal(t, message, refusal.Message)
			data, _, err := readDaemonConfig(path)
			require.NoError(t, err)
			require.Equal(t, tc.config, string(data))
		})
	}
}

// Contract: an auto-started daemon whose environment carries the shared token
// may switch when config.toml holds the same token, since the restart keeps it.
func TestDaemonSettingsRequireTokenIdentityAutostartKeepsConfiguredToken(t *testing.T) {
	for _, key := range []string{"KATA_AUTH_TOKEN", "KATA_AUTH_TOKEN_FILE"} {
		t.Run(key, func(t *testing.T) {
			_, _ = settingsHome(t, "[auth]\ntoken = 'shared'\n")
			t.Setenv("KATA_AUTOSTART", "1")
			t.Setenv("KATA_AUTH_TOKEN", "")
			t.Setenv("KATA_AUTH_TOKEN_FILE", "")
			t.Setenv(key, "shared")
			settings := newDaemonSettings(config.DaemonConfig{Auth: config.AuthConfig{Token: "shared"}}, "0123456789ab", nil)
			restarts := 0
			settings.restart = func(context.Context) error { restarts++; return nil }

			_, err := settings.Save(t.Context(), api.DaemonSettingsInput{RequireTokenIdentity: true})

			require.NoError(t, err)
			require.Equal(t, 1, restarts)
		})
	}
}

// Contract: a server running on a generated auth-token file keeps that token
// as the per-person bootstrap token, and a failed restart removes the line the
// switch added.
func TestDaemonSettingsSwitchPinsGeneratedToken(t *testing.T) {
	home, path := settingsHome(t, "timezone = 'UTC'\n")
	t.Setenv("KATA_AUTOSTART", "")
	t.Setenv("KATA_AUTH_TOKEN", "")
	t.Setenv("KATA_AUTH_TOKEN_FILE", "")
	tokenPath := filepath.Join(home, "kata", "auth-token")
	writePrivateCredentialFixture(t, tokenPath, "running\n")
	settings := newDaemonSettings(config.DaemonConfig{Auth: config.AuthConfig{Token: "running", Source: "generated_file"}}, "0123456789ab", nil)
	var helperFailed func()
	settings.restart = func(context.Context) error { helperFailed = settings.revertTokenIdentity; return nil }

	_, err := settings.Save(t.Context(), api.DaemonSettingsInput{RequireTokenIdentity: true})
	require.NoError(t, err)
	switched, err := config.ReadDaemonConfig()
	require.NoError(t, err)
	require.Equal(t, tokenPath, switched.Auth.TokenFile)

	helperFailed()

	data, _, err := readDaemonConfig(path)
	require.NoError(t, err)
	after, err := config.ReadDaemonConfig()
	require.NoError(t, err)
	require.Empty(t, after.Auth.TokenFile, string(data))
}

// Contract: a token source saved in config.toml after the daemon started is
// the shared token the switch compares, so a different one is refused.
func TestDaemonSettingsSwitchRefusesTokenEnvSavedAfterStart(t *testing.T) {
	home, path := settingsHome(t, "[auth]\ntoken_env = 'KATA_TEST_ROTATED_TOKEN'\n")
	t.Setenv("KATA_AUTOSTART", "")
	t.Setenv("KATA_AUTH_TOKEN", "")
	t.Setenv("KATA_AUTH_TOKEN_FILE", "")
	t.Setenv("KATA_TEST_ROTATED_TOKEN", "rotated")
	writePrivateCredentialFixture(t, filepath.Join(home, "kata", "auth-token"), "running\n")
	settings := newDaemonSettings(config.DaemonConfig{Auth: config.AuthConfig{Token: "running", Source: "persisted_file"}}, "0123456789ab", nil)
	restarts := 0
	settings.restart = func(context.Context) error { restarts++; return nil }

	_, err := settings.Save(t.Context(), api.DaemonSettingsInput{RequireTokenIdentity: true})

	require.ErrorContains(t, err, "The saved config would start Kata with a different shared token, so nothing changed.")
	require.Zero(t, restarts)
	data, _, readErr := readDaemonConfig(path)
	require.NoError(t, readErr)
	require.NotContains(t, string(data), "token_file", string(data))
}

// Contract: a failed restart leaves an auth.token_file the administrator
// already had, even when it names the saved auth-token file.
func TestDaemonSettingsRevertKeepsConfiguredTokenFile(t *testing.T) {
	home, path := settingsHome(t, "")
	t.Setenv("KATA_AUTOSTART", "")
	t.Setenv("KATA_AUTH_TOKEN", "")
	t.Setenv("KATA_AUTH_TOKEN_FILE", "")
	tokenPath := filepath.Join(home, "kata", "auth-token")
	writePrivateCredentialFixture(t, tokenPath, "running\n")
	require.NoError(t, os.WriteFile(path, []byte("[auth]\ntoken_file = '"+filepath.ToSlash(tokenPath)+"'\n"), 0o600))
	settings := newDaemonSettings(config.DaemonConfig{Auth: config.AuthConfig{Token: "running", Source: "config"}}, "0123456789ab", nil)
	var helperFailed func()
	settings.restart = func(context.Context) error { helperFailed = settings.revertTokenIdentity; return nil }

	_, err := settings.Save(t.Context(), api.DaemonSettingsInput{RequireTokenIdentity: true})
	require.NoError(t, err)

	helperFailed()

	data, _, err := readDaemonConfig(path)
	require.NoError(t, err)
	after, err := config.ReadDaemonConfig()
	require.NoError(t, err)
	require.False(t, after.Auth.RequireTokenIdentity, string(data))
	require.Equal(t, tokenPath, after.Auth.TokenFile, string(data))
}

// Contract: a daemon started on the saved token keeps an auth.token_file the
// administrator saved for that same file before switching, even after a failed
// restart.
func TestDaemonSettingsRevertKeepsTokenFileSavedAfterStartOnSavedToken(t *testing.T) {
	home, path := settingsHome(t, "")
	t.Setenv("KATA_AUTOSTART", "")
	t.Setenv("KATA_AUTH_TOKEN", "")
	t.Setenv("KATA_AUTH_TOKEN_FILE", "")
	tokenPath := filepath.Join(home, "kata", "auth-token")
	writePrivateCredentialFixture(t, tokenPath, "running\n")
	require.NoError(t, os.WriteFile(path, []byte("[auth]\ntoken_file = '"+filepath.ToSlash(tokenPath)+"'\n"), 0o600))
	settings := newDaemonSettings(config.DaemonConfig{Auth: config.AuthConfig{Token: "running", Source: "persisted_file"}}, "0123456789ab", nil)
	var helperFailed func()
	settings.restart = func(context.Context) error { helperFailed = settings.revertTokenIdentity; return nil }

	_, err := settings.Save(t.Context(), api.DaemonSettingsInput{RequireTokenIdentity: true})
	require.NoError(t, err)

	helperFailed()

	data, _, err := readDaemonConfig(path)
	require.NoError(t, err)
	after, err := config.ReadDaemonConfig()
	require.NoError(t, err)
	require.False(t, after.Auth.RequireTokenIdentity, string(data))
	require.Equal(t, tokenPath, after.Auth.TokenFile, string(data))
}
