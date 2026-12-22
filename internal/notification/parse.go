package notification

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
)

// ParseValue decodes a notify.* metadata value. Current inbox reads and event
// matching share it, so both agree on which requests are valid. Bad teammate
// metadata is ignored without hiding an otherwise valid request.
func ParseValue(raw any) (Value, bool) {
	b, err := json.Marshal(raw)
	if err != nil {
		return Value{}, false
	}
	value, _, err := DecodeValue(jsontext.Value(b))
	return value, err == nil
}

// StaleUnblock hides an automatic notice until the sweeper catches up with a new or reopened blocker.
func StaleUnblock(blocked bool, key string, raw any) bool {
	if !blocked {
		return false
	}
	value, ok := raw.(jsontext.Value)
	if !ok {
		encoded, err := json.Marshal(raw)
		if err != nil {
			return false
		}
		value = encoded
	}
	notice, ok := ParseAutomatic(key, value)
	return ok && notice.Kind == Unblocked
}
