package transcript

import (
	"strings"
	"testing"
)

func TestEventHeader(t *testing.T) {
	stamp := Stamp{Transcript: Transcript{Agent: "worker", SessionID: "session-1", URL: "https://example.com/" + strings.Repeat("x", 2000)}, Project: "example"}
	encoded := Encode(stamp)
	decoded := Decode(encoded)
	if decoded.SessionID != stamp.SessionID || decoded.Project != "example" || decoded.URL != "" {
		t.Fatalf("round trip: %#v", decoded)
	}
	stamp.Project = strings.Repeat("x", 2000)
	if Encode(stamp) != "" {
		t.Fatal("oversized stamp accepted")
	}
	if Decode(`{"agent":"!"}`).Agent != "" {
		t.Fatal("invalid header accepted")
	}
}

func TestDiscoverSessions(t *testing.T) {
	env := map[string]string{"PI_SESSION": "abc"}
	ref, source, err := Discover(func(k string) string { return env[k] }, map[string]string{"pi": "PI_SESSION"})
	if err != nil || ref == nil || ref.Agent != "pi" || source != "PI_SESSION" {
		t.Fatalf("discovery: %#v %q %v", ref, source, err)
	}
}
