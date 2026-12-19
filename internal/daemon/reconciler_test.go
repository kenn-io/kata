package daemon

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/activity"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/pgstore"
	"go.kenn.io/kata/internal/db/sqlitestore"
	"go.kenn.io/kata/internal/embedding"
	"go.kenn.io/kata/internal/testfix"
	"go.kenn.io/kata/internal/vector"
	"go.kenn.io/kit/embedclient"
	kitvec "go.kenn.io/kit/vector"
)

// newReconcilerTestStore opens a real sqlitestore.Store at a temp path and
// registers cleanup. The reconciler exercises live storage rather than a mock
// so the dirty-target predicate and upsert round-trip are covered end to end.
func newReconcilerTestStore(t *testing.T) *sqlitestore.Store {
	t.Helper()
	t.Setenv("KATA_HOME", t.TempDir())
	// Search fixtures seed a thousand issues; flushing each commit to disk dominated their runtime.
	t.Setenv("KATA_TEST_FAST_SQLITE", "1")
	ctx := t.Context()
	d, err := testfix.OpenSQLite(ctx, filepath.Join(t.TempDir(), "kata.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return d
}

func TestReconcilerLeaderRetriesWhenDrainAdmissionReopens(t *testing.T) {
	retry := make(chan struct{})
	attempted := make(chan int, 2)
	released := make(chan struct{})
	calls := 0
	store := newReconcilerTestStore(t)
	r := NewReconciler(
		store,
		openTestVectorIndex(t),
		&fakeEmbedder{model: "m1", dims: 2},
		ReconcilerConfig{
			MinBackoff: time.Millisecond,
			SweepEvery: time.Hour,
			DrainAdmission: func() (*activity.Lease, bool, <-chan struct{}) {
				calls++
				attempted <- calls
				if calls == 1 {
					return nil, false, retry
				}
				return activity.NewLease(func() { close(released) }, nil), true, nil
			},
		},
	)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- r.runLeader(ctx) }()

	select {
	case attempt := <-attempted:
		require.Equal(t, 1, attempt)
	case <-time.After(time.Second):
		t.Fatal("reconciler did not attempt drain admission")
	}
	select {
	case attempt := <-attempted:
		t.Fatalf("reconciler retried before admission reopened: attempt %d", attempt)
	default:
	}

	close(retry)
	select {
	case attempt := <-attempted:
		require.Equal(t, 2, attempt)
	case <-time.After(time.Second):
		t.Fatal("reconciler did not retry after admission reopened")
	}
	select {
	case <-released:
	case <-time.After(time.Second):
		t.Fatal("reconciler did not finish the admitted cycle")
	}
	require.NotNil(t, r.Health().LastSuccessAt)
	cancel()
	require.ErrorIs(t, <-done, context.Canceled)
}

// openTestVectorIndex opens a fresh vector.Index at a temp path and registers
// cleanup.
func openTestVectorIndex(t *testing.T) *vector.Index {
	t.Helper()
	t.Setenv("KATA_TEST_FAST_SQLITE", "1")
	idx, err := vector.Open(t.Context(), filepath.Join(t.TempDir(), "vectors.db"))
	if err != nil {
		t.Fatalf("open vector index: %v", err)
	}
	t.Cleanup(func() { _ = idx.Close() })
	return idx
}

// fakeEmbedder implements the embedder interface the reconciler depends on.
// When err is set, EncodeFunc fails every call, or — with failAfter > 0 —
// only calls after the first failAfter, which succeed normally.
type fakeEmbedder struct {
	model     string
	dims      int
	err       error
	failAfter int
	batchSize int
	blockAt   int
	blocked   chan struct{}
	release   chan struct{}
	onCall    func(int)
	calls     int
	n         int
}

func (f *fakeEmbedder) Generation() kitvec.Generation {
	return kitvec.Generation{Model: f.model, Dimensions: f.dims, Params: map[string]string{"recipe": "2"}}
}
func (f *fakeEmbedder) BatchSize() int {
	if f.batchSize > 0 {
		return f.batchSize
	}
	return 64
}
func (f *fakeEmbedder) EncodeFunc() kitvec.EncodeFunc {
	return func(_ context.Context, texts []string) ([][]float32, error) {
		f.calls++
		if f.onCall != nil {
			f.onCall(f.calls)
		}
		if f.calls == f.blockAt {
			close(f.blocked)
			<-f.release
		}
		if f.err != nil && f.calls > f.failAfter {
			return nil, f.err
		}
		f.n += len(texts)
		out := make([][]float32, len(texts))
		for i := range texts {
			v := make([]float32, f.dims)
			v[0] = 1
			out[i] = v
		}
		return out, nil
	}
}

func TestReconcileOnceEmbedsAndActivates(t *testing.T) {
	ctx := t.Context()
	store := newReconcilerTestStore(t)
	proj, _ := store.CreateProject(ctx, "spoke-project")
	for range 3 {
		if _, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: proj.ID, Title: "t", Body: "b", Author: "x"}); err != nil {
			t.Fatal(err)
		}
	}
	idx := openTestVectorIndex(t)
	emb := &fakeEmbedder{model: "m1", dims: 4}
	r := NewReconciler(store, idx, emb, ReconcilerConfig{BatchSize: 64})

	if err := r.reconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if emb.n != 3 {
		t.Fatalf("encoded %d chunks, want 3 (one per short issue)", emb.n)
	}
	key, ok, err := idx.ActiveGeneration(ctx)
	if err != nil || !ok || key != emb.Generation().Fingerprint() {
		t.Fatalf("generation not activated after drain: %q %v %v", key, ok, err)
	}
	if h := r.Health(); h.Backlog != 0 || h.LastSuccessAt == nil {
		t.Fatalf("health = %+v", h)
	}
}

type bindingTransitionStore struct {
	*sqlitestore.Store
	binding db.FederationBinding
}

func (s *bindingTransitionStore) ListIssueContent(ctx context.Context, afterID int64, limit int) ([]db.IssueContent, error) {
	page, err := s.Store.ListIssueContent(ctx, afterID, limit)
	if err != nil || len(page) == 0 {
		return page, err
	}
	_, err = s.UpsertFederationBinding(ctx, s.binding)
	return page, err
}

