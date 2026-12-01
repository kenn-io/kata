package embedding

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kit/embedclient"
)

func newFakeServer(t *testing.T, status int, body string, retryAfter string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/embeddings" {
			t.Errorf("unexpected path %q", r.URL.Path)
		}
		if retryAfter != "" {
			w.Header().Set("Retry-After", retryAfter)
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
}

func TestEmbedNormalizesVectors(t *testing.T) {
	srv := newFakeServer(t, 200, `{"data":[{"embedding":[3,4]}]}`, "")
	defer srv.Close()
	c, err := New(Config{BaseURL: srv.URL, Model: "m", Dims: 2})
	if err != nil {
		t.Fatal(err)
	}
	vecs, err := c.Embed(t.Context(), []string{"hello"})
	if err != nil {
		t.Fatal(err)
	}
	// [3,4] normalized is [0.6,0.8].
	if math.Abs(float64(vecs[0][0])-0.6) > 1e-6 || math.Abs(float64(vecs[0][1])-0.8) > 1e-6 {
		t.Fatalf("not normalized: %v", vecs[0])
	}
}

func TestEmbedRecordsProviderFailures(t *testing.T) {
	srv := newFakeServer(t, 200, `{}`, "")
	address := srv.URL
	srv.Close()
	c, err := New(Config{BaseURL: address, Model: "m", Dims: 2})
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.Embed(t.Context(), []string{"private task one", "private task two", "private task three"})
	if err == nil {
		t.Fatal("expected connection failure")
	}
	h := c.CredentialHealth()
	if h.LastError != "embedding provider: connection refused" || strings.Contains(h.LastError, address) || strings.Contains(h.LastError, "private task") {
		t.Fatalf("unexpected health: %+v", h)
	}

	status := http.StatusInternalServerError
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		if status == http.StatusOK {
			_, _ = w.Write([]byte(`{"data":[{"embedding":[3,4]}]}`))
		} else {
			_, _ = w.Write([]byte(`private task`))
		}
	}))
	t.Cleanup(provider.Close)
	c, err = New(Config{BaseURL: provider.URL, Model: "m", Dims: 2})
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.Embed(t.Context(), []string{"private task"})
	if err == nil {
		t.Fatal("expected provider failure")
	}
	h = c.CredentialHealth()
	if h.LastError != "embedding provider returned an error" || h.LastErrorStatus != 500 {
		t.Fatalf("unexpected health: %+v", h)
	}
	status = http.StatusOK
	if _, err = c.Embed(t.Context(), []string{"private task"}); err != nil {
		t.Fatal(err)
	}
	h = c.CredentialHealth()
	if h.LastError != "" || h.LastErrorStatus != 0 {
		t.Fatalf("failure not cleared: %+v", h)
	}
}

func TestEmbedRecordsInvalidProviderResponse(t *testing.T) {
	srv := newFakeServer(t, 200, `{"data":[{"embedding":[3,4]}]}`, "")
	t.Cleanup(srv.Close)
	c, err := New(Config{BaseURL: srv.URL, Model: "m", Dims: 2})
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.Embed(t.Context(), []string{"private task one", "private task two", "private task three"})
	if err == nil {
		t.Fatal("expected invalid response")
	}
	h := c.CredentialHealth()
	if h.LastError != "embedding request failed" || h.LastErrorStatus != 0 {
		t.Fatalf("unexpected health: %+v", h)
	}
}

func TestEmbedRejectsNullComponent(t *testing.T) {
	// encoding/json leaves a float32 untouched when the JSON element is null,
	// so without decode-level rejection a null component silently becomes 0
	// and the corrupted vector is stamped as complete.
	srv := newFakeServer(t, 200, `{"data":[{"embedding":[0.5,null]}]}`, "")
	defer srv.Close()
	c, _ := New(Config{BaseURL: srv.URL, Model: "m", Dims: 2})
	_, err := c.Embed(t.Context(), []string{"x"})
	if err == nil || !strings.Contains(err.Error(), "null") {
		t.Fatalf("want null-component error, got %v", err)
	}
}

