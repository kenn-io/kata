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
	get := func(k string) string { return env[k] }
	ref, source, err := Discover(get, map[string]string{"pi": "PI_SESSION"})
	if err != nil || ref == nil || ref.Agent != "pi" || source != "PI_SESSION" {
		t.Fatalf("discovery: %#v %q %v", ref, source, err)
	}
	env["KATA_TRANSCRIPT_AGENT"], env["KATA_TRANSCRIPT_SESSION_ID"] = "worker", "override"
	ref, _, err = Discover(get, map[string]string{"pi": "PI_SESSION"})
	if err != nil || ref.Agent != "worker" {
		t.Fatalf("override: %#v %v", ref, err)
	}
	delete(env, "KATA_TRANSCRIPT_AGENT")
	delete(env, "KATA_TRANSCRIPT_SESSION_ID")
	env["OTHER_SESSION"] = "different"
	if _, _, err := Discover(get, map[string]string{"pi": "PI_SESSION", "other": "OTHER_SESSION"}); err == nil {
		t.Fatal("ambiguous session accepted")
	}
}