func TestDirectSpokeBindingDuringFillDoesNotEmbedShared(t *testing.T) {
	ctx := t.Context()
	store := newReconcilerTestStore(t)
	project, err := store.CreateProject(ctx, "spoke-project")
	require.NoError(t, err)
	_, _, err = store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "shared search target", Author: "member"})
	require.NoError(t, err)
	emb := newReconcilerArtifactEmbedder(t, "example-model")
	transition := &bindingTransitionStore{Store: store, binding: db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example", HubProjectID: 1, HubProjectUID: project.UID, Actor: "member", Enabled: true, PushEnabled: true}}
	r := NewReconciler(transition, openTestVectorIndex(t), emb, ReconcilerConfig{FederationProducerAllowed: func(context.Context, string, embedding.ArtifactIdentity, activity.Admission, bool) (bool, error) {
		return true, nil
	}})
	require.NoError(t, r.reconcileOnce(ctx))
	require.Empty(t, emb.inputs(), "direct spokes leave generation to their hub")
	require.EqualValues(t, 1, r.Health().Backlog, "the mirrored issue remains pending")
}

// TestReconcileOnceColdStartActivatesBeforeFill pins the cold-start contract:
// with no previously active generation (fresh sidecar or first upgrade), the
// new generation is activated immediately after EnsureBuilding — before the
// fill — so search serves partial results during the initial backfill instead
// of the vector leg being unavailable until the whole corpus is embedded. The
// failing embedder interrupts reconcileOnce mid-fill, proving activation did
// not wait for the fill to complete.
func TestReconcileOnceColdStartActivatesBeforeFill(t *testing.T) {
	ctx := t.Context()
	store := newReconcilerTestStore(t)
	proj, _ := store.CreateProject(ctx, "spoke-project")
	if _, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: proj.ID, Title: "t", Body: "b", Author: "x"}); err != nil {
		t.Fatal(err)
	}
	idx := openTestVectorIndex(t)
	emb := &fakeEmbedder{model: "m1", dims: 4, err: errors.New("connection refused")}
	r := NewReconciler(store, idx, emb, ReconcilerConfig{BatchSize: 64})

	if err := r.reconcileOnce(ctx); err == nil {
		t.Fatal("expected the failing fill to surface an error")
	}
	key, ok, err := idx.ActiveGeneration(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !ok || key != emb.Generation().Fingerprint() {
		t.Fatalf("cold start must activate the generation before the fill: key=%q ok=%v", key, ok)
	}
}

// TestReconcileOnceModelChangeKeepsOldActiveDuringBackfill pins the
// counterpart: when a generation IS already active (model change), the new
// one is built in the background and only cut over once its fill completes —
// an interrupted fill leaves the old generation serving.
func TestReconcileOnceModelChangeKeepsOldActiveDuringBackfill(t *testing.T) {
	ctx := t.Context()
	store := newReconcilerTestStore(t)
	proj, _ := store.CreateProject(ctx, "spoke-project")
	if _, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: proj.ID, Title: "t", Body: "b", Author: "x"}); err != nil {
		t.Fatal(err)
	}
	idx := openTestVectorIndex(t)
	emb1 := &fakeEmbedder{model: "m1", dims: 4}
	r1 := NewReconciler(store, idx, emb1, ReconcilerConfig{BatchSize: 64})
	if err := r1.reconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}

	emb2 := &fakeEmbedder{model: "m2", dims: 4, err: errors.New("connection refused")}
	r2 := NewReconciler(store, idx, emb2, ReconcilerConfig{BatchSize: 64})
	if err := r2.reconcileOnce(ctx); err == nil {
		t.Fatal("expected the failing fill to surface an error")
	}
	key, ok, err := idx.ActiveGeneration(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !ok || key != emb1.Generation().Fingerprint() {
		t.Fatalf("old generation must stay active while the new fill is incomplete: key=%q ok=%v", key, ok)
	}
}

func TestReconcileOnceModelChangeCutsOver(t *testing.T) {
	ctx := t.Context()
	store := newReconcilerTestStore(t)
	proj, _ := store.CreateProject(ctx, "spoke-project")
	if _, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: proj.ID, Title: "t", Body: "b", Author: "x"}); err != nil {
		t.Fatal(err)
	}
	idx := openTestVectorIndex(t)
	r1 := NewReconciler(store, idx, &fakeEmbedder{model: "m1", dims: 4}, ReconcilerConfig{BatchSize: 64})
	if err := r1.reconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	emb2 := &fakeEmbedder{model: "m2", dims: 4}
	r2 := NewReconciler(store, idx, emb2, ReconcilerConfig{BatchSize: 64})
	if err := r2.reconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	key, ok, _ := idx.ActiveGeneration(ctx)
	if !ok || key != emb2.Generation().Fingerprint() {
		t.Fatalf("active = %q, want new model's generation", key)
	}
}