func TestEmbedRejectsZeroNormVector(t *testing.T) {
	// A zero-norm vector cannot participate in cosine distance; persisting it
	// poisons search rankings with no signal that a re-embed is needed.
	srv := newFakeServer(t, 200, `{"data":[{"embedding":[0,0]}]}`, "")
	defer srv.Close()
	c, _ := New(Config{BaseURL: srv.URL, Model: "m", Dims: 2})
	_, err := c.Embed(t.Context(), []string{"x"})
	if err == nil || !strings.Contains(err.Error(), "zero norm") {
		t.Fatalf("want zero-norm error, got %v", err)
	}
}

func TestEmbedDimsMismatchErrors(t *testing.T) {
	srv := newFakeServer(t, 200, `{"data":[{"embedding":[1,2,3]}]}`, "")
	defer srv.Close()
	c, _ := New(Config{BaseURL: srv.URL, Model: "m", Dims: 2})
	_, err := c.Embed(t.Context(), []string{"x"})
	if err == nil {
		t.Fatal("expected dims-mismatch error")
	}
}

func TestEmbed401IsDefinitive(t *testing.T) {
	srv := newFakeServer(t, 401, `{"error":"bad key"}`, "")
	defer srv.Close()
	c, _ := New(Config{BaseURL: srv.URL, Model: "m", Dims: 2})
	_, err := c.Embed(t.Context(), []string{"x"})
	var apiErr *embedclient.APIError
	if !errors.As(err, &apiErr) || !apiErr.CredentialsRejected() {
		t.Fatalf("want definitive APIError, got %v", err)
	}
}

func TestEmbed429CarriesRetryAfter(t *testing.T) {
	srv := newFakeServer(t, 429, `{}`, "7")
	defer srv.Close()
	c, _ := New(Config{BaseURL: srv.URL, Model: "m", Dims: 2})
	_, err := c.Embed(t.Context(), []string{"x"})
	var apiErr *embedclient.APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("want APIError, got %v", err)
	}
	if apiErr.InputRejected() || apiErr.CredentialsRejected() || apiErr.StatusCode == http.StatusNotFound {
		t.Fatal("429 must not be definitive")
	}
	if apiErr.RetryAfter != 7*time.Second {
		t.Fatalf("RetryAfter = %v, want 7s", apiErr.RetryAfter)
	}
}

func TestEmbed429RetryAfterHTTPDate(t *testing.T) {
	// A future HTTP-date Retry-After must be converted to a positive delay,
	// bounded by the offset (plus a little slack for the round trip).
	const offset = 30 * time.Second
	future := time.Now().UTC().Add(offset).Format(http.TimeFormat)
	srv := newFakeServer(t, 429, `{}`, future)
	defer srv.Close()
	c, _ := New(Config{BaseURL: srv.URL, Model: "m", Dims: 2})
	_, err := c.Embed(t.Context(), []string{"x"})
	var apiErr *embedclient.APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("want APIError, got %v", err)
	}
	if apiErr.RetryAfter <= 0 {
		t.Fatalf("RetryAfter = %v, want a positive delay from the HTTP-date", apiErr.RetryAfter)
	}
	// http.TimeFormat has 1-second resolution, so the parsed instant can sit up
	// to a second beyond `offset`; add slack for that plus request latency.
	if apiErr.RetryAfter > offset+5*time.Second {
		t.Fatalf("RetryAfter = %v, want <= %v", apiErr.RetryAfter, offset+5*time.Second)
	}
}

func TestEmbed429RetryAfterPastHTTPDateClampsToZero(t *testing.T) {
	// A past HTTP-date must clamp to 0, never a negative backoff.
	past := time.Now().UTC().Add(-1 * time.Hour).Format(http.TimeFormat)
	srv := newFakeServer(t, 429, `{}`, past)
	defer srv.Close()
	c, _ := New(Config{BaseURL: srv.URL, Model: "m", Dims: 2})
	_, err := c.Embed(t.Context(), []string{"x"})
	var apiErr *embedclient.APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("want APIError, got %v", err)
	}
	if apiErr.RetryAfter != 0 {
		t.Fatalf("RetryAfter = %v, want 0 (past date clamped)", apiErr.RetryAfter)
	}
}

