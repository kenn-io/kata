package notification

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
)

// ParseValue decodes a notify.* metadata value for inbox reads and event
// matching. Only inbox reads filter stale unblock notices after parsing.
// Bad teammate metadata doesn't invalidate an otherwise valid request.
func ParseValue(raw any) (Value, bool) {
	b, err := json.Marshal(raw)
	if err != nil {
		return Value{}, false
	}
	value, _, err := DecodeValue(jsontext.Value(b))
	return value, err == nil
}

// StaleUnblock hides an automatic notice until the sweeper catches up with a new or reopened blocker.
func StaleUnblock(blocked bool, key string, raw jsontext.Value) bool {
	if !blocked {
		return false
	}
	notice, ok := ParseAutomatic(key, raw)
	return ok && notice.Kind == Unblocked
}
