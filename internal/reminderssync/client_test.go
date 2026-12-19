package reminderssync

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/issuesync"
)

func fakeClient(t *testing.T, handler func(wireRequest) (wireResponse, error)) *Client {
	t.Helper()
	return NewClient(ClientConfig{
		HelperPath: "/tmp/kata-reminders-helper",
		Run: func(_ context.Context, _ string, raw []byte) ([]byte, []byte, error) {
			var request wireRequest
			require.NoError(t, json.Unmarshal(raw, &request))
			response, err := handler(request)
			if err != nil {
				return nil, nil, err
			}
			response.Version = wireVersion
			responseRaw, err := json.Marshal(response)
			require.NoError(t, err)
			return responseRaw, nil, nil
		},
	})
}

func TestClientSnapshotUsesExactListAndCompleteMarker(t *testing.T) {
	client := fakeClient(t, func(req wireRequest) (wireResponse, error) {
		require.Equal(t, "snapshot", req.Action)
		require.Equal(t, "list/1", req.ListID)
		return wireResponse{OK: true, List: List{ID: "list/1", Name: "Work", CanWrite: true}, Complete: true, Reminders: []Reminder{{ID: "r/1", ListID: "list/1", Title: "Task"}}}, nil
	})
	session, err := client.ForRun(t.Context(), Config{ListID: "list/1"})
	require.NoError(t, err)
	snapshot, err := session.Snapshot(t.Context(), "list/1")
	require.NoError(t, err)
	require.True(t, snapshot.Complete)
	require.Equal(t, "r/1", snapshot.Reminders[0].ID)
}

func TestClientRejectsPartialSnapshot(t *testing.T) {
	client := fakeClient(t, func(wireRequest) (wireResponse, error) {
		return wireResponse{OK: true, List: List{ID: "list-1"}, Complete: false}, nil
	})
	session, err := client.ForRun(t.Context(), Config{ListID: "list-1"})
	require.NoError(t, err)
	_, err = session.Snapshot(t.Context(), "list-1")
	require.Error(t, err)
	require.True(t, issuesync.IsBlockedStatusWarning(err))
}

func TestClientWriteRunsAdmissionAndVerifiesReadback(t *testing.T) {
	completed := false
	posts := 0
	admitted := false
	client := fakeClient(t, func(req wireRequest) (wireResponse, error) {
		switch req.Action {
		case "get":
			return wireResponse{OK: true, List: List{ID: "list-1", Name: "Work", CanWrite: true}, Complete: true, Reminders: []Reminder{{ID: "r1", ListID: "list-1", Completed: completed}}}, nil
		case "set_completed":
			posts++
			require.True(t, admitted, "native write must follow admission")
			require.NotNil(t, req.Completed)
			completed = *req.Completed
			return wireResponse{OK: true, List: List{ID: "list-1", Name: "Work", CanWrite: true}, Complete: true, Reminders: []Reminder{{ID: "r1", ListID: "list-1", Completed: completed}}}, nil
		default:
			return wireResponse{}, errors.New("unexpected action")
		}
	})
	session, err := client.ForRun(t.Context(), Config{ListID: "list-1", StatusSync: "two-way"})
	require.NoError(t, err)
	got, err := session.(StatusSession).SetCompleted(t.Context(), "list-1", "r1", true, func() error { admitted = true; return nil })
	require.NoError(t, err)
	require.True(t, admitted)
	require.True(t, got.Completed)
	require.Equal(t, 1, posts)
	_, err = session.(StatusSession).SetCompleted(t.Context(), "list-1", "r1", true, func() error { t.Fatal("already completed must not dispatch"); return nil })
	require.NoError(t, err)
	require.Equal(t, 1, posts)
}

func TestClientRejectsMismatchedWriteReadback(t *testing.T) {
	client := fakeClient(t, func(req wireRequest) (wireResponse, error) {
		switch req.Action {
		case "get":
			return wireResponse{OK: true, List: List{ID: "list-1", Name: "Work", CanWrite: true}, Complete: true, Reminders: []Reminder{{ID: "r1", ListID: "list-1", Completed: false}}}, nil
		case "set_completed":
			return wireResponse{OK: true, List: List{ID: "list-1", Name: "Work", CanWrite: true}, Complete: true, Reminders: []Reminder{{ID: "r1", ListID: "list-1", Completed: false}}}, nil
		default:
			return wireResponse{}, errors.New("unexpected action")
		}
	})
	session, err := client.ForRun(t.Context(), Config{ListID: "list-1", StatusSync: "two-way"})
	require.NoError(t, err)
	_, err = session.(StatusSession).SetCompleted(t.Context(), "list-1", "r1", true, func() error { return nil })
	require.Error(t, err)
	var statusErr *issuesync.StatusError
	require.ErrorAs(t, err, &statusErr)
	require.True(t, statusErr.Ambiguous)
}

func TestClientNeverBlindlyRetriesAmbiguousWrite(t *testing.T) {
	writes := 0
	client := fakeClient(t, func(req wireRequest) (wireResponse, error) {
		if req.Action == "get" {
			return wireResponse{OK: true, List: List{ID: "list-1", Name: "Work", CanWrite: true}, Complete: true, Reminders: []Reminder{{ID: "r1", ListID: "list-1"}}}, nil
		}
		writes++
		return wireResponse{}, context.DeadlineExceeded
	})
	session, err := client.ForRun(t.Context(), Config{ListID: "list-1", StatusSync: "two-way"})
	require.NoError(t, err)
	_, err = session.(StatusSession).SetCompleted(t.Context(), "list-1", "r1", true, func() error { return nil })
	require.Error(t, err)
	var statusErr *issuesync.StatusError
	require.ErrorAs(t, err, &statusErr)
	require.True(t, statusErr.Ambiguous)
	require.Equal(t, 1, writes)
}

func TestClientMapsSafeHelperErrors(t *testing.T) {
	for _, test := range []struct {
		code string
		want string
	}{
		{code: "permission_denied", want: "access was denied"},
		{code: "list_not_found", want: "list was not found"},
		{code: "unsupported", want: "does not support"},
	} {
		t.Run(test.code, func(t *testing.T) {
			client := fakeClient(t, func(wireRequest) (wireResponse, error) {
				return wireResponse{OK: false, Error: &wireError{Code: test.code}}, nil
			})
			session, err := client.ForRun(t.Context(), Config{ListID: "list-1"})
			require.NoError(t, err)
			_, err = session.Lists(t.Context())
			require.Error(t, err)
			require.Contains(t, err.Error(), test.want)
			require.True(t, issuesync.IsBlockedStatusWarning(err))
		})
	}
}

func TestClientMalformedWriteResponseIsAmbiguous(t *testing.T) {
	for _, test := range []struct {
		name    string
		payload []byte
	}{
		{name: "malformed", payload: []byte("not-json")},
		{name: "oversized", payload: bytes.Repeat([]byte("x"), maxWireResponse+1)},
	} {
		t.Run(test.name, func(t *testing.T) {
			client := NewClient(ClientConfig{
				HelperPath: "/tmp/kata-reminders-helper",
				Run: func(_ context.Context, _ string, raw []byte) ([]byte, []byte, error) {
					var request wireRequest
					require.NoError(t, json.Unmarshal(raw, &request))
					if request.Action == "get" {
						response, err := json.Marshal(wireResponse{Version: wireVersion, OK: true, List: List{ID: "list-1", Name: "Work", CanWrite: true}, Complete: true, Reminders: []Reminder{{ID: "r1", ListID: "list-1"}}})
						require.NoError(t, err)
						return response, nil, nil
					}
					return test.payload, nil, nil
				},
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