func TestReconcileRecipeChangeCutsOverWhileSharedIssuesAndCommentsAreDeferred(t *testing.T) {
	ctx := t.Context()
	store := newReconcilerTestStore(t)
	privateProject, err := store.CreateProject(ctx, "spoke-project")
	require.NoError(t, err)
	sharedProject, err := store.CreateProject(ctx, "hub-project")
	require.NoError(t, err)
	_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID: sharedProject.ID, Role: db.FederationRoleHub,
		HubProjectID: sharedProject.ID, HubProjectUID: sharedProject.UID, Enabled: true,
	})
	require.NoError(t, err)
	private, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: privateProject.ID, Title: "private search target", Author: "member",
	})
	require.NoError(t, err)
	shared, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: sharedProject.ID, Title: "shared search target", Author: "member",
	})
	require.NoError(t, err)

	_, _, err = store.CreateComment(ctx, db.CreateCommentParams{IssueID: shared.ID, Author: "member", Body: "shared decision"})
	require.NoError(t, err)

	oldEmbedder := newReconcilerArtifactEmbedder(t, "example-model-v1")
	oldRecipe, err := oldEmbedder.ArtifactIdentity("", "", "")
	require.NoError(t, err)
	oldProducer := db.ProjectEmbeddingProducer{ProducerInstanceUID: store.InstanceUID(), Recipe: oldRecipe}
	oldRaw, err := json.Marshal(oldProducer)
	require.NoError(t, err)
	_, err = store.PatchProjectMetadata(ctx, db.PatchProjectMetadataIn{
		ProjectID: sharedProject.ID, Actor: "owner",
		Patch: map[string]jsontext.Value{db.ProjectEmbeddingMetadataKey: oldRaw},
	})
	require.NoError(t, err)

	idx := openTestVectorIndex(t)
	idx.SetCommentEmbeddings(true)
	oldReconciler := NewReconciler(store, idx, oldEmbedder, ReconcilerConfig{BatchSize: 64})
	require.NoError(t, oldReconciler.reconcileOnce(ctx))
	oldKey := oldEmbedder.Generation().Fingerprint()
	activeKey, active, err := idx.ActiveGeneration(ctx)
	require.NoError(t, err)
	require.True(t, active)
	require.Equal(t, oldKey, activeKey)

	newEmbedder := newReconcilerArtifactEmbedder(t, "example-model-v2")
	newReconciler := NewReconciler(store, idx, newEmbedder, ReconcilerConfig{BatchSize: 64})
	require.NoError(t, newReconciler.reconcileOnce(ctx))
	newKey := newEmbedder.Generation().Fingerprint()
	activeKey, active, err = idx.ActiveGeneration(ctx)
	require.NoError(t, err)
	require.True(t, active)
	require.Equal(t, newKey, activeKey, "eligible private search must use the new recipe even while shared content is deferred")
	embedded, skipped, backlog, err := idx.Coverage(ctx, newKey)
	require.NoError(t, err)
	require.EqualValues(t, 1, embedded)
	require.Zero(t, skipped)
	require.EqualValues(t, 1, backlog, "deferred shared content remains pending")
	require.EqualValues(t, 1, newReconciler.Health().Backlog)
	privateInput := embedding.EmbedText(private.Title, private.Body)
	require.Equal(t, [][]string{{privateInput}}, newEmbedder.inputs(), "only the private issue is eligible")

	// An unchanged project policy remains deferred on the next pass rather than
	// being stamped skipped or dispatched under the new recipe.
	require.NoError(t, newReconciler.reconcileOnce(ctx))
	require.Len(t, newEmbedder.inputs(), 1)
	_, _, backlog, err = idx.Coverage(ctx, newKey)
	require.NoError(t, err)
	require.EqualValues(t, 1, backlog)

	newRecipe, err := newEmbedder.ArtifactIdentity("", "", "")
	require.NoError(t, err)
	newProducer := db.ProjectEmbeddingProducer{ProducerInstanceUID: store.InstanceUID(), Recipe: newRecipe}
	newRaw, err := json.Marshal(newProducer)
	require.NoError(t, err)
	_, err = store.PatchProjectMetadata(ctx, db.PatchProjectMetadataIn{
		ProjectID: sharedProject.ID, Actor: "owner",
		Patch: map[string]jsontext.Value{db.ProjectEmbeddingMetadataKey: newRaw},
	})
	require.NoError(t, err)
	require.NoError(t, newReconciler.reconcileOnce(ctx))
	_, _, backlog, err = idx.Coverage(ctx, newKey)
	require.NoError(t, err)
	require.Zero(t, backlog, "shared content resumes after the root adopts the new recipe")
	require.ElementsMatch(t, [][]string{
		{privateInput},
		{embedding.EmbedText(shared.Title, shared.Body)},
		{"shared decision"},
	}, newEmbedder.inputs())
}

type reconcilerArtifactEmbedder struct {
	client *embedding.Client
	mu     sync.Mutex
	calls  [][]string
}

func newReconcilerArtifactEmbedder(t *testing.T, model string) *reconcilerArtifactEmbedder {
	t.Helper()
	client, err := embedding.New(embedding.Config{BaseURL: "https://embedder.example", Model: model, Dims: 2})
	require.NoError(t, err)
	return &reconcilerArtifactEmbedder{client: client}
}

func (e *reconcilerArtifactEmbedder) Generation() kitvec.Generation { return e.client.Generation() }

func (e *reconcilerArtifactEmbedder) ArtifactIdentity(projectUID, issueUID, producerUID string) (embedding.ArtifactIdentity, error) {
	return e.client.ArtifactIdentity(projectUID, issueUID, producerUID)
}

func (e *reconcilerArtifactEmbedder) EncodeFunc() kitvec.EncodeFunc {
	return func(_ context.Context, texts []string) ([][]float32, error) {
		e.mu.Lock()
		defer e.mu.Unlock()
		e.calls = append(e.calls, append([]string(nil), texts...))
		vectors := make([][]float32, len(texts))
		for i := range vectors {
			vectors[i] = []float32{1, 0}
		}
		return vectors, nil
	}
}

func (e *reconcilerArtifactEmbedder) inputs() [][]string {
	e.mu.Lock()
	defer e.mu.Unlock()
	inputs := make([][]string, len(e.calls))
	for i := range e.calls {
		inputs[i] = append([]string(nil), e.calls[i]...)
	}
	return inputs
}

func TestReconcileErrorReportsPendingBacklog(t *testing.T) {
	ctx := t.Context()
	store := newReconcilerTestStore(t)
	proj, _ := store.CreateProject(ctx, "spoke-project")
	for range 2 {
		if _, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: proj.ID, Title: "t", Body: "b", Author: "x"}); err != nil {
			t.Fatal(err)
		}
	}
	idx := openTestVectorIndex(t)
	emb := &fakeEmbedder{model: "m1", dims: 2, err: &embedclient.APIError{StatusCode: 500}}
	r := NewReconciler(store, idx, emb, ReconcilerConfig{BatchSize: 64})

	if err := r.reconcileOnce(ctx); err == nil {
		t.Fatal("expected fill error")
	}
	if h := r.Health(); h.Backlog != 2 {
		t.Fatalf("backlog after failed fill = %d, want 2 (documents still pending)", h.Backlog)
	}
}

