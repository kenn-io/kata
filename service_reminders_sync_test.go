package kata

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/reminderssync"
)

type serviceRemindersFetcher struct{ session reminderssync.Session }

func (f serviceRemindersFetcher) ForRun(context.Context, reminderssync.Config) (reminderssync.Session, error) {
	return f.session, nil
}

type serviceRemindersSession struct{}

func (serviceRemindersSession) Lists(context.Context) ([]reminderssync.List, error) {
	return nil, nil
}
func (serviceRemindersSession) List(context.Context, string) (reminderssync.List, error) {
	return reminderssync.List{}, nil
}
func (serviceRemindersSession) Snapshot(context.Context, string) (reminderssync.Snapshot, error) {
	return reminderssync.Snapshot{}, nil
}
func (serviceRemindersSession) Reminder(context.Context, string, string) (reminderssync.Reminder, error) {
	return reminderssync.Reminder{}, nil
}

func TestServiceLeavesNilRemindersAllowlistUnrestricted(t *testing.T) {
	inner := serviceRemindersFetcher{session: &serviceRemindersSession{}}
	service, err := newService(t.Context(), Config{
		DSN:  filepath.Join(t.TempDir(), "service.db"),
		Auth: AuthConfig{TrustCallerAuthentication: true},
	}, serviceDeps{remindersSyncFetcher: inner})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, service.Close()) })

	session, err := service.remindersSyncFetcher.ForRun(t.Context(), reminderssync.Config{ListID: "list-not-in-an-allowlist"})
	require.NoError(t, err)
	require.Same(t, inner.session, session)
}

func TestServiceKeepsRemindersAllowlistForExplicitConfig(t *testing.T) {
	inner := serviceRemindersFetcher{session: &serviceRemindersSession{}}
	service, err := newService(t.Context(), Config{
		DSN:           filepath.Join(t.TempDir(), "service.db"),
		Auth:          AuthConfig{TrustCallerAuthentication: true},
		RemindersSync: RemindersSyncConfig{AllowedListIDs: []string{}},
	}, serviceDeps{remindersSyncFetcher: inner})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, service.Close()) })

	_, err = service.remindersSyncFetcher.ForRun(t.Context(), reminderssync.Config{ListID: "list-not-in-an-allowlist"})
	require.Error(t, err)
}
