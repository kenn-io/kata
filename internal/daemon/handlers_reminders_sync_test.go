package daemon_test

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/reminderssync"
)

type remindersLifecycleFetcher struct {
	list  reminderssync.List
	items []reminderssync.Reminder
	calls atomic.Int32
}

func (f *remindersLifecycleFetcher) ForRun(context.Context, reminderssync.Config) (reminderssync.Session, error) {
	f.calls.Add(1)
	return f, nil
}

func (f *remindersLifecycleFetcher) Lists(context.Context) ([]reminderssync.List, error) {
	return []reminderssync.List{f.list}, nil
}

func (f *remindersLifecycleFetcher) List(context.Context, string) (reminderssync.List, error) {
	return f.list, nil
}

func (f *remindersLifecycleFetcher) Snapshot(context.Context, string) (reminderssync.Snapshot, error) {
	return reminderssync.Snapshot{List: f.list, Reminders: f.items, Complete: true}, nil
}

func (f *remindersLifecycleFetcher) Reminder(context.Context, string, string) (reminderssync.Reminder, error) {
	return f.items[0], nil
}

func TestRemindersSyncEnableAndOnceUseAllowedOpaqueList(t *testing.T) {
	d := openTestDB(t)
	project, err := d.db.CreateProject(t.Context(), "reminders-project")
	require.NoError(t, err)
	f := &remindersLifecycleFetcher{
		list:  reminderssync.List{ID: "list/opaque", Name: "Work"},
		items: []reminderssync.Reminder{{ID: "reminder/opaque", ListID: "list/opaque", Title: "Task"}},
	}
	server := startTestServer(t, daemon.ServerConfig{
		DB:                   d.db,
		StartedAt:            d.now,
		RemindersSyncFetcher: f,
		RemindersSyncConfig:  config.RemindersSyncConfig{HelperPath: "/tmp/kata-reminders-helper", AllowedListIDs: []string{"list/opaque"}},
		RemindersSyncWake:    func() {},
	})

	response, raw := postJSON(t, server, issueSyncEndpoint(project.ID, "reminders", "enable"), map[string]any{
		"config": map[string]any{"list_id": "list/opaque"},
	})
	require.Equal(t, 200, response.StatusCode, string(raw))
	response, raw = postJSON(t, server, issueSyncEndpoint(project.ID, "reminders", "once"), map[string]any{})
	require.Equal(t, 200, response.StatusCode, string(raw))
	require.GreaterOrEqual(t, f.calls.Load(), int32(2))

	binding, err := d.db.IssueSyncBindingByProject(t.Context(), project.ID)
	require.NoError(t, err)
	require.Equal(t, "reminders:list/opaque", binding.SourceKey)
}

func TestRemindersSyncRevokedAllowlistBlocksSavedBinding(t *testing.T) {
	d := openTestDB(t)
	project, err := d.db.CreateProject(t.Context(), "reminders-revocation")
	require.NoError(t, err)
	allowed := &remindersLifecycleFetcher{list: reminderssync.List{ID: "list-1", Name: "Work"}, items: []reminderssync.Reminder{{ID: "r1", ListID: "list-1", Title: "Task"}}}
	first := startTestServer(t, daemon.ServerConfig{
		DB: d.db, StartedAt: d.now, RemindersSyncFetcher: allowed,
		RemindersSyncConfig: config.RemindersSyncConfig{HelperPath: "/tmp/kata-reminders-helper", AllowedListIDs: []string{"list-1"}},
	})
	response, raw := postJSON(t, first, issueSyncEndpoint(project.ID, "reminders", "enable"), map[string]any{"config": map[string]any{"list_id": "list-1"}})
	require.Equal(t, 200, response.StatusCode, string(raw))
	first.Close()

	revoked := &remindersLifecycleFetcher{list: allowed.list, items: allowed.items}
	second := startTestServer(t, daemon.ServerConfig{
		DB: d.db, StartedAt: d.now, RemindersSyncFetcher: revoked,
		RemindersSyncConfig: config.RemindersSyncConfig{HelperPath: "/tmp/kata-reminders-helper"},
	})
	response, raw = postJSON(t, second, issueSyncEndpoint(project.ID, "reminders", "once"), map[string]any{})
	require.Equal(t, 403, response.StatusCode, string(raw))
	require.Contains(t, string(raw), "not allowed by the daemon")
	require.Zero(t, revoked.calls.Load(), "revoked saved binding must not open the helper")
}

func TestRemindersSyncRejectsTwoSelectors(t *testing.T) {
	d := openTestDB(t)
	project, err := d.db.CreateProject(t.Context(), "reminders-selectors")
	require.NoError(t, err)
	f := &remindersLifecycleFetcher{list: reminderssync.List{ID: "list-1", Name: "Work"}}
	server := startTestServer(t, daemon.ServerConfig{
		DB: d.db, StartedAt: d.now, RemindersSyncFetcher: f,
		RemindersSyncConfig: config.RemindersSyncConfig{HelperPath: "/tmp/kata-reminders-helper", AllowedListIDs: []string{"list-1"}},
	})
	response, raw := postJSON(t, server, issueSyncEndpoint(project.ID, "reminders", "enable"), map[string]any{
		"config": map[string]any{"list_id": "list-1", "list_name": "Work"},
	})
	require.Equal(t, 400, response.StatusCode, string(raw))
	for _, key := range []string{"list_id", "list_name"} {
		response, raw = postJSON(t, server, issueSyncEndpoint(project.ID, "reminders", "enable"), map[string]any{
			"config": map[string]any{key: " \t"},
		})
		require.Equal(t, 400, response.StatusCode, string(raw))
	}
	require.Zero(t, f.calls.Load(), "blank selectors must fail before opening the helper")
}

func TestRemindersSyncListNameIsExact(t *testing.T) {
	d := openTestDB(t)
	project, err := d.db.CreateProject(t.Context(), "reminders-exact-name")
	require.NoError(t, err)
	f := &remindersLifecycleFetcher{list: reminderssync.List{ID: "list-1", Name: " Work "}}
	server := startTestServer(t, daemon.ServerConfig{
		DB: d.db, StartedAt: d.now, RemindersSyncFetcher: f,
		RemindersSyncConfig: config.RemindersSyncConfig{HelperPath: "/tmp/kata-reminders-helper", AllowedListIDs: []string{"list-1"}},
	})
	response, raw := postJSON(t, server, issueSyncEndpoint(project.ID, "reminders", "enable"), map[string]any{
		"config": map[string]any{"list_name": " Work "},
	})
	require.Equal(t, 200, response.StatusCode, string(raw))
	response, raw = postJSON(t, server, issueSyncEndpoint(project.ID, "reminders", "enable"), map[string]any{
		"config": map[string]any{"list_name": "Work"},
	})
	require.Equal(t, 400, response.StatusCode, string(raw))
}
