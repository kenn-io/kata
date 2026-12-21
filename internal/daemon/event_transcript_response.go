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
	if len(raw) > 0 && raw[0] == '[' {
		return redactEventList(raw)
	}
	start, end, _, _, ok := objectMember(raw, "payload")
	if !ok {
		return raw
	}
	// db.Event.Payload is a string, and this encoder wrote it, so re-encoding
	// the shortened text keeps the spelling of every byte it does not remove.
	var payload string
	if json.Unmarshal(raw[start:end], &payload) != nil {
		return raw
	}
	_, _, removeStart, removeEnd, ok := objectMember([]byte(payload), "transcript")
	if !ok {
		return raw
	}
	encoded, err := json.Marshal(payload[:removeStart] + payload[removeEnd:])
	if err != nil {
		return raw
	}
	result := append(append([]byte{}, raw[:start]...), encoded...)
	return append(result, raw[end:]...)
}

// objectMember locates a top-level value and the span to remove with its comma.
func objectMember(raw []byte, key string) (start, end, removeStart, removeEnd int, ok bool) {
	d := jsontext.NewDecoder(bytes.NewReader(raw))
	tok, err := d.ReadToken()
	if err != nil || tok.Kind() != '{' {
		return
	}
	previousEnd := int(d.InputOffset())
	for d.PeekKind() != '}' && d.PeekKind() != 0 {
		before := int(d.InputOffset())
		name, err := d.ReadToken()
		if err != nil {
			return 0, 0, 0, 0, false
		}
		match := name.String() == key
		value, err := d.ReadValue()
		if err != nil {
			return 0, 0, 0, 0, false
		}
		valueEnd := int(d.InputOffset())
		valueStart := valueEnd - len(value)
		if match {
			if before > 1 {
				return valueStart, valueEnd, previousEnd, valueEnd, true
			}
			removalEnd := valueEnd
			for removalEnd < len(raw) && (raw[removalEnd] == ' ' || raw[removalEnd] == '\n' || raw[removalEnd] == '\r' || raw[removalEnd] == '\t') {
				removalEnd++
			}
			if removalEnd < len(raw) && raw[removalEnd] == ',' {
				removalEnd++
			}
			return valueStart, valueEnd, before, removalEnd, true
		}
		previousEnd = valueEnd
	}
	return 0, 0, 0, 0, false
}

func redactEventList(raw jsontext.Value) jsontext.Value {
	d := jsontext.NewDecoder(bytes.NewReader(raw))
	if _, err := d.ReadToken(); err != nil {
		return raw
	}
	result := make([]byte, 0, len(raw))
	previous := 0
	for d.PeekKind() != ']' && d.PeekKind() != 0 {
		value, err := d.ReadValue()
		if err != nil {
			return raw
		}
		end := int(d.InputOffset())
		start := end - len(value)
		result = append(result, raw[previous:start]...)
		result = append(result, redactEventJSON(value)...)
		previous = end
	}
	if d.PeekKind() != ']' {
		return raw
	}
	return append(result, raw[previous:]...)
}
