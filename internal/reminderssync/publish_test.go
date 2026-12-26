package reminderssync

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/issuesync"
)

type publishFetcherFake struct {
	session Session
	err     error
	calls   int
}

func (f *publishFetcherFake) ForRun(context.Context, Config) (Session, error) {
	f.calls++
	return f.session, f.err
}

type publishSessionFake struct {
	list        List
	reminder    Reminder
	created     Reminder
	createErr   error
	reminderErr error
	createCalls int
	readCalls   int
	lastListID  string
	lastDraft   ReminderDraft
}

func (f *publishSessionFake) Lists(context.Context) ([]List, error)      { return []List{f.list}, nil }
func (f *publishSessionFake) List(context.Context, string) (List, error) { return f.list, nil }
func (f *publishSessionFake) Snapshot(context.Context, string) (Snapshot, error) {
	return Snapshot{List: f.list, Reminders: []Reminder{f.reminder}, Complete: true}, nil
}
func (f *publishSessionFake) Reminder(context.Context, string, string) (Reminder, error) {
	f.readCalls++
	if f.reminderErr != nil {
		return Reminder{}, f.reminderErr
	}
	return f.reminder, nil
}
func (f *publishSessionFake) SetCompleted(context.Context, string, string, bool, func() error) (Reminder, error) {
	return f.reminder, nil
}
func (f *publishSessionFake) Create(_ context.Context, listID string, draft ReminderDraft, admit func() error) (Reminder, error) {
	f.createCalls++
	f.lastListID, f.lastDraft = listID, draft
	if err := admit(); err != nil {
		return Reminder{}, err
	}
	if f.createErr != nil {
		return f.created, f.createErr
	}
	return f.created, nil
}

func publishBinding(t *testing.T, listID string) db.IssueSyncBinding {
	t.Helper()
	raw, err := EncodeConfig(Config{ListID: listID})
	require.NoError(t, err)
	return db.IssueSyncBinding{Provider: "apple-reminders", SourceKey: "apple-reminders:" + listID, RemoteID: listID, Config: raw}
}

func openPublishReminders(t *testing.T, f *publishSessionFake) issuesync.PublishSession {
	t.Helper()
	adapter := NewAdapter(nil, &publishFetcherFake{session: f})
	session, err := adapter.OpenPublish(t.Context(), publishBinding(t, f.list.ID))
	require.NoError(t, err)
	return session
}

func reminderFixture() Reminder {
	updated := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	return Reminder{ID: "rem-1", ListID: "list-1", Title: "Buy milk", Notes: "Whole", UpdatedAt: &updated}
}

func TestPublishRemindersCreateAndReadback(t *testing.T) {
	f := &publishSessionFake{list: List{ID: "list-1", Name: "Work", CanWrite: true}, created: reminderFixture(), reminder: reminderFixture()}
	session := openPublishReminders(t, f)
	admissions := 0
	remote, err := session.Create(t.Context(), db.Issue{Title: "Buy milk", Body: "Whole", Status: "open"}, func(context.Context) error {
		admissions++
		return nil
	})
	require.NoError(t, err)
	require.Equal(t, 1, admissions)
	require.Equal(t, 1, f.createCalls)
	require.Equal(t, "list-1", f.lastListID)
	require.Equal(t, "Buy milk", f.lastDraft.Title)
	require.Equal(t, "Whole", f.lastDraft.Notes)
	require.Equal(t, "reminder:rem-1", remote.ExternalID)
	require.Equal(t, "list-1", f.list.ID)
	require.Equal(t, "open", remote.Status)
	require.Equal(t, "false", *remote.RawStatus)
	require.Equal(t, f.created.UpdatedAt.UTC(), remote.Version)
	require.NotNil(t, remote.SourceUpdatedAt)

	read, err := session.ReadCreated(t.Context(), db.IssuePublicationRemote{ExternalID: remote.ExternalID})
	require.NoError(t, err)
	require.Equal(t, remote.ExternalID, read.ExternalID)
	require.Equal(t, 1, f.readCalls)
}

