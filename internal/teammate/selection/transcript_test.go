package selection

import (
	"net/http"
	"testing"

	"go.kenn.io/kata/internal/transcript"
)

func TestTranscriptHeaderScope(t *testing.T) {
	ctx := WithTranscriptProject(WithTranscriptPolicy(t.Context(), func(project string) string {
		return transcript.Encode(transcript.Stamp{Transcript: transcript.Transcript{Agent: "worker", SessionID: "one"}, Project: project})
	}), "example")
	for _, tc := range []struct {
		method, url string
		want        bool
	}{
		{"PATCH", "https://example.com/api/v1/projects/1/issues/a", true},
		{"GET", "https://example.com/api/v1/projects/1/issues/a", false},
		{"POST", "https://other.example/api/v1/projects/1/issues/a", false},
		{"POST", "https://example.com/api/v1/projects/1/issues/a/actions/close", false},
	} {
		req, err := http.NewRequestWithContext(ctx, tc.method, tc.url, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set(transcript.Header, "inherited")
		if err := EditRequest(ctx, req, "https://example.com"); err != nil {
			t.Fatal(err)
		}
		if (req.Header.Get(transcript.Header) != "") != tc.want {
			t.Fatalf("%s %s: %q", tc.method, tc.url, req.Header.Get(transcript.Header))
		}
	}
}