func TestReconcileReportsProgressDuringFill(t *testing.T) {
	ctx := t.Context()
	store := newReconcilerTestStore(t)
	proj, _ := store.CreateProject(ctx, "spoke-project")
	for range 2 {
		if _, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: proj.ID, Title: "t", Body: "b", Author: "x"}); err != nil {
			t.Fatal(err)
		}
	}
	idx := openTestVectorIndex(t)
	release := make(chan struct{})
	defer func() {
		if release != nil {
			close(release)
		}
	}()
	emb := &fakeEmbedder{
		model:   "m1",
		dims:    2,
		blockAt: 2,
		blocked: make(chan struct{}),
		release: release,
	}
	r := NewReconciler(store, idx, emb, ReconcilerConfig{BatchSize: 1})

	done := make(chan error, 1)
	go func() { done <- r.reconcileOnce(ctx) }()
	<-emb.blocked

	if h := r.Health(); h.Backlog != 1 || h.Embedded != 1 {
		t.Fatalf("health while second document is encoding = %+v, want backlog 1 and embedded 1", h)
	}
	close(release)
	release = nil
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestReconcileReportsSmoothedRateAndETA(t *testing.T) {
	ctx := t.Context()
	store := newReconcilerTestStore(t)
	proj, _ := store.CreateProject(ctx, "spoke-project")
	for range 3 {
		if _, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: proj.ID, Title: "t", Body: "b", Author: "x"}); err != nil {
			t.Fatal(err)
		}
	}
	idx := openTestVectorIndex(t)
	now := time.Date(2026, 7, 11, 12, 0, 0, 0, time.UTC)
	release := make(chan struct{})
	defer func() {
		if release != nil {
			close(release)
		}
	}()
	emb := &fakeEmbedder{
		model:   "m1",
		dims:    2,
		blockAt: 3,
		blocked: make(chan struct{}),
		release: release,
		onCall: func(call int) {
			if call == 1 {
				now = now.Add(2 * time.Second)
			} else {
				now = now.Add(time.Second)
			}
		},
	}
	r := NewReconciler(store, idx, emb, ReconcilerConfig{
		BatchSize: 1,
		Now:       func() time.Time { return now },
	})

	done := make(chan error, 1)
	go func() { done <- r.reconcileOnce(ctx) }()
	<-emb.blocked

	h := r.Health()
	if h.Embedded != 2 || h.Backlog != 1 {
		t.Fatalf("health counts while third document is encoding = %+v", h)
	}
	if h.RatePerSecond == nil || h.ETASeconds == nil {
		t.Fatalf("health must report rate and ETA after two progress samples: %+v", h)
	}
	if diff := *h.RatePerSecond - 0.65; diff < -0.001 || diff > 0.001 {
		t.Fatalf("smoothed rate = %f, want 0.65 docs/s", *h.RatePerSecond)
	}
	if *h.ETASeconds != 2 {
		t.Fatalf("ETA = %d seconds, want 2", *h.ETASeconds)
	}
	if h.StartedAt == nil || h.LastProgressAt == nil {
		t.Fatalf("health must expose progress timestamps: %+v", h)
	}

	close(release)
	release = nil
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestEmbeddingProgressEstimatorResetsAcrossDiscontinuities(t *testing.T) {
	tests := []struct {
		name       string
		generation string
		embedded   int64
		backlog    int64
	}{
		{name: "generation change", generation: "m2", embedded: 2, backlog: 1},
		{name: "total change", generation: "m1", embedded: 2, backlog: 2},
		{name: "progress moved backward", generation: "m1", embedded: 1, backlog: 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			now := time.Date(2026, 7, 11, 12, 0, 0, 0, time.UTC)
			r := NewReconciler(nil, nil, nil, ReconcilerConfig{Now: func() time.Time { return now }})
			r.setCoverage("m1", 0, 0, 3)
			now = now.Add(time.Second)
			r.markDocumentFilled(true)
			now = now.Add(time.Second)
			r.markDocumentFilled(true)
			if h := r.Health(); h.RatePerSecond == nil || h.ETASeconds == nil {
				t.Fatalf("expected established estimate before reset: %+v", h)
			}

			r.setCoverage(tt.generation, tt.embedded, 0, tt.backlog)
			h := r.Health()
			if h.RatePerSecond != nil || h.ETASeconds != nil || h.LastProgressAt != nil {
				t.Fatalf("progress estimate survived discontinuity: %+v", h)
			}
			if h.StartedAt == nil {
				t.Fatalf("reset backfill must enter estimating state: %+v", h)
			}
		})
	}
}

// TestReconcileFillErrorRefreshesPartialBacklog pins the on-error backlog
// refresh: when the fill stamps some documents before failing, health must
// report only what is still pending, not the pre-fill count.
func TestReconcileFillErrorRefreshesPartialBacklog(t *testing.T) {
	ctx := t.Context()
	store := newReconcilerTestStore(t)
	proj, _ := store.CreateProject(ctx, "spoke-project")
	for range 2 {
		if _, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: proj.ID, Title: "t", Body: "b", Author: "x"}); err != nil {
			t.Fatal(err)
		}
	}
	idx := openTestVectorIndex(t)
	// First encode call (first document) succeeds and stamps; the second
	// fails, aborting the fill with one document embedded and one pending.
	emb := &fakeEmbedder{
		model: "m1", dims: 2, batchSize: 1, failAfter: 1,
		err: &embedclient.APIError{StatusCode: 500},
	}
	r := NewReconciler(store, idx, emb, ReconcilerConfig{
		BatchSize:    64,
		BatchOptions: []kitvec.BatchOption{kitvec.WithBatchSize(1)},
	})

	if err := r.reconcileOnce(ctx); err == nil {
		t.Fatal("expected fill error")
	}
	if emb.n != 1 {
		t.Fatalf("embedded %d documents before the failure, want 1", emb.n)
	}
	if h := r.Health(); h.Backlog != 1 {
		t.Fatalf("backlog after partial fill = %d, want 1 (only the unembedded document)", h.Backlog)
	}
}

func TestReconcileDefinitiveErrorPinsHealth(t *testing.T) {
	ctx := t.Context()
	store := newReconcilerTestStore(t)
	proj, _ := store.CreateProject(ctx, "spoke-project")
	_, _, _ = store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: proj.ID, Title: "t", Body: "b", Author: "x"})
	idx := openTestVectorIndex(t)
	emb := &fakeEmbedder{model: "m1", dims: 2, err: &embedclient.APIError{StatusCode: 401}}
	r := NewReconciler(store, idx, emb, ReconcilerConfig{BatchSize: 64})

	err := r.reconcileOnce(ctx)
	if err == nil {
		t.Fatal("expected error")
	}
	if _, ok := errors.AsType[*embedclient.APIError](err); !ok {
		t.Fatalf("want APIError, got %v", err)
	}
	if h := r.Health(); h.LastError == "" {
		t.Fatal("health LastError not set")
	}
}

