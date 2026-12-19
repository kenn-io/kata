package config_test

import (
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
