package config

import (
	"testing"

	"go.kenn.io/kata/internal/transcript"
)

func TestEventStampPolicy(t *testing.T) {
	ref := &transcript.Transcript{Agent: "worker", SessionID: "one"}
	off, on := CloseTranscriptOff, CloseTranscriptOn
	cfg := CloseTranscriptConfig{Mode: on, AgentsViewURL: "https://example.com", Project: map[string]CloseTranscriptTarget{"disabled": {Mode: &off}, "named": {AgentsViewURL: "https://example.org"}}}
	if got := cfg.EventStamp(ref, ""); got.Agent != "" {
		t.Fatalf("unknown project: %#v", got)
	}
	if got := cfg.EventStamp(ref, "disabled"); got.Agent != "" {
		t.Fatalf("disabled: %#v", got)
	}
	if got := cfg.EventStamp(ref, "named"); got.Project != "named" || got.URL != "https://example.org/sessions/worker/one" {
		t.Fatalf("target: %#v", got)
	}
	cfg.override = &on
	if got := cfg.EventStamp(ref, "disabled"); got.Project != "disabled" {
		t.Fatalf("override: %#v", got)
	}
}