func TestNextBackoffClassifiesErrors(t *testing.T) {
	r := NewReconciler(newReconcilerTestStore(t), openTestVectorIndex(t), &fakeEmbedder{model: "m1", dims: 2},
		ReconcilerConfig{MinBackoff: time.Second, MaxBackoff: 5 * time.Minute})

	// Definitive 4xx pins straight to the max, regardless of current backoff.
	if got := r.nextBackoff(time.Second, &embedclient.APIError{StatusCode: 401}); got != 5*time.Minute {
		t.Fatalf("definitive: got %v, want max 5m", got)
	}
	// 429 with Retry-After honors the server's delay.
	got := r.nextBackoff(time.Second, &embedclient.APIError{StatusCode: 429, RetryAfter: 7 * time.Second})
	if got != 7*time.Second {
		t.Fatalf("429 retry-after: got %v, want 7s", got)
	}
	// 429 without Retry-After falls back to exponential doubling.
	if got := r.nextBackoff(2*time.Second, &embedclient.APIError{StatusCode: 429}); got != 4*time.Second {
		t.Fatalf("429 no retry-after: got %v, want 4s", got)
	}
	// Transient (non-APIError) errors double, capped at MaxBackoff.
	if got := r.nextBackoff(2*time.Second, errors.New("connection refused")); got != 4*time.Second {
		t.Fatalf("transient: got %v, want 4s", got)
	}
	if got := r.nextBackoff(4*time.Minute, errors.New("connection refused")); got != 5*time.Minute {
		t.Fatalf("transient cap: got %v, want max 5m", got)
	}
}

func TestLeaseRetryBackoffResetsAfterLeadership(t *testing.T) {
	reconciler := &Reconciler{cfg: ReconcilerConfig{
		MinBackoff: 50 * time.Millisecond,
		MaxBackoff: 2 * time.Second,
	}}
	retry := newLeaseRetryBackoff(reconciler)
	transient := errors.New("lease unavailable")

	require.Equal(t, 50*time.Millisecond, retry.afterAttempt(false, transient))
	require.Equal(t, 100*time.Millisecond, retry.afterAttempt(false, transient))
	require.Equal(t, 200*time.Millisecond, retry.afterAttempt(false, transient))

	// A healthy leadership period must discard the accumulated delay. The
	// following loss waits only the configured minimum, not 400ms.
	require.Equal(t, 50*time.Millisecond, retry.afterAttempt(true, transient))
	require.Equal(t, 100*time.Millisecond, retry.afterAttempt(false, transient))
}

// flakyEmbedder fails its first failUntil EncodeFunc calls with err, then
// succeeds. It records the total number of successfully encoded texts. All
// access is guarded so Run's goroutine and the test goroutine can read/write
// safely.
type flakyEmbedder struct {
	model     string
	dims      int
	err       error
	failUntil int

	mu       sync.Mutex
	calls    int
	embedded int
}

func (f *flakyEmbedder) Generation() kitvec.Generation {
	return kitvec.Generation{Model: f.model, Dimensions: f.dims, Params: map[string]string{"recipe": "2"}}
}
func (f *flakyEmbedder) BatchSize() int { return 64 }
func (f *flakyEmbedder) EncodeFunc() kitvec.EncodeFunc {
	return func(_ context.Context, texts []string) ([][]float32, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.calls++
		if f.calls <= f.failUntil {
			return nil, f.err
		}
		f.embedded += len(texts)
		out := make([][]float32, len(texts))
		for i := range texts {
			v := make([]float32, f.dims)
			v[0] = 1
			out[i] = v
		}
		return out, nil
	}
}

func (f *flakyEmbedder) embeddedCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.embedded
}

func (f *flakyEmbedder) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func TestRunEventWakeRespectsRejectionBackoff(t *testing.T) {
	for _, status := range []int{400, 401, 422} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				store := newReconcilerTestStore(t)
				proj, err := store.CreateProject(ctx, "spoke-project")
				require.NoError(t, err)
				_, _, err = store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: proj.ID, Title: "pending", Author: "agent"})
				require.NoError(t, err)
				emb := &flakyEmbedder{model: "m1", dims: 2, failUntil: 100, err: &embedclient.APIError{StatusCode: status}}
				r := NewReconciler(store, openTestVectorIndex(t), emb, ReconcilerConfig{MaxBackoff: 5 * time.Minute})
				done := make(chan error, 1)
				go func() { done <- r.Run(ctx) }()
				defer func() {
					cancel()
					synctest.Wait()
					require.ErrorIs(t, <-done, context.Canceled)
				}()
				time.Sleep(time.Nanosecond)
				synctest.Wait()
				calls := emb.callCount()
				require.Positive(t, calls)
				require.Equal(t, int64(1), r.Health().Backlog)

				// Committed events must neither retry early nor restart the delay.
				for range 4 {
					time.Sleep(time.Minute)
					r.Wake()
					synctest.Wait()
					require.Equal(t, calls, emb.callCount(), "event wake bypassed rejection backoff")
				}
				time.Sleep(time.Minute)
				synctest.Wait()
				require.Greater(t, emb.callCount(), calls, "pending work was not retried when backoff expired")
			})
		})
	}
}

func TestRunDrainsAfterTransientFailureThenExitsOnCancel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		store := newReconcilerTestStore(t)
		proj, _ := store.CreateProject(ctx, "spoke-project")
		for range 3 {
			if _, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: proj.ID, Title: "t", Body: "b", Author: "x"}); err != nil {
				t.Fatal(err)
			}
		}
		// Fail the first EncodeFunc call (transient), then succeed. With tiny
		// backoffs the retry happens almost immediately, so the loop drains the
		// backlog quickly.
		idx := openTestVectorIndex(t)
		emb := &flakyEmbedder{model: "m1", dims: 2, failUntil: 1, err: errors.New("connection refused")}
		r := NewReconciler(store, idx, emb, ReconcilerConfig{
			BatchSize:  64,
			MinBackoff: time.Millisecond,
			MaxBackoff: 5 * time.Millisecond,
			SweepEvery: time.Millisecond,
		})

		done := make(chan error, 1)
		go func() { done <- r.Run(ctx) }()
		joined := false
		defer func() {
			if joined {
				return
			}
			cancel()
			synctest.Wait()
			err := <-done
			joined = true
			require.ErrorIs(t, err, context.Canceled)
		}()

		time.Sleep(time.Nanosecond)
		synctest.Wait()
		require.Equal(t, 1, emb.callCount())
		firstHealth := r.Health()
		assert.Contains(t, firstHealth.LastError, "connection refused")
		assert.Nil(t, firstHealth.LastSuccessAt)
		assert.Equal(t, int64(3), firstHealth.Backlog)

		time.Sleep(2 * time.Millisecond)
		synctest.Wait()
		assert.Equal(t, 3, emb.embeddedCount())
		health := r.Health()
		require.NotNil(t, health.LastSuccessAt)
		assert.Empty(t, health.LastError)
		assert.Equal(t, int64(0), health.Backlog)

		_, _, createErr := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: proj.ID, Title: "wake", Body: "b", Author: "x"})
		require.NoError(t, createErr)
		r.Wake()
		synctest.Wait()
		assert.Equal(t, 4, emb.embeddedCount())

		cancel()
		synctest.Wait()
		err := <-done
		joined = true
		require.ErrorIs(t, err, context.Canceled)
		assert.GreaterOrEqual(t, emb.callCount(), 2)
	})
}

