package daemontest

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/notification"
)

// NotificationMetadataValue returns one value of an issue's metadata.
func NotificationMetadataValue(t require.TestingT, raw db.JSONBlob, key string) jsontext.Value {
	var values map[string]jsontext.Value
	require.NoError(t, json.Unmarshal([]byte(raw), &values))
	return values[key]
}

// ReadNotifySlot returns the notification stored under key on an issue.
func ReadNotifySlot(t *testing.T, store db.Storage, issueID int64, key string) notification.Value {
	t.Helper()
	issue, err := store.IssueByID(t.Context(), issueID)
	require.NoError(t, err)
	var slots map[string]notification.Value
	require.NoError(t, json.Unmarshal([]byte(issue.Metadata), &slots))
	return slots[key]
}