func TestPublishRemindersPreservesIdentityOnAmbiguousCreate(t *testing.T) {
	f := &publishSessionFake{list: List{ID: "list-1", CanWrite: true}, created: reminderFixture(), createErr: errors.New("response lost")}
	session := openPublishReminders(t, f)
	remote, err := session.Create(t.Context(), db.Issue{Title: "Buy milk", Body: "Whole"}, func(context.Context) error { return nil })
	require.ErrorContains(t, err, "response lost")
	require.Equal(t, "reminder:rem-1", remote.ExternalID)
	require.Equal(t, 1, f.createCalls, "the native create is never retried by the provider")
}

func TestPublishRemindersRejectsInvalidContentBeforeCreate(t *testing.T) {
	f := &publishSessionFake{list: List{ID: "list-1", CanWrite: true}, created: reminderFixture()}
	session := openPublishReminders(t, f)
	for _, issue := range []db.Issue{
		{Title: "  ", Body: "body"},
		{Title: "title\x00", Body: "body"},
		{Title: "title", Body: "body\x00"},
	} {
		_, err := session.Create(t.Context(), issue, func(context.Context) error { return nil })
		require.Equal(t, issuesync.NewPublicationValidationError(issuesync.PublicationContentInvalid), err)
	}
	require.Zero(t, f.createCalls)
}

func TestPublishRemindersAdoptionIsListScoped(t *testing.T) {
	f := &publishSessionFake{list: List{ID: "list-1", CanWrite: true}, reminder: reminderFixture()}
	session := openPublishReminders(t, f)
	for _, id := range []string{"rem-1", "reminder:rem-1"} {
		remote, err := session.ReadCreated(t.Context(), db.IssuePublicationRemote{ExternalID: id})
		require.NoError(t, err)
		require.Equal(t, "reminder:rem-1", remote.ExternalID)
	}
	f.reminder.ListID = "other-list"
	_, err := session.ReadCreated(t.Context(), db.IssuePublicationRemote{ExternalID: "rem-1"})
	require.Equal(t, issuesync.NewPublicationValidationError(issuesync.PublicationDestinationUnavailable), err)
	f.reminder = reminderFixture()
	f.reminder.ID = "other-reminder"
	_, err = session.ReadCreated(t.Context(), db.IssuePublicationRemote{ExternalID: "rem-1"})
	require.Equal(t, issuesync.NewPublicationValidationError(issuesync.PublicationDestinationUnavailable), err)
}

func TestPublishRemindersRejectsReadOnlyListAndBadBinding(t *testing.T) {
	readOnly := &publishSessionFake{list: List{ID: "list-1", CanWrite: false}}
	adapter := NewAdapter(nil, &publishFetcherFake{session: readOnly})
	session, err := adapter.OpenPublish(t.Context(), publishBinding(t, "list-1"))
	require.NoError(t, err)
	_, err = session.Create(t.Context(), db.Issue{Title: "Nope"}, func(context.Context) error { t.Fatal("admission must not run"); return nil })
	require.Equal(t, issuesync.NewPublicationValidationError(issuesync.PublicationWritePermissionRequired), err)

	fetcher := &publishFetcherFake{session: &publishSessionFake{list: List{ID: "list-1", CanWrite: true}}}
	adapter = NewAdapter(nil, fetcher)
	b := publishBinding(t, "list-1")
	b.SourceKey = "apple-reminders:other"
	_, err = adapter.OpenPublish(t.Context(), b)
	require.Equal(t, issuesync.NewPublicationValidationError(issuesync.PublicationBindingInvalid), err)
	require.Zero(t, fetcher.calls)
}

func TestPublishRemindersRequiresNativeCreateCapability(t *testing.T) {
	readOnly := &readOnlySession{list: List{ID: "list-1", CanWrite: true}}
	adapter := NewAdapter(nil, &publishFetcherFake{session: readOnly})
	_, err := adapter.OpenPublish(t.Context(), publishBinding(t, "list-1"))
	require.ErrorContains(t, err, "does not support publishing")
}

type readOnlySession struct{ list List }

func (f *readOnlySession) Lists(context.Context) ([]List, error)            { return []List{f.list}, nil }
func (f *readOnlySession) List(context.Context, string) (List, error)       { return f.list, nil }
func (*readOnlySession) Snapshot(context.Context, string) (Snapshot, error) { return Snapshot{}, nil }
func (*readOnlySession) Reminder(context.Context, string, string) (Reminder, error) {
	return Reminder{}, nil
}
