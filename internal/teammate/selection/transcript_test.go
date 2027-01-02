package selection

import (
	"net/http"
	"testing"

	"go.kenn.io/kata/internal/transcript"
)

func TestTranscriptHeaderScope(t *testing.T) {
	caller := transcript.Encode(transcript.Stamp{Agent: "worker", SessionID: "caller", Project: "example"})
	for _, suffix := range []string{"", "/actions/close"} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "https://example.com/api/v1/projects/1/issues/a"+suffix, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set(transcript.Header, caller)
		if err := EditRequest(req.Context(), req, "https://example.com"); err != nil {
			t.Fatal(err)
		}
		if got := req.Header.Get(transcript.Header); got != caller {
			t.Errorf("%s: got %q, want caller transcript %q", req.URL, got, caller)
		}
	}
	ctx := WithTranscriptProject(WithTranscriptPolicy(t.Context(), func(project string) string {
		return transcript.Encode(transcript.Stamp{Agent: "worker", SessionID: "one", Project: project})
	}), "example")
	for _, tc := range []struct {
		method, url string
		want        bool
	}{
		{"PATCH", "https://example.com/api/v1/projects/1/issues/a", true},
		{"POST", "https://example.com/api/v1/projects/1/ready/actions/claim", true},
		{"GET", "https://example.com/api/v1/projects/1/issues/a", false},
		{"POST", "https://other.example/api/v1/projects/1/issues/a", false},
		{"POST", "https://example.com/api/v1/projects/1/issues/a/actions/close", false},
	} {
		req, err := http.NewRequestWithContext(ctx, tc.method, tc.url, nil)
		if err != nil {
			t.Fatal(err)
		}
		if tc.method == "GET" || req.URL.Host == "other.example" {
			req.Header.Set(transcript.Header, caller)
		}
		if err := EditRequest(ctx, req, "https://example.com"); err != nil {
			t.Fatal(err)
		}
		if (req.Header.Get(transcript.Header) != "") != tc.want {
			t.Fatalf("%s %s: %q", tc.method, tc.url, req.Header.Get(transcript.Header))
		}
	}
}
