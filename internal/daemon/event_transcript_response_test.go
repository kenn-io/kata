package daemon

import (
	"encoding/json"
	"github.com/danielgtaylor/huma/v2"
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"testing"
)

func TestRedactEventTranscript(t *testing.T) {
	got := redactEventJSON([]byte(`[{"payload":"{\"x\":1,\"transcript\":{\"agent\":\"worker\"}}","content_hash":"abc"}]`))
	if strings.Contains(string(got), "transcript") || !strings.Contains(string(got), "abc") || !strings.Contains(string(got), `\"x\":1`) {
		t.Fatalf("redaction: %s", got)
	}
}

type projectionBase interface{ huma.Context }

type projectionContext struct {
	projectionBase
	method string
	path   string
}

func (c projectionContext) Method() string { return c.method }
func (c projectionContext) URL() url.URL   { return url.URL{Path: c.path} }

func TestOmitEventTranscriptsRoutes(t *testing.T) {
	value := map[string]any{"event": map[string]any{"payload": `{"transcript":{"agent":"worker","session_id":"test"}}`, "content_hash": "abc"}}
	for _, path := range []string{"/api/v1/projects/1/issues", "/api/v1/projects/1/issues/ref", "/api/v1/projects/1/issues/ref/actions/restore"} {
		projected, err := omitEventTranscripts(projectionContext{method: http.MethodPost, path: path}, "", value)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := json.Marshal(projected)
		if err != nil || strings.Contains(string(raw), "transcript") || !strings.Contains(string(raw), "abc") {
			t.Fatalf("%s: %s %v", path, raw, err)
		}
	}
	unchanged := map[string]any{"event": map[string]any{"payload": `{}`}}
	projected, err := omitEventTranscripts(projectionContext{method: http.MethodPost, path: "/api/v1/projects/1/issues"}, "", unchanged)
	if err != nil {
		t.Fatal(err)
	}
	if reflect.ValueOf(projected).Pointer() != reflect.ValueOf(unchanged).Pointer() {
		t.Fatal("unchanged response was re-encoded")
	}
}

func TestRedactEventPreservesOtherBytes(t *testing.T) {
	input := `{"z":1, "payload":{"x": 2, "transcript":{"agent":"a"}, "y":3}, "a":4}`
	want := `{"z":1, "payload":{"x": 2, "y":3}, "a":4}`
	if got := string(redactEventJSON([]byte(input))); got != want {
		t.Fatalf("got %s, want %s", got, want)
	}
}

func TestRedactEventPreservesStringEscapes(t *testing.T) {
	input := `{"payload":"{\"x\":\"\u0061\",\"transcript\":{},\"y\":1}", "z":2}`
	want := `{"payload":"{\"x\":\"\u0061\",\"y\":1}", "z":2}`
	if got := string(redactEventJSON([]byte(input))); got != want {
		t.Fatalf("got %s, want %s", got, want)
	}
}

func TestRedactEventArrayPreservesOtherBytes(t *testing.T) {
	input := `[ {"z": 1, "payload":{"transcript":{}, "x":2}} , {"x":3} ]`
	want := `[ {"z": 1, "payload":{ "x":2}} , {"x":3} ]`
	if got := string(redactEventJSON([]byte(input))); got != want {
		t.Fatalf("got %s, want %s", got, want)
	}
}