func TestReconcileDefersProjectAfterArtifactSyncUnavailable(t *testing.T) {
	ctx := t.Context()
	store := newReconcilerTestStore(t)
	project, err := store.CreateProject(ctx, "shared-project")
	require.NoError(t, err)
	for range 2 {
		_, _, err = store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "shared task", Author: "member"})
		require.NoError(t, err)
	}
	_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example", HubProjectID: 1, HubProjectUID: project.UID, Actor: "member", Enabled: true, PushEnabled: true})
	require.NoError(t, err)
	upstream := "00000000000000000000000001"
	public, _, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	require.NoError(t, store.PinRootAuthority(ctx, db.RootKeyPin{ProjectUID: project.UID, AuthorityUID: upstream, KeyID: db.RootPublicKeyID(public), PublicKey: public}))
	_, err = store.SetRelayBindingConfig(ctx, project.ID, db.RelayBindingConfig{ProtocolVersion: db.RelayProtocolVersion, BindingUID: "00000000000000000000000002", UpstreamInstanceUID: upstream, AuthorityUID: upstream, HubPath: []string{upstream, store.InstanceUID()}, LocalActor: "member", ResetEpoch: 1})
	require.NoError(t, err)
	emb := newReconcilerArtifactEmbedder(t, "example-model")
	unavailable := true
	r := NewReconciler(store, openTestVectorIndex(t), emb, ReconcilerConfig{
		BatchSize: 1,
		FederationProducerAllowed: func(_ context.Context, uid string, _ embedding.ArtifactIdentity, _ activity.Admission, syncArtifacts bool) (bool, error) {
			require.Equal(t, project.UID, uid)
			if unavailable && syncArtifacts {
				return false, db.ErrEmbeddingProducerUnavailable
			}
			return true, nil
		},
	})
	require.NoError(t, r.reconcileOnce(ctx))
	require.Empty(t, emb.inputs())
	require.EqualValues(t, 2, r.Health().Backlog)
	unavailable = false
	require.NoError(t, r.reconcileOnce(ctx))
	require.Len(t, emb.inputs(), 2)
	require.Zero(t, r.Health().Backlog)
}

func TestReconcilerFailureCause(t *testing.T) {
	const diskFull = "Not enough disk space to prepare search. Free space, then try again."
	const quota = "The embedding provider's quota is exhausted. Check its billing and usage limits."
	var logs bytes.Buffer
	previousLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previousLogger) })
	for _, tc := range []struct {
		name        string
		err         error
		want        string
		logContains string
		logOmits    string
	}{
		{name: "unknown", err: errors.New("private task text"), want: "Kata couldn't finish preparing search for an unknown reason.", logContains: "private task text"},
		{name: "disk full", err: fmt.Errorf("write: %w", syscall.ENOSPC), want: diskFull},
		{name: "credentials", err: &embedding.CredentialError{Reason: "no embedding API key"}, want: "Embedding credentials need attention.", logOmits: "no embedding API key"},
		{name: "forbidden", err: &embedding.CredentialError{Reason: "env SECRET_KEY", Provider: &embedclient.APIError{StatusCode: 403}}, want: "The embedding provider denied access (403). Check provider permissions and model access."},
		{name: "unauthorized", err: &embedding.CredentialError{Reason: "path /secret/key", Provider: &embedclient.APIError{StatusCode: 401}}, want: "The embedding provider requires valid credentials (401). Check the configured credentials."},
		{name: "provider error", err: &embedclient.APIError{StatusCode: 500}, want: "The embedding provider returned HTTP 500."},
		{name: "connection refused", err: &embedclient.TransportError{Err: syscall.ECONNREFUSED}, want: "The embedding provider refused the connection."},
		{name: "postgres disk full", err: fmt.Errorf("postgres: %w", &pgconn.PgError{Code: "53100", Message: "private"}), want: diskFull},
		{name: "sanitized postgres disk full", err: fmt.Errorf("postgres: %w", &pgstore.SQLError{Code: "53100"}), want: diskFull},
		{name: "provider quota", err: &embedclient.APIError{StatusCode: 429, Reason: embedclient.ReasonQuotaExhausted, Message: "private"}, want: quota},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs.Reset()
			r := &Reconciler{}
			r.markError(tc.err)
			require.Equal(t, tc.want, r.Health().FailureCause)
			if tc.logContains != "" {
				require.Contains(t, logs.String(), tc.logContains)
			}
			if tc.logOmits != "" {
				require.NotContains(t, logs.String(), tc.logOmits)
			}
		})
	}
	r := &Reconciler{}
	r.markError(errors.New("failed"))
	require.Equal(t, "Kata couldn't finish preparing search for an unknown reason.", r.Health().FailureCause)
	r.markSuccess()
	require.Empty(t, r.Health().FailureCause)

	var sqliteDrivers []string
	for _, driver := range sql.Drivers() {
		if driver == "sqlite" || driver == "sqlite3" {
			sqliteDrivers = append(sqliteDrivers, driver)
		}
	}
	require.NotEmpty(t, sqliteDrivers, "the sqlite disk-full case needs a registered sqlite driver")
	for _, driver := range sqliteDrivers {
		t.Run(driver, func(t *testing.T) {
			db, err := sql.Open(driver, ":memory:")
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, db.Close()) })
			_, err = db.ExecContext(t.Context(), "PRAGMA max_page_count=1")
			require.NoError(t, err)
			_, err = db.ExecContext(t.Context(), "CREATE TABLE example (value TEXT)")
			require.Error(t, err)
			require.Equal(t, diskFull, failureCause(fmt.Errorf("storage: %w", err)))
		})
	}
}

