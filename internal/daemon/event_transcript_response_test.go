package daemon

import (
	"encoding/json/v2"
	"net/http"
	"net/url"
	"testing"

	"github.com/danielgtaylor/huma/v2"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

type projectionBase interface{ huma.Context }

type projectionContext struct {
	projectionBase
	method string
	path   string
}

func (c projectionContext) Method() string { return c.method }
func (c projectionContext) URL() url.URL   { return url.URL{Path: c.path} }

func TestOmitEventTranscriptsRoutes(t *testing.T) {
	event := db.Event{Payload: `{"x":9007199254740993,"transcript":{"agent":"worker"},"y":"<\n>"}`, ContentHash: "abc"}
	plain := db.Event{Payload: `{"z": 1, "a": 2}`}
	value := map[string]any{"event": &event, "original_event": &event, "events": []db.Event{event, plain}, "replay_events": []db.Event{event}}
	for _, path := range []string{"/api/v1/projects/1/issues", "/api/v1/projects/1/issues/ref"} {
		projected, err := omitEventTranscripts(projectionContext{method: http.MethodPost, path: path}, "", value)
		require.NoError(t, err)
		raw, err := json.Marshal(projected)
		require.NoError(t, err)
		require.NotContains(t, string(raw), "transcript")
		var response struct {
			Events []db.Event `json:"events"`
		}
		require.NoError(t, json.Unmarshal(raw, &response))
		require.Len(t, response.Events, 2)
		require.Equal(t, "abc", response.Events[0].ContentHash)
		require.Contains(t, response.Events[0].Payload, "9007199254740993")
		require.JSONEq(t, `{"x":9007199254740993,"y":"<\n>"}`, response.Events[0].Payload)
		require.Equal(t, plain.Payload, response.Events[1].Payload)
		require.Contains(t, event.Payload, "transcript")
	}
}
