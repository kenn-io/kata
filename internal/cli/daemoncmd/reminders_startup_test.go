package daemoncmd

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/reminderssync"
)

func TestConfiguredRemindersFetcherLeavesNilAllowlistUnrestricted(t *testing.T) {
	inner := reminderssync.NewClient()
	old := newRemindersSyncClient
	newRemindersSyncClient = func() *reminderssync.Client { return inner }
	t.Cleanup(func() { newRemindersSyncClient = old })

	raw, scheduled := newConfiguredRemindersSyncFetchers(config.RemindersSyncConfig{})
	require.Same(t, inner, raw)
	require.Same(t, inner, scheduled)
}

func TestConfiguredRemindersFetcherKeepsRawClientForExplicitAllowlist(t *testing.T) {
	inner := reminderssync.NewClient()
	old := newRemindersSyncClient
	newRemindersSyncClient = func() *reminderssync.Client { return inner }
	t.Cleanup(func() { newRemindersSyncClient = old })

	raw, scheduled := newConfiguredRemindersSyncFetchers(config.RemindersSyncConfig{
		AllowedListIDs: []string{"list-1"},
	})
	require.Same(t, inner, raw)
	wrapped, ok := scheduled.(*reminderssync.AllowlistFetcher)
	require.True(t, ok)
	require.Same(t, inner, wrapped.Inner)
}
