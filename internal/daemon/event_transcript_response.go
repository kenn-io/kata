package daemon

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"net/http"
	"strings"
	"unicode/utf8"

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
	payloadRaw := raw[start:end]
	var payloadString string
	isString := json.Unmarshal(payloadRaw, &payloadString) == nil
	if isString {
		payloadRaw = jsontext.Value(payloadString)
	}
	_, _, removeStart, removeEnd, ok := objectMember(payloadRaw, "transcript")
	if !ok {
		return raw
	}
	encoded := append(append([]byte{}, payloadRaw[:removeStart]...), payloadRaw[removeEnd:]...)
	if isString {
		encoded = removeJSONStringSpan(raw[start:end], removeStart, removeEnd)
		if encoded == nil {
			return raw
		}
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

// removeJSONStringSpan maps decoded byte offsets to their original JSON spelling.
func removeJSONStringSpan(raw []byte, start, end int) []byte {
	decoded, from, to := 0, -1, -1
	for i := 1; i < len(raw)-1; {
		if decoded == start {
			from = i
		}
		if decoded == end {
			to = i
			break
		}
		n, size := 0, 0
		if raw[i] == '\\' {
			size = 2
			if i+1 < len(raw) && raw[i+1] == 'u' {
				size = 6
				if i+12 <= len(raw)-1 && raw[i+6] == '\\' && raw[i+7] == 'u' {
					size = 12
				}
			}
			if i+size > len(raw)-1 {
				return nil
			}
			var part string
			fragment := append(append([]byte{'"'}, raw[i:i+size]...), '"')
			if json.Unmarshal(fragment, &part) != nil {
				return nil
			}
			n = len(part)
		} else {
			_, size = utf8.DecodeRune(raw[i : len(raw)-1])
			n = size
		}
		decoded += n
		i += size
		if decoded == end {
			to = i
			break
		}
	}
	if from < 0 || to < from {
		return nil
	}
	return append(append([]byte{}, raw[:from]...), raw[to:]...)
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