func TestCommentBackfillBeyondOnePageAndPurgeOnFailedModelChange(t *testing.T) {
	ctx := t.Context()
	store, idx := newReconcilerTestStore(t), openTestVectorIndex(t)
	project, err := store.CreateProject(ctx, "example")
	require.NoError(t, err)
	create := func(title string) db.Issue {
		issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: title, Author: "tester"})
		require.NoError(t, err)
		return issue
	}
	issue := create("first")
	const comments = 501
	for i := range comments {
		_, _, err = store.CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Body: fmt.Sprintf("decision %d", i), Author: "tester"})
		require.NoError(t, err)
	}
	emb := &fakeEmbedder{model: "test", dims: 2}
	idx.SetCommentEmbeddings(true)
	r := NewReconciler(store, idx, emb, ReconcilerConfig{BatchSize: 64})
	require.NoError(t, r.reconcileOnce(ctx))
	require.Equal(t, 1+comments, emb.n, "one issue and every comment in one cycle")
	require.Empty(t, r.wake)
	require.NotNil(t, r.Health().LastSuccessAt)
	require.EqualValues(t, 1, r.Health().Embedded)
	create("second")
	require.NoError(t, r.reconcileOnce(ctx))
	require.Equal(t, 2+comments, emb.n, "the next cycle should encode only the new issue")
	require.Empty(t, r.wake)

	// With consent withdrawn, even a failing replacement model must purge
	// the old comments before it tries to embed the first issue.
	idx.SetCommentEmbeddings(false)
	replacement := &fakeEmbedder{model: "replacement", dims: 2, err: errors.New("provider failed")}
	next := NewReconciler(store, idx, replacement, ReconcilerConfig{BatchSize: 64})
	require.ErrorIs(t, next.reconcileOnce(ctx), replacement.err)
	key, active, err := idx.ActiveGeneration(ctx)
	require.NoError(t, err)
	require.True(t, active)
	require.Equal(t, emb.Generation().Fingerprint(), key)
	idx.SetCommentEmbeddings(true)
	window, err := idx.QueryCommentsWithProbe(ctx, key, kitvec.Vector{1, 0}, 10)
	require.NoError(t, err)
	require.Empty(t, window.Hits, "the failed issue fill must not delay the purge")
	before := emb.n
	require.NoError(t, r.reconcileOnce(ctx))
	require.Equal(t, comments, emb.n-before, "restoring consent should re-encode only the purged comments")
}

func TestCommentOptOutPurgesBeforeIssueAdmission(t *testing.T) {
	ctx := t.Context()
	f := newUISemanticFixture(t)
	_, _, err := f.store.CreateComment(ctx, db.CreateCommentParams{IssueID: f.ratelim.ID, Body: "decision", Author: "tester"})
	require.NoError(t, err)
	f.idx.SetCommentEmbeddings(true)
	f.fill(t)
	key := f.emb.Generation().Fingerprint()
	query := kitvec.Vector{1, 0, 0, 0}
	window, err := f.idx.QueryCommentsWithProbe(ctx, key, query, 1)
	require.NoError(t, err)
	require.Len(t, window.Hits, 1)

	f.idx.SetCommentEmbeddings(false)
	failure := errors.New("issue admission failed")
	r := NewReconciler(f.store, f.idx, f.emb, ReconcilerConfig{
		EmbeddingProjectAllowed: func(context.Context, string) (bool, error) { return false, failure },
	})
	require.ErrorIs(t, r.reconcileOnce(ctx), failure)
	f.idx.SetCommentEmbeddings(true)
	window, err = f.idx.QueryCommentsWithProbe(ctx, key, query, 1)
	require.NoError(t, err)
	require.Empty(t, window.Hits)
}

func TestVertexCommentDispatchBatches(t *testing.T) {
	ctx := t.Context()
	store, idx := newReconcilerTestStore(t), openTestVectorIndex(t)
	cfg := config.EmbeddingsConfig{API: "vertex", BaseURL: "http://127.0.0.1:1234/publishers/google/models", Model: "text-embedding-005", Dims: 2, BatchSize: 251}
	client, err := embedding.New(embedding.ClientConfig(cfg))
	require.NoError(t, err)
	emb := &reconcilerArtifactEmbedder{client: client}
	r := NewReconciler(store, idx, emb, ReconcilerConfig{BatchSize: cfg.BatchSize, BatchOptions: embedding.BatchOptions(cfg, client.BatchSize())})
	project, err := store.CreateProject(ctx, "example")
	require.NoError(t, err)
	for i := range cfg.BatchSize {
		issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: fmt.Sprintf("question %d", i), Author: "tester"})
		require.NoError(t, err)
		_, _, err = store.CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Body: fmt.Sprintf("answer %d", i), Author: "tester"})
		require.NoError(t, err)
	}
	require.NoError(t, r.reconcileOnce(ctx))
	calls := emb.inputs()
	require.Len(t, calls, 1)
	require.Len(t, calls[0], cfg.BatchSize, "preserve the original issue encoder batch")
	idx.SetCommentEmbeddings(true)
	require.NoError(t, r.reconcileOnce(ctx))
	calls = emb.inputs()
	require.Len(t, calls, 3)
	require.Len(t, calls[1], 250)
	require.Len(t, calls[2], 1)
}

func TestCommentConsentKeepsIssueArtifacts(t *testing.T) {
	ctx := t.Context()
	store, idx := newReconcilerTestStore(t), openTestVectorIndex(t)
	project, err := store.CreateProject(ctx, "example")
	require.NoError(t, err)
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "question", Author: "tester"})
	require.NoError(t, err)
	_, _, err = store.CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Author: "tester", Body: "decision"})
	require.NoError(t, err)
	emb := newReconcilerArtifactEmbedder(t, "example")
	r := NewReconciler(store, idx, emb, ReconcilerConfig{BatchSize: 64})
	require.NoError(t, r.reconcileOnce(ctx))
	initial, err := store.EmbeddingArtifactManifests(ctx, project.UID, 10)
	require.NoError(t, err)
	require.Len(t, initial, 1)
	for _, enabled := range []bool{true, false, true} {
		idx.SetCommentEmbeddings(enabled)
		require.NoError(t, r.reconcileOnce(ctx))
		key, ok, err := idx.ActiveGeneration(ctx)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, emb.Generation().Fingerprint(), key)
		got, err := store.EmbeddingArtifactManifests(ctx, project.UID, 10)
		require.NoError(t, err)
		require.Equal(t, initial, got)
	}
	require.Equal(t, [][]string{{embedding.EmbedText(issue.Title, issue.Body)}, {"decision"}, {"decision"}}, emb.inputs())
}

