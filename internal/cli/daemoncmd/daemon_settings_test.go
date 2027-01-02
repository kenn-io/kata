package daemoncmd

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/client"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/docbank/docbanktest"
)

// settingsHome points KATA_HOME at a temporary folder with config.toml
// holding original, and clears the backup environment.
func settingsHome(t *testing.T, original string) (string, string) {
	t.Helper()
	home := clitest.ClearLocalEmbeddingsEnv(t)
	t.Setenv("KATA_HOME", filepath.Join(home, "kata"))
	// Settings report the Docbank on this machine; hide any real one.
	t.Setenv("DOCBANK_HOME", filepath.Join(home, "docbank"))
	t.Setenv("PATH", t.TempDir())
	for _, key := range []string{"KATA_BACKUP_DIR", "KATA_BACKUP_INTERVAL", "KATA_BACKUP_RETAIN"} {
		t.Setenv(key, "")
	}
	path := filepath.Join(home, "kata", "config.toml")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(t, os.WriteFile(path, []byte(original), 0o600))
	return home, path
}

func TestDaemonSettingsSaveAppliesWithoutRestart(t *testing.T) {
	home, _ := settingsHome(t, "timezone = 'UTC'\n[backup]\ndir = '~/old'\nretain = '720h'\n")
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

	// Once a backup folder is established, removing its storage subdirectory
	// (such as unmounting a drive over a writable mount point) causes saving an
	// interval change for the same folder to refuse instead of recreating it.
	prepared := true
	settings.backupPrepared = func() bool { return prepared }
	require.NoError(t, os.Remove(filepath.Join(folder, "0123456789ab")))
	_, err = settings.Save(t.Context(), api.DaemonSettingsInput{Backup: &api.DaemonBackupInput{Dir: folder, Interval: "6h", Keep: &keep}})
	require.Error(t, err)
	_, statErr := os.Stat(filepath.Join(folder, "0123456789ab"))
	require.True(t, os.IsNotExist(statErr), "must not recreate an established storage subdirectory when keeping the same folder")

	// When the folder was not yet established at startup (e.g. a drive
	// connected later), saving an interval change creates the subdirectory.
	prepared = false
	status, err = settings.Save(t.Context(), api.DaemonSettingsInput{Backup: &api.DaemonBackupInput{Dir: folder, Interval: "6h", Keep: &keep}})
	require.NoError(t, err)
	_, err = os.Stat(filepath.Join(folder, "0123456789ab"))
	require.NoError(t, err)
	require.Equal(t, "6h", status.Backup.Interval)

	status, err = settings.Save(t.Context(), api.DaemonSettingsInput{Backup: &api.DaemonBackupInput{}})
	require.NoError(t, err)
	require.Equal(t, api.DaemonBackupSettings{Interval: "6h", Retain: "3"}, status.Backup, "a blank folder turns backups off")
	require.Equal(t, config.BackupConfig{Interval: "6h", Retain: "3"}, applied[len(applied)-1])
	zone = ""
	_, err = settings.Save(t.Context(), api.DaemonSettingsInput{Timezone: &zone})
	require.NoError(t, err)
	require.Empty(t, settings.Timezone())
	cfg, err = config.ReadDaemonConfig()
	require.NoError(t, err)
	require.Empty(t, cfg.Timezone)
}

func TestDaemonSettingsSaveLeavesOtherFileEditsPending(t *testing.T) {
	home, path := settingsHome(t, "timezone = 'UTC'\n[backup]\ndir = '~/running'\ninterval = '1h'\n")
	initial, err := config.ReadDaemonConfig()
	require.NoError(t, err)
	var applied []config.BackupConfig
	settings := newDaemonSettings(*initial, "0123456789ab", func(cfg config.BackupConfig) error {
		applied = append(applied, cfg)
		return nil
	})
	require.NoError(t, os.WriteFile(path, []byte("timezone = 'Asia/Tokyo'\n[backup]\ndir = '~/pending'\ninterval = '6h'\n"), 0o600))
	zone := "Europe/Paris"
	status, err := settings.Save(t.Context(), api.DaemonSettingsInput{Timezone: &zone})
	require.NoError(t, err)
	require.Equal(t, filepath.Join(home, "running"), status.Backup.Dir)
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
			data, _, err := cli.ReadDaemonConfig(path)
			require.NoError(t, err)
			require.Equal(t, configText, string(data))
			require.Equal(t, "UTC", settings.Timezone())
		})
	}
}

