package daemontest

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/embedding"
	"go.kenn.io/kata/internal/vector"
)

// FailingEmbedClient builds a real *embedding.Client pointed at a server that
// always errors, so the vector leg fails the way an unreachable endpoint would.
func FailingEmbedClient(t *testing.T, status int) *embedding.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"error":"unavailable"}`))
	}))
	t.Cleanup(srv.Close)
	c, err := embedding.New(embedding.Config{Credential: config.EmbeddingCredential{Key: "example-key", Source: "inline"}, BaseURL: srv.URL, Model: "m", Dims: 2})
	if err != nil {
		t.Fatalf("new embedding client: %v", err)
	}
	return c
}

// FixedVectorEmbedClient builds a real *embedding.Client (model "m") pointed
// at a stub server that always returns vec for every input, regardless of
// text. Tests use it to make both the fill and the query embed deterministic,
// so every indexed document scores identically and the test isolates
// project/deleted filtering rather than ranking.
func FixedVectorEmbedClient(t *testing.T, vec []float32) *embedding.Client {
	t.Helper()
	return FixedVectorEmbedClientModel(t, "m", vec)
}

// FixedVectorEmbedClientModel is FixedVectorEmbedClient with a caller-chosen
// model name, for tests that need two clients whose generation fingerprints
// differ while their dimensionality matches.
func FixedVectorEmbedClientModel(t *testing.T, model string, vec []float32) *embedding.Client {
	t.Helper()
	return MappedVectorEmbedClient(t, model, len(vec), func(string) []float32 { return vec })
}

// MappedVectorEmbedClient builds a real *embedding.Client whose stub server
// returns vecFor(input) per input, so tests can craft content-dependent
// vectors (e.g. distractors on one axis, the target off-axis).
func MappedVectorEmbedClient(t *testing.T, model string, dims int, vecFor func(string) []float32) *embedding.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Input []string `json:"input"`
		}
		if err := json.UnmarshalRead(r.Body, &req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		data := make([]map[string]any, len(req.Input))
		for i, in := range req.Input {
			data[i] = map[string]any{"embedding": vecFor(in)}
		}
		_ = json.MarshalWrite(w, map[string]any{"data": data})
	}))
	t.Cleanup(srv.Close)
	c, err := embedding.New(embedding.Config{BaseURL: srv.URL, Model: model, Dims: dims})
	if err != nil {
		t.Fatalf("new embedding client: %v", err)
	}
	return c
}

// LabelAxisEmbedClient ranks issues by title prefix rather than content, in
// three tiers of the query axis: "distractor" issues sit just below it (cosine
// 0.9), "target" issues far below it but still above the cosine floor (0.6),
// and everything else — the query text included — exactly on it (1.0). Fixing
// the tiers this way keeps KNN order independent of how equal scores are
// broken, which matters once a fixture runs to a thousand chunks.
func LabelAxisEmbedClient(t *testing.T) *embedding.Client {
	t.Helper()
	return MappedVectorEmbedClient(t, "m", 4, func(text string) []float32 {
		switch {
		case strings.HasPrefix(text, "distractor"):
			return []float32{0.9, 0.43589, 0, 0}
		case strings.HasPrefix(text, "target"):
			return []float32{0.6, 0.8, 0, 0}
		default:
			return []float32{1, 0, 0, 0}
		}
	})
}

// CeilingSurvivors is how many labeled issues the ceiling corpus keeps inside
// the candidate ceiling: enough to fill a small limit, too few for a large one.
const CeilingSurvivors = 3

// SeedLabelCeilingCorpus creates the shape a label-filtered deep retry cannot
// see past: KnnDeepLimit unlabeled distractors, CeilingSurvivors labeled issues
// ranked above them, and one labeled issue ranked below them and so pushed off
// the end of the ceiling. It returns that unreachable issue. Filling the
// generation is left to the caller, which may still be seeding other projects.
func SeedLabelCeilingCorpus(ctx context.Context, t *testing.T, store db.Storage, projectID int64, deepLimit int) db.Issue {
	t.Helper()
	label := func(iss db.Issue) {
		t.Helper()
		if _, err := store.AddLabel(ctx, iss.ID, "bug", "a"); err != nil {
			t.Fatal(err)
		}
	}
	create := func(title string) db.Issue {
		t.Helper()
		iss, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
			ProjectID: projectID, Title: title, Body: "x", Author: "a",
		})
		if err != nil {
			t.Fatal(err)
		}
		return iss
	}
	for i := range CeilingSurvivors {
		label(create(fmt.Sprintf("labeled login race %d", i)))
	}
	for i := range deepLimit {
		create(fmt.Sprintf("distractor %d", i))
	}
	beyond := create("target semantic-only candidate")
	label(beyond)
	return beyond
}

// OpenTestVectorIndex opens a fresh vector.Index at a temp path and registers
// cleanup.
func OpenTestVectorIndex(t *testing.T) *vector.Index {
	t.Helper()
	t.Setenv("KATA_TEST_FAST_SQLITE", "1")
	idx, err := vector.Open(t.Context(), filepath.Join(t.TempDir(), "vectors.db"))
	if err != nil {
		t.Fatalf("open vector index: %v", err)
	}
	t.Cleanup(func() { _ = idx.Close() })
	return idx
}