func TestEmbedBatchesPreserveOrder(t *testing.T) {
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/embeddings" {
			t.Errorf("unexpected path %q", r.URL.Path)
		}
		calls++
		var req struct {
			Model string   `json:"model"`
			Input []string `json:"input"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode request: %v", err)
		}
		// Encode each input's position into a distinct raw vector so the test
		// can verify global ordering even though the server sees only one batch
		// per call. Input "n" -> raw vector [n+1, 1].
		data := make([]map[string]any, len(req.Input))
		for i, s := range req.Input {
			n, err := strconv.Atoi(s)
			if err != nil {
				t.Errorf("input %q not an integer: %v", s, err)
			}
			data[i] = map[string]any{"embedding": []float32{float32(n + 1), 1}}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	defer srv.Close()

	c, err := New(Config{BaseURL: srv.URL, Model: "m", Dims: 2, BatchSize: 2})
	if err != nil {
		t.Fatal(err)
	}
	inputs := []string{"0", "1", "2", "3", "4"}
	vecs, err := c.Embed(t.Context(), inputs)
	if err != nil {
		t.Fatal(err)
	}
	if len(vecs) != len(inputs) {
		t.Fatalf("got %d vectors, want %d", len(vecs), len(inputs))
	}
	// 5 inputs at BatchSize 2 -> ceil(5/2) = 3 HTTP calls.
	if calls != 3 {
		t.Fatalf("server received %d calls, want 3", calls)
	}
	for i := range inputs {
		length := float32(math.Sqrt(float64((i+1)*(i+1) + 1)))
		want := []float32{float32(i+1) / length, 1 / length}
		if math.Abs(float64(vecs[i][0]-want[0])) > 1e-6 || math.Abs(float64(vecs[i][1]-want[1])) > 1e-6 {
			t.Fatalf("vec[%d] = %v, want %v (out of order or wrong batch)", i, vecs[i], want)
		}
	}
}

func TestEmbedKeyOnlyToConfiguredOrigin(t *testing.T) {
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{{"embedding": []float32{1, 0}}}})
	}))
	defer srv.Close()
	c, _ := New(Config{BaseURL: srv.URL, Model: "m", Dims: 2, Credential: config.EmbeddingCredential{Key: "secret", Source: "inline"}})
	if _, err := c.Embed(t.Context(), []string{"x"}); err != nil {
		t.Fatal(err)
	}
	if gotAuth != "Bearer secret" {
		t.Fatalf("auth header = %q", gotAuth)
	}
}

func TestNewRejectsUnsafeBaseURLWithoutAPIKey(t *testing.T) {
	_, err := New(Config{BaseURL: "http://example.com/v1", Model: "m", Dims: 2})
	if err == nil {
		t.Fatal("expected unsafe plaintext public URL to be rejected without an API key")
	}
}

func TestGenerationFingerprintComponents(t *testing.T) {
	c1, _ := New(Config{BaseURL: "http://127.0.0.1:9", Model: "m", Dims: 4})
	c2, _ := New(Config{BaseURL: "http://127.0.0.1:9", Model: "m", Dims: 4, Salt: "s"})
	c3, _ := New(Config{BaseURL: "http://127.0.0.1:9", Model: "m2", Dims: 4})
	g1, g2, g3 := c1.Generation(), c2.Generation(), c3.Generation()
	if g1.Params["recipe"] != "2" {
		t.Fatalf("recipe param = %q, want \"2\"", g1.Params["recipe"])
	}
	if _, ok := g1.Params["salt"]; ok {
		t.Fatal("empty salt must be omitted from params")
	}
	fps := map[string]bool{g1.Fingerprint(): true, g2.Fingerprint(): true, g3.Fingerprint(): true}
	if len(fps) != 3 {
		t.Fatalf("model/salt must each change the fingerprint, got %d distinct", len(fps))
	}
	cfg := Config{BaseURL: "https://example.com/publishers/google/models", Model: "gemini-embedding-001", Dims: 4}
	openai, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	cfg.API = "vertex"
	vertex, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if vertex.Generation().Fingerprint() == openai.Generation().Fingerprint() {
		t.Fatal("Vertex and OpenAI must use separate generations")
	}
}

func TestEncodeFuncRecoversPanic(t *testing.T) {
	c, _ := New(Config{BaseURL: "http://127.0.0.1:9", Model: "m"})
	enc := c.EncodeFunc()
	// nil ctx makes http.NewRequestWithContext panic-free but forcing a panic
	// requires a hostile transport; instead verify the recover wrapper directly.
	c.http.Transport = roundTripperFunc(func(*http.Request) (*http.Response, error) { panic("boom") })
	_, err := enc(t.Context(), []string{"x"})
	if err == nil || !strings.Contains(err.Error(), "encoder panic") {
		t.Fatalf("want recovered panic error, got %v", err)
	}
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestEmbedRejectsCrossOriginRedirectWithoutAPIKey(t *testing.T) {
	var redirected bool
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		redirected = true
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{{"embedding": []float32{1, 0}}}})
	}))
	defer target.Close()

	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/embeddings", http.StatusTemporaryRedirect)
	}))
	defer redirector.Close()

	c, err := New(Config{BaseURL: redirector.URL, Model: "m", Dims: 2})
	if err != nil {
		t.Fatalf("new embedding client: %v", err)
	}
	_, err = c.Embed(t.Context(), []string{"x"})
	if err == nil {
		t.Fatal("expected cross-origin redirect to be rejected without an API key")
	}
	if redirected {
		t.Fatal("embedding payload followed cross-origin redirect")
	}
	if !strings.Contains(err.Error(), "origin") {
		t.Fatalf("error = %v, want origin context", err)
	}
}

func TestEmbedTimeoutSplitsBatch(t *testing.T) {
	var sizes []int
	c, err := New(Config{BaseURL: "http://127.0.0.1:1234/v1", Model: "m", Dims: 2, BatchSize: 4})
	if err != nil {
		t.Fatal(err)
	}
	c.http.Transport = roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		var req struct {
			Input []string `json:"input"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			return nil, err
		}
		sizes = append(sizes, len(req.Input))
		if len(req.Input) > 2 {
			return nil, &timeoutError{}
		}
		data := make([]map[string]any, len(req.Input))
		for i := range data {
			data[i] = map[string]any{"embedding": []float32{1, 0}}
		}
		body, err := json.Marshal(map[string]any{"data": data})
		if err != nil {
			return nil, err
		}
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(body))}, nil
	})
	vectors, err := c.Embed(t.Context(), []string{"a", "b", "c", "d"})
	if err != nil {
		t.Fatal(err)
	}
	if len(vectors) != 4 || !slices.Equal(sizes, []int{4, 2, 2}) {
		t.Fatalf("vectors %v, request sizes %v", vectors, sizes)
	}
}