func TestDaemonSettingsRequireTokenIdentityAlreadyOn(t *testing.T) {
	const original = "[auth]\ntoken = 'shared'\nrequire_token_identity = true\n"
	_, path := settingsHome(t, original)
	settings := newDaemonSettings(config.DaemonConfig{Auth: config.AuthConfig{Token: "shared", RequireTokenIdentity: true}}, "0123456789ab", nil)
	settings.restart = func(context.Context) error {
		t.Error("restarted a server that already uses per-person tokens")
		return nil
	}

	_, err := settings.Save(t.Context(), api.DaemonSettingsInput{RequireTokenIdentity: true})

	require.NoError(t, err)
	data, _, err := cli.ReadDaemonConfig(path)
	require.NoError(t, err)
	require.Equal(t, original, string(data))
}

// Contract: a refused switch leaves config.toml byte for byte.
func TestDaemonSettingsRequireTokenIdentityRefuses(t *testing.T) {
	const original = "# keep\ntimezone = 'UTC'\nauth = { token = 'shared' }\n"
	const noRestart = "This server can't restart itself, so nothing changed."
	const changedSharedAuth = "The saved config would start Kata with a different shared token, so nothing changed."
	paris := "Europe/Paris"
	for _, tc := range []struct {
		name          string
		input         api.DaemonSettingsInput
		cannotRestart bool
		restartErr    error
		message       string
		details       any    // the reason behind message, when there is one
		config        string // config.toml before the save; original when empty
		source        string // how the running token was loaded
	}{
		{name: "restart check fails", restartErr: errors.New("check replacement startup: exit status 1: kata: storage is read-only"), message: "Couldn't switch to per-person tokens. Nothing changed.", details: "storage is read-only"},
		{name: "cannot restart itself", cannotRestart: true, message: noRestart},
		{name: "with a time zone", input: api.DaemonSettingsInput{Timezone: &paris}, message: "switch to per-person tokens on its own"},
		{name: "with a backup", input: api.DaemonSettingsInput{Backup: &api.DaemonBackupInput{}}, message: "switch to per-person tokens on its own"},
		{name: "with Docbank", input: api.DaemonSettingsInput{ConnectDocbank: true}, message: "switch to per-person tokens on its own"},
		{name: "config token edited", config: "[auth]\ntoken = 'edited'\n", message: changedSharedAuth},
		{name: "config token removed", config: "timezone = 'UTC'\n", message: changedSharedAuth},
		{name: "token env saved after start", config: "[auth]\ntoken_env = 'KATA_TEST_ROTATED_TOKEN'\n", source: "persisted_file", message: changedSharedAuth},
	} {
		t.Run(tc.name, func(t *testing.T) {
			text := cmp.Or(tc.config, original)
			home, path := settingsHome(t, text)
			t.Setenv("KATA_TEST_ROTATED_TOKEN", "rotated")
			if tc.source == "persisted_file" {
				clitest.WritePrivateCredentialFixture(t, filepath.Join(home, "kata", "auth-token"), "shared\n")
			}
			for _, key := range []string{"KATA_AUTOSTART", "KATA_AUTH_TOKEN", "KATA_AUTH_TOKEN_FILE"} {
				t.Setenv(key, "")
			}
			settings := newDaemonSettings(config.DaemonConfig{Timezone: "UTC", Auth: config.AuthConfig{Token: "shared", Source: tc.source}}, "0123456789ab", func(config.BackupConfig) error { return nil })
			restarts := 0
			if !tc.cannotRestart {
				settings.restart = func(context.Context) error { restarts++; return tc.restartErr }
			}
			tc.input.RequireTokenIdentity = true

			_, err := settings.Save(t.Context(), tc.input)

			var refusal *api.APIError
			require.ErrorAs(t, err, &refusal)
			require.Equal(t, 422, refusal.Status)
			require.Contains(t, refusal.Message, tc.message)
			require.Equal(t, tc.details, refusal.Data["details"])
			data, _, err := cli.ReadDaemonConfig(path)
			require.NoError(t, err)
			require.Equal(t, text, string(data))
			require.Equal(t, "UTC", settings.Timezone())
			if tc.message == changedSharedAuth {
				require.Zero(t, restarts, "restarted with a token that differs from the running one")
			}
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

func TestDaemonSettingsReportsDocbank(t *testing.T) {
	canRestart := func(func(error, string), ...string) error { return nil }
	for _, tc := range []struct {
		name, config   string
		found, restart bool
		want           func(vault string) api.DaemonDocbankSettings
	}{
		{"found", "", true, true, func(vault string) api.DaemonDocbankSettings {
			return api.DaemonDocbankSettings{Vault: vault, CanConnect: true}
		}},
		{"connected", "[docbank]\nlocal = true\n", true, true, func(string) api.DaemonDocbankSettings {
			return api.DaemonDocbankSettings{Connected: true, CanConnect: true}
		}},
		{"cannot restart", "", true, false, func(vault string) api.DaemonDocbankSettings {
			return api.DaemonDocbankSettings{Vault: vault}
		}},
		// A service manager owns the daemon, so setup's restart would not take effect.
		{"socket activation", "socket_activation = 'systemd'\n", true, true, func(vault string) api.DaemonDocbankSettings {
			return api.DaemonDocbankSettings{Vault: vault}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home, _ := settingsHome(t, tc.config)
			vault := filepath.Join(home, "docbank")
			if tc.found {
				require.NoError(t, os.Mkdir(vault, 0o700))
				docbanktest.New(t).Publish(t, vault)
			}
			cfg, err := config.ReadDaemonConfig()
			require.NoError(t, err)
			settings := newDaemonSettings(*cfg, "0123456789ab", nil)
			if tc.restart {
				settings.startHelper = canRestart
			}

			status, err := settings.Status(t.Context())

			require.NoError(t, err)
			require.Equal(t, tc.want(vault), status.Docbank)
		})
	}
}

func TestDaemonSettingsConnectDocbankRunsSetupOnce(t *testing.T) {
	_, path := settingsHome(t, "timezone = 'UTC' # keep\n")
	cfg, err := config.ReadDaemonConfig()
	require.NoError(t, err)
	settings := newDaemonSettings(*cfg, "0123456789ab", nil)
	var runs [][]string
	var exit func(error, string)
	settings.startHelper = func(exited func(error, string), args ...string) error {
		runs, exit = append(runs, args), exited
		return nil
	}
	connect := api.DaemonSettingsInput{ConnectDocbank: true}

	for range 2 {
		status, err := settings.Save(t.Context(), connect)
		require.NoError(t, err)
		require.True(t, status.Docbank.Connecting)
	}

	require.Equal(t, [][]string{{"docbank", "setup", "--yes"}}, runs)
	saved, err := os.ReadFile(path) //nolint:gosec // test-owned path
	require.NoError(t, err)
	require.Equal(t, "timezone = 'UTC' # keep\n", string(saved))

	exit(errors.New("exit status 1"), "warning\nkata: cannot use the Docbank on this machine\n\n")
	status, err := settings.Status(t.Context())
	require.NoError(t, err)
	require.False(t, status.Docbank.Connecting)
	require.Equal(t, "cannot use the Docbank on this machine", status.Docbank.Error)

	status, err = settings.Save(t.Context(), connect)
	require.NoError(t, err)
	require.True(t, status.Docbank.Connecting, "a failed setup can be retried")
	require.Empty(t, status.Docbank.Error)
	require.Len(t, runs, 2)

	// Setup whose restart failed restores config.toml after the log is named.
	settings.dataDir = t.TempDir()
	logPath := filepath.Join(settings.dataDir, "daemon.log")
	require.NoError(t, os.WriteFile(logPath, nil, 0o600))
	restart := client.WithDaemonLog(errors.New("restart failed: unknown key"), settings.dataDir, -1)
	exit(errors.New("exit status 1"), fmt.Sprintf("kata: %v; configuration restored\n", restart))
	status, err = settings.Status(t.Context())
	require.NoError(t, err)
	require.Equal(t, "restart failed: unknown key; configuration restored; inspect "+logPath, status.Docbank.Error)
}

func TestDaemonSettingsConnectDocbankWhenConnectedRunsNothing(t *testing.T) {
	settingsHome(t, "[docbank]\nlocal = true\n")
	cfg, err := config.ReadDaemonConfig()
	require.NoError(t, err)
	settings := newDaemonSettings(*cfg, "0123456789ab", nil)
	var runs [][]string
	settings.startHelper = func(_ func(error, string), args ...string) error {
		runs = append(runs, args)
		return nil
	}

	status, err := settings.Save(t.Context(), api.DaemonSettingsInput{ConnectDocbank: true})

	require.NoError(t, err)
	require.True(t, status.Docbank.Connected)
	require.False(t, status.Docbank.Connecting)
	require.Empty(t, runs)
}

// Setup exits cleanly without restarting when config.toml already has the section, so Settings restarts the daemon that asked, and only that one.
func TestDaemonSettingsConnectDocbankRestartsWhenSetupLeavesDaemonRunning(t *testing.T) {
	settingsHome(t, "")
	cfg, err := config.ReadDaemonConfig()
	require.NoError(t, err)
	settings := newDaemonSettings(*cfg, "0123456789ab", nil)
	settings.generation = "4242.1700000000000000000"
	var runs [][]string
	var exits []func(error, string)
	settings.startHelper = func(exited func(error, string), args ...string) error {
		runs, exits = append(runs, args), append(exits, exited)
		return nil
	}
	_, err = settings.Save(t.Context(), api.DaemonSettingsInput{ConnectDocbank: true})
	require.NoError(t, err)

	exits[0](nil, "Docbank attachments are already set up\n")

	status, err := settings.Status(t.Context())
	require.NoError(t, err)
	require.True(t, status.Docbank.Connecting)
	require.Empty(t, status.Docbank.Error)
	require.Equal(t, [][]string{{"docbank", "setup", "--yes"}, {"daemon", "restart", "--generation", "4242.1700000000000000000"}}, runs)

	settings.dataDir = t.TempDir()
	logPath := filepath.Join(settings.dataDir, "daemon.log")
	require.NoError(t, os.WriteFile(logPath, nil, 0o600))
	exits[1](errors.New("exit status 1"),
		"restarting\nkata: another restart is running\nhint: run \"kata daemon restart --help\"\n")

	status, err = settings.Status(t.Context())
	require.NoError(t, err)
	require.False(t, status.Docbank.Connecting)
	require.Equal(t, "another restart is running; inspect "+logPath, status.Docbank.Error)
}

func TestDaemonSettingsConnectDocbankCannotStart(t *testing.T) {
	for _, tc := range []struct {
		name string
		fail string
	}{{"restart", "daemon"}, {"setup", "docbank"}, {"no restart", ""}} {
		t.Run(tc.name, func(t *testing.T) {
			settingsHome(t, "")
			settings := newDaemonSettings(config.DaemonConfig{}, "0123456789ab", nil)
			settings.dataDir = t.TempDir()
			logPath := filepath.Join(settings.dataDir, "daemon.log")
			require.NoError(t, os.WriteFile(logPath, nil, 0o600))
			var setupExited func(error, string)
			if tc.fail != "" {
				settings.startHelper = func(exited func(error, string), args ...string) error {
					if args[0] == tc.fail {
						return errors.New("no such file")
					}
					setupExited = exited
					return nil
				}
			}
			status, err := settings.Save(t.Context(), api.DaemonSettingsInput{ConnectDocbank: true})
			if tc.fail == "" {
				requireSettingsField(t, err, "connect_docbank")
				return
			}
			require.NoError(t, err)
			if tc.fail == "daemon" {
				setupExited(nil, "")
				status, err = settings.Status(t.Context())
				require.NoError(t, err)
			}
			require.False(t, status.Docbank.Connecting)
			require.Equal(t, "no such file; inspect "+logPath, status.Docbank.Error)
		})
	}
}

func requireSettingsField(t *testing.T, err error, field string) {
	t.Helper()
	apiErr, ok := errors.AsType[*api.APIError](err)
	require.True(t, ok, "%v", err)
	require.Equal(t, 422, apiErr.Status)
	require.Equal(t, map[string]any{"field": field}, apiErr.Data)
}

// Contract: an auto-started daemon ignores its environment's token in
// per-person mode, so the switch passes when config.toml holds the running
// token even though the environment carries a different one.
func TestDaemonSettingsRequireTokenIdentityAutostartKeepsConfiguredToken(t *testing.T) {
	for _, key := range []string{"KATA_AUTH_TOKEN", "KATA_AUTH_TOKEN_FILE"} {
		t.Run(key, func(t *testing.T) {
			home, _ := settingsHome(t, "[auth]\ntoken = 'shared'\n")
			t.Setenv("KATA_AUTOSTART", "1")
			t.Setenv("KATA_AUTH_TOKEN", "")
			t.Setenv("KATA_AUTH_TOKEN_FILE", "")
			envToken := "client-token"
			if key == "KATA_AUTH_TOKEN_FILE" {
				envToken = filepath.Join(home, "client-token")
				clitest.WritePrivateCredentialFixture(t, envToken, "client-token\n")
			}
			t.Setenv(key, envToken)
			settings := newDaemonSettings(config.DaemonConfig{Auth: config.AuthConfig{Token: "shared"}}, "0123456789ab", nil)
			restarts := 0
			settings.restart = func(context.Context) error { restarts++; return nil }

			_, err := settings.Save(t.Context(), api.DaemonSettingsInput{RequireTokenIdentity: true})

			require.NoError(t, err)
			require.Equal(t, 1, restarts)
		})
	}
}

// Contract: reverting a switch turns the flag back off and removes only the
// auth.token_file line the switch added, leaving settings edited since and any
// token_file the administrator saved or chose.
func TestDaemonSettingsRevertTokenIdentity(t *testing.T) {
	for _, tc := range []struct {
		name      string
		source    string
		savedFile bool   // config.toml already names the saved token file
		chosen    bool   // the administrator names another file after the switch
		pinned    bool   // the switch names the saved token file itself
		wantFile  string // "", "saved", or "chosen" after the revert
		editMade  bool   // a settings edit lands between the switch and the revert
	}{
		{name: "config token adds no pin", source: "config", editMade: true},
		{name: "persisted token file", source: "persisted_file", pinned: true},
		{name: "generated token file", source: "generated_file", pinned: true},
		{name: "saved token file kept", source: "persisted_file", savedFile: true, wantFile: "saved"},
		{name: "token file edited after the switch kept", source: "persisted_file", chosen: true, pinned: true, wantFile: "chosen"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, path := settingsHome(t, "# keep\ntimezone = 'UTC'\n[auth]\ntoken = 'running'\n")
			t.Setenv("KATA_AUTOSTART", "")
			t.Setenv("KATA_AUTH_TOKEN", "")
			t.Setenv("KATA_AUTH_TOKEN_FILE", "")
			home := filepath.Dir(filepath.Dir(path))
			tokenPath := filepath.Join(home, "kata", "auth-token")
			clitest.WritePrivateCredentialFixture(t, tokenPath, "running\n")
			chosen := filepath.Join(home, "chosen-token")
			clitest.WritePrivateCredentialFixture(t, chosen, "chosen\n")
			if tc.source != "config" {
				require.NoError(t, os.WriteFile(path, []byte("# keep\ntimezone = 'UTC'\n"), 0o600))
			}
			if tc.savedFile {
				require.NoError(t, os.WriteFile(path, []byte("[auth]\ntoken_file = '"+filepath.ToSlash(tokenPath)+"'\n"), 0o600))
			}
			settings := newDaemonSettings(config.DaemonConfig{Auth: config.AuthConfig{Token: "running", Source: tc.source}}, "0123456789ab", nil)
			var revert func()
			restarts := 0
			settings.restart = func(context.Context) error { restarts++; revert = settings.revertTokenIdentity; return nil }

			_, err := settings.Save(t.Context(), api.DaemonSettingsInput{RequireTokenIdentity: true})
			require.NoError(t, err)
			require.Equal(t, 1, restarts)
			switched, err := config.ReadDaemonConfig()
			require.NoError(t, err)
			require.True(t, switched.Auth.RequireTokenIdentity)
			require.Equal(t, "running", switched.Auth.Token)
			if tc.pinned {
				require.Equal(t, tokenPath, switched.Auth.TokenFile)
			}
			saved, _, err := cli.ReadDaemonConfig(path)
			require.NoError(t, err)
			if tc.chosen {
				saved, err = setAuthKeyTOML(saved, "token_file", chosen)
				require.NoError(t, err)
			}
			if tc.editMade {
				saved = append(saved, []byte("[web]\nlisten = '127.0.0.1:0'\n")...)
			}
			require.NoError(t, os.WriteFile(path, saved, 0o600))

			revert()

			data, _, err := cli.ReadDaemonConfig(path)
			require.NoError(t, err)
			after, err := config.ReadDaemonConfig()
			require.NoError(t, err)
			require.False(t, after.Auth.RequireTokenIdentity, string(data))
			want := map[string]string{"": "", "saved": tokenPath, "chosen": chosen}[tc.wantFile]
			require.Equal(t, filepath.ToSlash(want), filepath.ToSlash(after.Auth.TokenFile), string(data))
			if tc.editMade {
				require.Equal(t, "running", after.Auth.Token)
				require.Equal(t, "127.0.0.1:0", after.Web.Listen)
				require.Contains(t, string(data), "# keep")
			}
		})
	}
}
