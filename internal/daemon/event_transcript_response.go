package daemon

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"net/http"
	"strings"

	"github.com/danielgtaylor/huma/v2"
)

// omitEventTranscripts projects write responses while preserving stored events.
func omitEventTranscripts(ctx huma.Context, _ string, value any) (any, error) {
	path := ctx.URL().Path
	if (ctx.Method() != http.MethodPost && ctx.Method() != http.MethodPut && ctx.Method() != http.MethodPatch && ctx.Method() != http.MethodDelete) || (!strings.Contains(path, "/issues/") && !strings.HasSuffix(path, "/issues")) || strings.HasSuffix(path, "/actions/close") {
		return value, nil
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	if !bytes.Contains(raw, []byte("transcript")) {
		return value, nil
	}
	var object map[string]jsontext.Value
	if json.Unmarshal(raw, &object) != nil || object == nil {
		return value, nil
	}
	changed := false
	for _, key := range []string{"event", "original_event", "events", "replay_events"} {
		if item, ok := object[key]; ok {
			projected := redactEventJSON(item)
			if !bytes.Equal(item, projected) {
				object[key] = projected
				changed = true
			}
		}
	}
	if !changed {
		return value, nil
	}
	return object, nil
}

func redactEventJSON(raw jsontext.Value) jsontext.Value {
	var list []jsontext.Value
	if len(raw) > 0 && raw[0] == '[' && json.Unmarshal(raw, &list) == nil {
		for i := range list {
			list[i] = redactEventJSON(list[i])
		}
		result, err := json.Marshal(list)
		if err == nil {
			return result
		}
		return raw
	}
	var event map[string]jsontext.Value
	if json.Unmarshal(raw, &event) != nil || event == nil {
		return raw
	}
	var payload map[string]jsontext.Value
	payloadRaw := event["payload"]
	var payloadString string
	isString := json.Unmarshal(payloadRaw, &payloadString) == nil
	if isString {
		payloadRaw = jsontext.Value(payloadString)
	}
	if json.Unmarshal(payloadRaw, &payload) != nil || payload == nil {
		return raw
	}
	if _, ok := payload["transcript"]; !ok {
		return raw
	}
	delete(payload, "transcript")
	encoded, err := json.Marshal(payload)
	if err != nil {
		return raw
	}
	if isString {
		encoded, err = json.Marshal(string(encoded))
		if err != nil {
			return raw
		}
	}
	event["payload"] = encoded
	result, err := json.Marshal(event)
	if err != nil {
		return raw
	}
	return result
}
