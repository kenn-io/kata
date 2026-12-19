package reminderssync

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/issuesync"
)

func singleReminderEnvelope(reminder Reminder) wireResponse {
	return wireResponse{
		OK:        true,
		List:      List{ID: "list-1", Name: "Work", CanWrite: true},
		Complete:  true,
		Reminders: []Reminder{reminder},
	}
}

func TestClientRequiresCompleteSingleReminderEnvelopeForGet(t *testing.T) {
	reminder := Reminder{ID: "r1", ListID: "list-1", Title: "Task"}
	for _, test := range []struct {
		name   string
		mutate func(*wireResponse)
	}{
		{name: "incomplete", mutate: func(response *wireResponse) { response.Complete = false }},
		{name: "mismatched list", mutate: func(response *wireResponse) { response.List.ID = "other-list" }},
		{name: "missing reminders", mutate: func(response *wireResponse) { response.Reminders = nil }},
		{name: "wrong reminder count", mutate: func(response *wireResponse) {
			response.Reminders = append(response.Reminders, reminder)
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			client := fakeClient(t, func(req wireRequest) (wireResponse, error) {
				require.Equal(t, "get", req.Action)
				response := singleReminderEnvelope(reminder)
				test.mutate(&response)
				return response, nil
			})
			session, err := client.ForRun(t.Context(), Config{ListID: "list-1"})
			require.NoError(t, err)

			_, err = session.Reminder(t.Context(), "list-1", "r1")
			require.Error(t, err)
			require.True(t, issuesync.IsBlockedStatusWarning(err))
		})
	}
}

func TestClientRejectsSingularReminderResponse(t *testing.T) {
	client := NewClient(ClientConfig{
		HelperPath: "/tmp/kata-reminders-helper",
		Run: func(context.Context, string, []byte) ([]byte, []byte, error) {
			return []byte(`{"version":1,"ok":true,"complete":true,"list":{"id":"list-1","name":"Work","can_write":true},"reminder":{"id":"r1","list_id":"list-1","title":"Task","notes":"","completed":false,"priority":0,"is_recurring":false}}`), nil, nil
		},
	})
	session, err := client.ForRun(t.Context(), Config{ListID: "list-1"})
	require.NoError(t, err)

	_, err = session.Reminder(t.Context(), "list-1", "r1")
	require.Error(t, err)
	require.True(t, issuesync.IsBlockedStatusWarning(err))
}

func TestClientRequiresCompleteSingleReminderEnvelopeForSetCompleted(t *testing.T) {
	current := Reminder{ID: "r1", ListID: "list-1", Completed: false}
	for _, test := range []struct {
		name   string
		mutate func(*wireResponse)
	}{
		{name: "incomplete", mutate: func(response *wireResponse) { response.Complete = false }},
		{name: "mismatched list", mutate: func(response *wireResponse) { response.List.ID = "other-list" }},
		{name: "missing reminders", mutate: func(response *wireResponse) { response.Reminders = nil }},
		{name: "wrong reminder count", mutate: func(response *wireResponse) {
			response.Reminders = append(response.Reminders, current)
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			client := fakeClient(t, func(req wireRequest) (wireResponse, error) {
				switch req.Action {
				case "get":
					return singleReminderEnvelope(current), nil
				case "set_completed":
					response := singleReminderEnvelope(current)
					response.Reminders[0].Completed = true
					test.mutate(&response)
					return response, nil
				default:
					t.Fatal("unexpected helper action", req.Action)
					return wireResponse{}, nil
				}
			})
			session, err := client.ForRun(t.Context(), Config{ListID: "list-1", StatusSync: "two-way"})
			require.NoError(t, err)

			_, err = session.(StatusSession).SetCompleted(t.Context(), "list-1", "r1", true, func() error { return nil })
			require.Error(t, err)
			var statusErr *issuesync.StatusError
			require.ErrorAs(t, err, &statusErr)
			require.True(t, statusErr.Ambiguous)
		})
	}
}

func TestClientRequiresCompleteSingleReminderEnvelopeForCreate(t *testing.T) {
	created := Reminder{ID: "r-created", ListID: "list-1", Title: "Task"}
	for _, test := range []struct {
		name   string
		mutate func(*wireResponse)
	}{
		{name: "incomplete", mutate: func(response *wireResponse) { response.Complete = false }},
		{name: "mismatched list", mutate: func(response *wireResponse) { response.List.ID = "other-list" }},
		{name: "missing reminders", mutate: func(response *wireResponse) { response.Reminders = nil }},
		{name: "wrong reminder count", mutate: func(response *wireResponse) {
			response.Reminders = append(response.Reminders, created)
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			client := fakeClient(t, func(req wireRequest) (wireResponse, error) {
				switch req.Action {
				case "lists":
					return wireResponse{OK: true, Lists: []List{{ID: "list-1", Name: "Work", CanWrite: true}}}, nil
				case "create":
					response := singleReminderEnvelope(created)
					test.mutate(&response)
					return response, nil
				default:
					t.Fatal("unexpected helper action", req.Action)
					return wireResponse{}, nil
				}
			})
			session, err := client.ForRun(t.Context(), Config{ListID: "list-1"})
			require.NoError(t, err)

			_, err = session.(PublishSession).Create(t.Context(), "list-1", ReminderDraft{Title: "Task"}, func() error { return nil })
			require.Error(t, err)
			var statusErr *issuesync.StatusError
			require.ErrorAs(t, err, &statusErr)
			require.True(t, statusErr.Ambiguous)
		})
	}
}