func TestCommentRollbackBeforeIssueCutover(t *testing.T) {
	ctx := t.Context()
	store, idx := newReconcilerTestStore(t), openTestVectorIndex(t)
	project, err := store.CreateProject(ctx, "example")
	require.NoError(t, err)
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "question", Author: "tester"})
	require.NoError(t, err)
	_, _, err = store.CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Body: "decision", Author: "tester"})
	require.NoError(t, err)
	original := &fakeEmbedder{model: "first", dims: 2}
	idx.SetCommentEmbeddings(true)
	fillGeneration(ctx, t, store, idx, original)

	// Edit after the mirror reads its page. The portable fill rechecks the
	// live issue and defers stale text, leaving eligible work before cutover.
	replacement := newReconcilerArtifactEmbedder(t, "replacement")
	var edited bool
	r := NewReconciler(store, idx, replacement, ReconcilerConfig{
		BatchSize: 64,
		EmbeddingProjectAllowed: func(ctx context.Context, _ string) (bool, error) {
			if edited {
				return true, nil
			}
			edited = true
			_, _, _, err := store.EditIssue(ctx, db.EditIssueParams{IssueID: issue.ID, Title: new("edited"), Actor: "tester"})
			return true, err
		},
	})
	require.NoError(t, r.reconcileOnce(ctx))
	require.EqualValues(t, 1, r.Health().Backlog)
	require.Empty(t, replacement.inputs())
	key, active, err := idx.ActiveGeneration(ctx)
	require.NoError(t, err)
	require.True(t, active)
	require.Equal(t, original.Generation().Fingerprint(), key)
	before, err := idx.QueryCommentsWithProbe(ctx, key, kitvec.Vector{1, 0}, 1)
	require.NoError(t, err)
	require.Len(t, before.Hits, 1)
	fillGeneration(ctx, t, store, idx, original)
	after, err := idx.QueryCommentsWithProbe(ctx, key, kitvec.Vector{1, 0}, 1)
	require.NoError(t, err)
	require.Len(t, after.Hits, 1)
	require.Equal(t, issue.UID, after.Hits[0].Doc)
	require.Equal(t, 3, original.n, "only the edited issue needs encoding")
}

type failingCommentFeed struct {
	db.Storage
	err error
}

func (s failingCommentFeed) ListCommentContent(context.Context, *int64, int) ([]db.CommentContent, error) {
	return nil, s.err
}

func TestCommentMirrorFailureStillFillsIssues(t *testing.T) {
	ctx := t.Context()
	store, idx := newReconcilerTestStore(t), openTestVectorIndex(t)
	project, err := store.CreateProject(ctx, "example")
	require.NoError(t, err)
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "question", Author: "tester"})
	require.NoError(t, err)
	_, _, err = store.CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Body: "pending comment", Author: "tester"})
	require.NoError(t, err)
	idx.SetCommentEmbeddings(true)
	n, err := idx.RefreshCommentMirror(ctx, store, nil)
	require.NoError(t, err)
	require.Equal(t, 1, n)
	broken := failingCommentFeed{store, errors.New("comment feed failed")}
	emb := newReconcilerArtifactEmbedder(t, "example")
	r := NewReconciler(broken, idx, emb, ReconcilerConfig{BatchSize: 64})
	require.ErrorIs(t, r.reconcileOnce(ctx), broken.err)
	require.Contains(t, r.Health().LastError, broken.err.Error())
	require.Nil(t, r.Health().LastSuccessAt)
	require.Equal(t, [][]string{{embedding.EmbedText(issue.Title, issue.Body)}}, emb.inputs())
	require.EqualValues(t, 1, r.Health().Embedded)
	r.store = store
	require.NoError(t, r.reconcileOnce(ctx))
	require.Equal(t, [][]string{{embedding.EmbedText(issue.Title, issue.Body)}, {"pending comment"}}, emb.inputs())
	require.Empty(t, r.Health().LastError)
}

func TestVertexUnknownModelRechecksComments(t *testing.T) {
	ctx := t.Context()
	store, idx := newReconcilerTestStore(t), openTestVectorIndex(t)
	project, err := store.CreateProject(ctx, "example")
	require.NoError(t, err)
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "question", Author: "tester"})
	require.NoError(t, err)
	for _, body := range []string{"first decision", "second decision"} {
		_, _, err = store.CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Body: body, Author: "tester"})
		require.NoError(t, err)
	}

	var requests, inputs atomic.Int64
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if req.URL.Path == "/token" {
			_, _ = w.Write([]byte(`{"access_token":"example","token_type":"Bearer","expires_in":3600}`))
			return
		}
		assert.Equal(t, "/publishers/google/models/unknown:predict", req.URL.Path)
		var body struct {
			Instances []jsontext.Value `json:"instances"`
		}
		if err := json.UnmarshalRead(req.Body, &body); err != nil {
			t.Error(err)
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		inputs.Add(int64(len(body.Instances)))
		// The issue goes first. Hide its remaining comment while the first
		// comment request is in flight, without an HTTP error or retry.
		if requests.Add(1) == 2 {
			_, _, _, err := store.SoftDeleteIssue(req.Context(), issue.ID, "tester", "")
			assert.NoError(t, err)
		}
		for i := range body.Instances {
			body.Instances[i] = jsontext.Value(`{"embeddings":{"values":[3,4]}}`)
		}
		assert.NoError(t, json.MarshalWrite(w, map[string]any{"predictions": body.Instances}))
	}))
	t.Cleanup(endpoint.Close)

	// File-sourced credentials let the token exchange use loopback too.
	dir := t.TempDir()
	subject := filepath.Join(dir, "subject")
	require.NoError(t, os.WriteFile(subject, []byte("example"), 0o600))
	path := filepath.Join(dir, "credentials.json")
	credentials := fmt.Sprintf(`{
		"type":"external_account",
		"audience":"//iam.googleapis.com/projects/123/locations/global/workloadIdentityPools/example/providers/test",
		"subject_token_type":"urn:ietf:params:oauth:token-type:jwt",
		"token_url":%q,
		"credential_source":{"file":%q}
	}`, endpoint.URL+"/token", subject)
	require.NoError(t, os.WriteFile(path, []byte(credentials), 0o600))
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", path)
	t.Setenv("GOOGLE_AUTH_TRUST_BOUNDARY_ENABLED", "false")
	cfg := config.EmbeddingsConfig{API: "vertex", BaseURL: endpoint.URL + "/publishers/google/models", Model: "unknown", Dims: 2, BatchSize: 9, Comments: true}
	client, err := embedding.New(embedding.ClientConfig(cfg))
	require.NoError(t, err)
	r := NewConfiguredEmbeddingReconciler(store, idx, client, cfg, EventPublisher{}, nil, nil, nil, nil, nil)
	require.NoError(t, r.reconcileOnce(ctx))
	require.EqualValues(t, 2, requests.Load(), "one issue request and one comment request")
	require.EqualValues(t, 2, inputs.Load(), "the hidden comment must not reach the provider")
}
