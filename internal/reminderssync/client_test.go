package reminderssync

import (
	"encoding/json/v2"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/issuesync"
)

func encodedNative(t *testing.T, value any) []byte {
	t.Helper()
	raw, err := json.Marshal(value)
	require.NoError(t, err)
	return raw
}

func directClient(t *testing.T, call nativeCallFunc) *Client {
	t.Helper()
	client := NewClient()
	client.call = call
	return client
}

func directReminder(completed bool) Reminder {
	return Reminder{ID: "rem-1", ListID: "list-1", Title: "Task", Completed: completed}
}

func TestClientReadsPlainNativePayloads(t *testing.T) {
	client := directClient(t, func(action, listID, _, _, _ string, _ bool) ([]byte, error) {
		switch action {
		case "lists":
			return encodedNative(t, []List{{ID: "list-1", Name: "Work", CanWrite: true}}), nil
		case "snapshot":
			return encodedNative(t, Snapshot{List: List{ID: listID, Name: "Work", CanWrite: true}, Reminders: []Reminder{directReminder(false)}, Complete: true}), nil
		default:
			t.Fatalf("unexpected native action %q", action)
			return nil, nil
		}
	})
	session, err := client.ForRun(t.Context(), Config{ListID: "list-1"})
	require.NoError(t, err)
	lists, err := session.Lists(t.Context())
	require.NoError(t, err)
	require.Equal(t, []List{{ID: "list-1", Name: "Work", CanWrite: true}}, lists)
	snapshot, err := session.Snapshot(t.Context(), "list-1")
	require.NoError(t, err)
	require.True(t, snapshot.Complete)
	require.Equal(t, "rem-1", snapshot.Reminders[0].ID)
}

func TestClientRejectsOutOfScopeWithoutNativeCall(t *testing.T) {
	calls := 0
	client := directClient(t, func(string, string, string, string, string, bool) ([]byte, error) {
		calls++
		return nil, nil
	})
	session, err := client.ForRun(t.Context(), Config{ListID: "list-1"})
	require.NoError(t, err)
	_, err = session.Snapshot(t.Context(), "other-list")
	require.Error(t, err)
	require.Zero(t, calls)
}

func TestClientMapsPermissionDeniedToSettingsGuidance(t *testing.T) {
	client := directClient(t, func(string, string, string, string, string, bool) ([]byte, error) {
		return nil, errors.New("permission_denied")
	})
	session, err := client.ForRun(t.Context(), Config{ListID: "list-1"})
	require.NoError(t, err)
	_, err = session.Lists(t.Context())
	require.Error(t, err)
	var status *issuesync.StatusError
	require.ErrorAs(t, err, &status)
	require.Equal(t, http.StatusForbidden, status.HTTPStatus)
	require.True(t, status.Blocked)
	require.Contains(t, err.Error(), "System Settings > Privacy & Security > Reminders")
}

func TestClientWriteRunsAdmissionAndVerifiesReadback(t *testing.T) {
	completed := false
	setCalls := 0
	admitted := false
	client := directClient(t, func(action, listID, reminderID, _, _ string, requested bool) ([]byte, error) {
		switch action {
		case "get":
			return encodedNative(t, directReminder(completed)), nil
		case "set_completed":
			setCalls++
			require.True(t, admitted)
			require.Equal(t, "list-1", listID)
			require.Equal(t, "rem-1", reminderID)
			completed = requested
			return encodedNative(t, directReminder(completed)), nil
		default:
			t.Fatalf("unexpected native action %q", action)
			return nil, nil
		}
	})
	session, err := client.ForRun(t.Context(), Config{ListID: "list-1", StatusSync: "two-way"})
	require.NoError(t, err)
	status := session.(StatusSession)
	got, err := status.SetCompleted(t.Context(), "list-1", "rem-1", true, func() error {
		admitted = true
		return nil
	})
	require.NoError(t, err)
	require.True(t, got.Completed)
	require.Equal(t, 1, setCalls)
	_, err = status.SetCompleted(t.Context(), "list-1", "rem-1", true, func() error {
		t.Fatal("already completed must not dispatch")
		return nil
	})
	require.NoError(t, err)
	require.Equal(t, 1, setCalls)
}

func TestClientRejectsRecurringWriteBeforeAdmission(t *testing.T) {
	client := directClient(t, func(action, _, _, _, _ string, _ bool) ([]byte, error) {
		require.Equal(t, "get", action)
		reminder := directReminder(false)
		reminder.IsRecurring = true
		return encodedNative(t, reminder), nil
	})
	session, err := client.ForRun(t.Context(), Config{ListID: "list-1", StatusSync: "two-way"})
	require.NoError(t, err)
	admitted := false
	_, err = session.(StatusSession).SetCompleted(t.Context(), "list-1", "rem-1", true, func() error {
		admitted = true
		return nil
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "recurring")
	require.False(t, admitted)
}

func TestClientWriteFailureIsAmbiguous(t *testing.T) {
	client := directClient(t, func(action, _, _, _, _ string, _ bool) ([]byte, error) {
		if action == "get" {
			return encodedNative(t, directReminder(false)), nil
		}
		return nil, errors.New("write_failed")
	})
	session, err := client.ForRun(t.Context(), Config{ListID: "list-1", StatusSync: "two-way"})
	require.NoError(t, err)
	_, err = session.(StatusSession).SetCompleted(t.Context(), "list-1", "rem-1", true, func() error { return nil })
	require.Error(t, err)
	var status *issuesync.StatusError
	require.ErrorAs(t, err, &status)
	require.True(t, status.Ambiguous)
}

func TestClientCreateChecksPermissionAndBoundsText(t *testing.T) {
	calls := 0
	client := directClient(t, func(action, _, _, _, _ string, _ bool) ([]byte, error) {
		calls++
		require.Equal(t, "lists", action)
		return encodedNative(t, []List{{ID: "list-1", Name: "Work", CanWrite: true}}), nil
	})
	session, err := client.ForRun(t.Context(), Config{ListID: "list-1"})
	require.NoError(t, err)
	_, err = session.(PublishSession).Create(t.Context(), "list-1", ReminderDraft{Title: strings.Repeat("x", maxReminderTextBytes+1)}, func() error {
		t.Fatal("admission must not run for oversized content")
		return nil
	})
	require.Equal(t, issuesync.NewPublicationValidationError(issuesync.PublicationContentInvalid), err)
	require.Zero(t, calls)
}
