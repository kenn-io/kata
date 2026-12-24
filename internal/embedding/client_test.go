package embedding

import (
	"context"
	"encoding/json"
	"errors"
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

func TestNewTrustsPrivateNetworkOnlyWhenConfigured(t *testing.T) {
	for _, trust := range []bool{false, true} {
		_, err := New(Config{BaseURL: "http://192.168.0.10/v1", Model: "m", Dims: 2, TrustPrivateNetwork: trust})
		if (err == nil) != trust {
			t.Errorf("TrustPrivateNetwork %v: err = %v", trust, err)
		}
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
	cfg.API = "kit"
	kit, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if current, err := kit.Space().Matches(openai.Generation().Fingerprint()); err != nil || current {
		t.Fatalf("Kit roles must rebuild vectors embedded without them: current=%t err=%v", current, err)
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

func TestRemoteTimeoutDefault(t *testing.T) {
	c, err := New(Config{BaseURL: "http://127.0.0.1:1234/v1", Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	if c.http.Timeout != 30*time.Second {
		t.Fatalf("timeout = %s, want 30s", c.http.Timeout)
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
