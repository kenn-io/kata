package feddb

import (
	"encoding/json"
	"encoding/json/jsontext"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/notification"
)

// A newer imported copy in which a reply took the reminder's slot leaves the
// reminder unread.
func TestPlanDueNotificationAfterAnImportedReply(t *testing.T) {
	now := time.Date(2026, 9, 16, 10, 0, 0, 0, time.UTC)
	key := notification.MetadataKey("worker-a")
	value := `{"from":"system","message":"Scheduled date reached: 2026-09-16"}`
	reply, err := notification.LinkValue(notification.Identity{Actor: "bob"}, "original", "reply")
	require.NoError(t, err)
	deltas, err := RepeatedSnapshotDeltas("bob", jsontext.Value(`{}`), jsontext.Value(
		`{"metadata":{"scheduled_on":"2026-09-16","`+key+`":`+string(reply)+`}}`), nil)
	require.NoError(t, err)
	require.Len(t, deltas, 1)
	history := []db.Event{
		notificationChange(key, 1, 10, db.SystemActor, "null", value),
		{Type: deltas[0].Type, Payload: string(deltas[0].Payload)},
		notificationChange(key, 3, 30, "worker-a", string(reply), "null"),
	}
	patch, err := db.PlanDueNotification(
		json.RawMessage(`{"scheduled_on":"2026-09-16"}`),
		"worker-a", "coordinator", now, "UTC", "UTC", history, db.Unblocked{},
	)
	require.NoError(t, err)
	assert.JSONEq(t, value, string(patch[key]))
}

func notificationChange(key string, id, clock int64, actor, from, to string) db.Event {
	return db.Event{
		ID: id, HLCPhysicalMS: clock, Actor: actor, Type: "issue.metadata_updated",
		Payload: `{"diff":{"` + key + `":{"from":` + from + `,"to":` + to + `}}}`,
	}
}
