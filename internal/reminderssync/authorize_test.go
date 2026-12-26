package reminderssync

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/issuesync"
)

func TestClientAuthorizeAndLists(t *testing.T) {
	var actions []string
	client := directClient(t, func(action, _, _, _, _ string, _ bool) ([]byte, error) {
		actions = append(actions, action)
		switch action {
		case "authorize":
			return nil, nil
		case "lists":
			return encodedNative(t, []List{{ID: "list-work", Name: "Work", CanWrite: true}}), nil
		default:
			t.Fatalf("unexpected native action %q", action)
			return nil, nil
		}
	})
	lists, err := client.AuthorizeAndLists(t.Context())
	require.NoError(t, err)
	require.Equal(t, []string{"authorize", "lists"}, actions)
	require.Equal(t, []List{{ID: "list-work", Name: "Work", CanWrite: true}}, lists)
}

func TestClientAuthorizeStopsOnPermissionDenied(t *testing.T) {
	calls := 0
	client := directClient(t, func(action, _, _, _, _ string, _ bool) ([]byte, error) {
		calls++
		require.Equal(t, "authorize", action)
		return nil, errors.New("permission_denied")
	})
	lists, err := client.AuthorizeAndLists(t.Context())
	require.Error(t, err)
	require.Nil(t, lists)
	require.Equal(t, 1, calls)
	var status *issuesync.StatusError
	require.ErrorAs(t, err, &status)
	require.Equal(t, 403, status.HTTPStatus)
}

func TestClientAuthorizeRejectsUnexpectedPayload(t *testing.T) {
	client := directClient(t, func(action, _, _, _, _ string, _ bool) ([]byte, error) {
		if action == "authorize" {
			return []byte(`{}`), nil
		}
		return nil, nil
	})
	_, err := client.AuthorizeAndLists(t.Context())
	require.Error(t, err)
}
