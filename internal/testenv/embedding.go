package testenv

import (
	"context"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"testing"
)

// NewEmbeddingServer starts a test provider. embed maps each input to its
// vector; nil embeds every input as {1, 0}. onRequest observes each request.
func NewEmbeddingServer(t *testing.T, embed func(string) []float32, onRequest ...func()) *httptest.Server {
	t.Helper()
	return NewEmbeddingServerWithContext(t, func(_ context.Context, input string) []float32 {
		if embed == nil {
			return []float32{1, 0}
		}
		return embed(input)
	}, onRequest...)
}

// NewEmbeddingServerWithContext lets the provider observe request cancellation.
func NewEmbeddingServerWithContext(t *testing.T, embed func(context.Context, string) []float32, onRequest ...func()) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if len(onRequest) != 0 {
			onRequest[0]()
		}
		var request struct {
			Input []string `json:"input"`
		}
		if err := json.UnmarshalRead(r.Body, &request); err != nil {
			t.Error(err)
			return
		}
		data := make([]map[string]any, len(request.Input))
		for i, input := range request.Input {
			vector := embed(r.Context(), input)
			if r.Context().Err() != nil {
				return
			}
			data[i] = map[string]any{"embedding": vector, "index": i}
		}
		if err := json.MarshalWrite(w, map[string]any{"data": data}); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(server.Close)
	return server
}
