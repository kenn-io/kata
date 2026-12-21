package daemon

import (
	"strings"
	"testing"
)

func TestRedactEventTranscript(t *testing.T) {
	got := redactEventJSON([]byte(`[{"payload":"{\"x\":1,\"transcript\":{\"agent\":\"worker\"}}","content_hash":"abc"}]`))
	if strings.Contains(string(got), "transcript") || strings.Contains(string(got), "abc") || !strings.Contains(string(got), `\"x\":1`) {
		t.Fatalf("redaction: %s", got)
	}
}
