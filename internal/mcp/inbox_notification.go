package mcpserver

import (
	"encoding/json/v2"

	"go.kenn.io/kata/internal/notification"
)

// parseInboxNotification shares the daemon's notify.* metadata parser so
// current inbox reads and Events matching agree on which requests are valid.
func parseInboxNotification(blocked bool, key string, raw any) (notification.Value, bool) {
	encoded, err := json.Marshal(raw)
	if err != nil || notification.StaleUnblock(blocked, key, encoded) {
		return notification.Value{}, false
	}
	value, _, err := notification.DecodeValue(encoded)
	return value, err == nil
}
