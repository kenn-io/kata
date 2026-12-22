package daemon

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"net/http"
	"strings"

	"github.com/danielgtaylor/huma/v2"
	"go.kenn.io/kata/internal/db"
)

// omitEventTranscripts projects write responses while preserving stored events.
func omitEventTranscripts(ctx huma.Context, _ string, value any) (any, error) {
	path := ctx.URL().Path
	if (ctx.Method() != http.MethodPost && ctx.Method() != http.MethodPut && ctx.Method() != http.MethodPatch && ctx.Method() != http.MethodDelete) || (!strings.Contains(path, "/issues/") && !strings.HasSuffix(path, "/issues")) || strings.HasSuffix(path, "/actions/close") {
		return value, nil
	}
	return issueWriteResponse{value}, nil
}

type issueWriteResponse struct{ value any }

func (r issueWriteResponse) MarshalJSONTo(out *jsontext.Encoder) error {
	return json.MarshalEncode(out, r.value, redactEventTranscripts)
}

// Encode a copy so the event used for storage and replay retains its session.
var redactEventTranscripts = json.WithMarshalers(json.MarshalToFunc(func(out *jsontext.Encoder, event db.Event) error {
	var payload map[string]jsontext.Value
	if strings.Contains(event.Payload, "transcript") && json.Unmarshal([]byte(event.Payload), &payload) == nil && payload["transcript"] != nil {
		delete(payload, "transcript")
		raw, err := json.Marshal(payload, json.Deterministic(true))
		if err != nil {
			return err
		}
		event.Payload = string(raw)
	}
	type projectedEvent db.Event
	return json.MarshalEncode(out, projectedEvent(event))
}))