func TestRemoteTimeoutDefault(t *testing.T) {
	c, err := New(Config{BaseURL: "http://127.0.0.1:1234/v1", Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	if c.http.Timeout != 30*time.Second {
		t.Fatalf("timeout = %s, want 30s", c.http.Timeout)
	}
}

func TestEmbedTimeoutMessage(t *testing.T) {
	c, err := New(Config{BaseURL: "http://127.0.0.1:1234/v1", Model: "m", Dims: 2})
	if err != nil {
		t.Fatal(err)
	}
	c.http.Transport = roundTripperFunc(func(*http.Request) (*http.Response, error) {
		return nil, &timeoutError{}
	})
	_, err = c.Embed(t.Context(), []string{"a"})
	if err == nil || !strings.Contains(err.Error(), "embed request timed out") {
		t.Fatalf("expected timeout message, got %v", err)
	}
}

func TestEmbedRetryUsesSmallerBatchAfterTimeout(t *testing.T) {
	testEmbedRetryAfterTimeout(t, Config{Endpoint: func(context.Context) (string, error) { return "http://127.0.0.1:1234/v1", nil }, Model: "m", Dims: 2, BatchSize: 4}, []int{4, 2, 1, 1})
}

func TestConfiguredEmbedRetryKeepsBatchAfterTimeout(t *testing.T) {
	testEmbedRetryAfterTimeout(t, Config{BaseURL: "http://127.0.0.1:1234/v1", Model: "m", Dims: 2, BatchSize: 4}, []int{4, 2, 1, 4, 2, 1})
}

func testEmbedRetryAfterTimeout(t *testing.T, cfg Config, want []int) {
	t.Helper()
	var sizes []int
	c, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	c.http.Transport = roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		var req struct {
			Input []string `json:"input"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			return nil, err
		}
		sizes = append(sizes, len(req.Input))
		return nil, &timeoutError{}
	})
	for range 2 {
		_, err := c.Embed(t.Context(), []string{"a", "b", "c", "d"})
		if err == nil {
			t.Fatal("expected timeout")
		}
	}
	if !slices.Equal(sizes, want) {
		t.Fatalf("request sizes = %v, want %v", sizes, want)
	}
}

type timeoutError struct{}

func (*timeoutError) Error() string { return "timeout" }
func (*timeoutError) Timeout() bool { return true }
