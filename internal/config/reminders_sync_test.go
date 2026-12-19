package config_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/config"
)

func TestNormalizeRemindersSyncConfigDeduplicatesLists(t *testing.T) {
	got, err := config.NormalizeRemindersSyncConfig(config.RemindersSyncConfig{
		AllowedListIDs: []string{"list/a", "list/a", "list:b"},
	})
	require.NoError(t, err)
	require.Equal(t, []string{"list/a", "list:b"}, got.AllowedListIDs)
	require.True(t, got.RemindersListAllowed("list/a"))
	require.False(t, got.RemindersListAllowed("other"))
}

func TestNormalizeRemindersSyncConfigEmptyAllowlistDeniesAccess(t *testing.T) {
	got, err := config.NormalizeRemindersSyncConfig(config.RemindersSyncConfig{AllowedListIDs: []string{}})
	require.NoError(t, err)
	require.Empty(t, got.AllowedListIDs)
	require.False(t, got.RemindersListAllowed("list/opaque"))
}

func TestNormalizeRemindersSyncConfigNilAllowlistIsUnrestricted(t *testing.T) {
	got, err := config.NormalizeRemindersSyncConfig(config.RemindersSyncConfig{})
	require.NoError(t, err)
	require.Nil(t, got.AllowedListIDs)
	require.True(t, got.RemindersListAllowed("list/opaque"))
}

func TestReadDaemonConfigAppleRemindersScope(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	const settings = `[apple_reminders_sync]
allowed_list_ids = ["list/work"]
`
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(settings), 0o600))
	cfg, err := config.ReadDaemonConfig()
	require.NoError(t, err)
	require.True(t, cfg.RemindersSync.RemindersListAllowed("list/work"))
	require.False(t, cfg.RemindersSync.RemindersListAllowed("list/other"))
}
