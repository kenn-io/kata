package search

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"net"
	"net/http"
	"os"
	"sync"
	"syscall"
	"time"

	"go.kenn.io/kit/embedclient"
	kitvec "go.kenn.io/kit/vector"

	"go.kenn.io/kata/internal/activity"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/embedding"
	"go.kenn.io/kata/internal/vector"
)

// embedder is the subset of *embedding.Client the reconciler needs (an
// interface so tests can substitute a fake).
type embedder interface {
	EncodeFunc() kitvec.EncodeFunc
	Generation() kitvec.Generation
}

// ReconcilerConfig tunes the reconciler.
type ReconcilerConfig struct {
	Restore        func(context.Context) error
	BatchSize      int
	BatchOptions   []kitvec.BatchOption
	SweepEvery     time.Duration // periodic safety sweep; default 5m
	MinBackoff     time.Duration // default 1s
	MaxBackoff     time.Duration // default 5m
	Now            func() time.Time
	DrainAdmission activity.WaitableAdmission
	OnProjectEvent func(db.Event, activity.Admission)
	// The final argument requests artifact synchronization before authorization.
	// Later documents in the same fill need only fresh authority checks.
	FederationProducerAllowed func(context.Context, string, embedding.ArtifactIdentity, activity.Admission, bool) (bool, error)
	EmbeddingProjectAllowed   func(context.Context, string) (bool, error)
}

// Reconciler keeps the vector sidecar's active generation fresh: it mirrors
// live issue content, fills the desired embedding generation via kit, and
// cuts over to it once fully populated.
type Reconciler struct {
	store db.Storage
	idx   *vector.Index
	emb   embedder
	cfg   ReconcilerConfig
	wake  chan struct{}
	retry chan struct{}
	now   func() time.Time

	mu         sync.Mutex
	restoreErr error
	health     httpd.ReconcilerHealth
	progress   embeddingProgress
}

type embeddingProgress struct {
	generation    string
	total         int64
	lastProcessed int64
	lastAt        time.Time
	startedAt     time.Time
	rate          float64
	samples       int
}

const progressRateAlpha = 0.3

// NewConfiguredEmbeddingReconciler shares the embedding producer policy across hosts.
func NewConfiguredEmbeddingReconciler(store db.Storage, idx *vector.Index, emb *embedding.Client, cfg config.EmbeddingsConfig, publisher httpd.EventPublisher, admission activity.WaitableAdmission, credentials config.FederationCredentialStore, connected, authorized func(context.Context, db.Storage, config.FederationCredentialStore, string, embedding.ArtifactIdentity) (bool, error), allowed func(context.Context, string) (bool, error)) *Reconciler {
	idx.SetCommentEmbeddings(cfg.Comments)
	return NewReconciler(store, idx, emb, ReconcilerConfig{
		BatchSize: cfg.BatchSize, BatchOptions: embedding.BatchOptions(cfg, emb.BatchSize()), DrainAdmission: admission,
		OnProjectEvent: func(event db.Event, fork activity.Admission) { publisher.EventFrom(event.ProjectID, event, fork) },
		FederationProducerAllowed: func(ctx context.Context, projectUID string, recipe embedding.ArtifactIdentity, _ activity.Admission, syncArtifacts bool) (bool, error) {
			if syncArtifacts {
				return connected(ctx, store, credentials, projectUID, recipe)
			}
			return authorized(ctx, store, credentials, projectUID, recipe)
		},
		EmbeddingProjectAllowed: allowed,
		Restore:                 emb.Restore,
	})
}

// NewReconciler constructs a reconciler. It does no I/O.
func NewReconciler(store db.Storage, idx *vector.Index, emb embedder, cfg ReconcilerConfig) *Reconciler {
	if cfg.SweepEvery <= 0 {
		cfg.SweepEvery = 5 * time.Minute
	}
	if cfg.MinBackoff <= 0 {
		cfg.MinBackoff = time.Second
	}
	if cfg.MaxBackoff <= 0 {
		cfg.MaxBackoff = 5 * time.Minute
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &Reconciler{
		store:  store,
		idx:    idx,
		emb:    emb,
		cfg:    cfg,
		wake:   make(chan struct{}, 1),
		retry:  make(chan struct{}, 1),
		now:    cfg.Now,
		health: httpd.ReconcilerHealth{Configured: true},
	}
}

// Wake nudges the reconciler to run a cycle soon (non-blocking, coalesced).
// After a definitive request rejection, pending work waits for backoff expiry.
func (r *Reconciler) Wake() {
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

// RetryNow retries pending work after an explicit credential reload, bypassing
// the rejection backoff (non-blocking, coalesced).
func (r *Reconciler) RetryNow() {
	select {
	case r.retry <- struct{}{}:
	default:
	}
}

// Health returns a snapshot of reconciler state. markSuccess swaps in a fresh
// *time.Time rather than mutating in place, so today there is no shared pointer
// to race on. Deep-copying LastSuccessAt here is defensive isolation: it locks
// down the "a returned snapshot is never aliased to live state" invariant so a
// future in-place mutation can't silently start leaking through callers.
func (r *Reconciler) Health() httpd.ReconcilerHealth {
	r.mu.Lock()
	defer r.mu.Unlock()
	h := r.health
	if err := r.restoreErr; err != nil {
		h.LastError, h.FailureCause, h.LastErrorStatus = err.Error(), failureCause(err), 0
	}
	h.ProducerErrors = maps.Clone(r.health.ProducerErrors)
	if h.LastSuccessAt != nil {
		t := *h.LastSuccessAt
		h.LastSuccessAt = &t
	}
	if r.health.StartedAt != nil {
		t := *r.health.StartedAt
		h.StartedAt = &t
	}
	if r.health.LastProgressAt != nil {
		t := *r.health.LastProgressAt
		h.LastProgressAt = &t
	}
	return h
}

// Run drains dirty work until ctx is cancelled, waking on Wake(), a periodic
// safety sweep, and after backoff on failure.
func (r *Reconciler) Run(ctx context.Context) error {
	if r.cfg.Restore != nil {
		var wg sync.WaitGroup
		wg.Go(func() { r.restoreModel(ctx) })
		defer wg.Wait()
	}
	retry := newLeaseRetryBackoff(r)
	for {
		release, err := r.idx.AcquireReconcilerLease(ctx)
		leadershipAcquired := err == nil
		if leadershipAcquired {
			err = r.runLeader(ctx)
			err = errors.Join(err, release())
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		r.markError(err)
		timer := time.NewTimer(retry.afterAttempt(leadershipAcquired, err))
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

// Restore files even when another daemon holds the indexing lease.
func (r *Reconciler) restoreModel(ctx context.Context) {
	backoff := r.cfg.MinBackoff
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		err := r.cfg.Restore(ctx)
		delay := r.cfg.SweepEvery
		if err != nil {
			err = fmt.Errorf("%w: %w", errRestoreModel, err)
			backoff = r.nextBackoff(backoff, err)
			delay = backoff
		} else {
			backoff = r.cfg.MinBackoff
		}
		r.mu.Lock()
		recovered := r.restoreErr != nil && err == nil
		r.restoreErr = err
		r.mu.Unlock()
		if recovered {
			r.RetryNow()
		}
		timer.Reset(delay)
	}
}

type leaseRetryBackoff struct {
	reconciler *Reconciler
	current    time.Duration
}

func newLeaseRetryBackoff(reconciler *Reconciler) *leaseRetryBackoff {
	return &leaseRetryBackoff{reconciler: reconciler, current: reconciler.cfg.MinBackoff}
}

// afterAttempt returns the delay before the next lease attempt and advances
// the retry schedule. Reaching leadership resets accumulated acquisition
// failures before the next loss is scheduled.
func (b *leaseRetryBackoff) afterAttempt(leadershipAcquired bool, err error) time.Duration {
	if leadershipAcquired {
		b.current = b.reconciler.cfg.MinBackoff
	}
	delay := b.current
	b.current = b.reconciler.nextBackoff(b.current, err)
	return delay
}

func (r *Reconciler) runLeader(ctx context.Context) error {
	backoff := r.cfg.MinBackoff
	rejected := false
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-r.wake:
			if rejected {
				continue // The timer will drain pending work without extending the delay.
			}
		case <-r.retry:
		case <-timer.C:
		}
		attempted, err := r.reconcileAdmitted(ctx)
		if !attempted {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			timer.Reset(0)
			continue
		}
		if err == nil {
			rejected = false
			backoff = r.cfg.MinBackoff
			timer.Reset(r.cfg.SweepEvery)
		} else {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if leaseErr := r.idx.ValidateReconcilerLease(ctx); leaseErr != nil {
				return errors.Join(err, leaseErr)
			}
			backoff = r.nextBackoff(backoff, err)
			apiErr, ok := errors.AsType[*embedclient.APIError](err)
			rejected = ok && requestRejected(apiErr)
			timer.Reset(backoff)
		}
	}
}

func (r *Reconciler) reconcileAdmitted(ctx context.Context) (bool, error) {
	if r.cfg.DrainAdmission == nil {
		return true, r.ReconcileOnce(ctx)
	}
	lease, admitted, retry := r.cfg.DrainAdmission()
	if !admitted {
		if retry == nil {
			<-ctx.Done()
			return false, ctx.Err()
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-retry:
			return false, nil
		}
	}
	defer lease.Release()
	ctx = context.WithValue(ctx, producerAdmissionContextKey{}, activity.Admission(lease.Fork))
	return true, r.ReconcileOnce(ctx)
}

func (r *Reconciler) nextBackoff(cur time.Duration, err error) time.Duration {
	if apiErr, ok := errors.AsType[*embedclient.APIError](err); ok {
		if requestRejected(apiErr) {
			return r.cfg.MaxBackoff
		}
		if apiErr.RetryAfter > 0 {
			return apiErr.RetryAfter
		}
	}
	next := min(cur*2, r.cfg.MaxBackoff)
	return next
}

// requestRejected reports a client error that will fail the same way on the
// next attempt: a refused key, an unknown model or route, an unsupported
// field, or an input the endpoint refuses. Every Kit Reason for a 4xx other
// than 408 and 429 means that, including ReasonUnknown, so the status decides.
// Waiting the full backoff keeps a misconfiguration from being retried like a
// transient failure. Whether a document is skipped is decided separately by
// the fill's replay probe.
func requestRejected(apiErr *embedclient.APIError) bool {
	return apiErr.StatusCode >= http.StatusBadRequest &&
		apiErr.StatusCode < http.StatusInternalServerError &&
		!apiErr.Retryable()
}

// ReconcileOnce refreshes the mirror, fills eligible documents for the desired
// generation, cuts over when no eligible backfill remains, and updates health.
// Deferred shared content stays pending and retryable without blocking eligible
// private search from moving to the configured recipe.
//
// Cold start (no active generation: fresh sidecar or first upgrade) cuts the
// new generation over immediately, before the fill, so search serves partial
// results during the initial backfill and the health backlog explains the
// coverage. A model change (an active generation exists) keeps the
// build-then-cutover path: the old generation stays active until all eligible
// documents are filled; documents withheld by shared-project policy do not
// keep the old recipe active.
func (r *Reconciler) ReconcileOnce(ctx context.Context) error {
	// Opt-out needs neither issue admission nor a valid embedding recipe.
	commentsEnabled := r.idx.CommentEmbeddingsEnabled()
	var commentErr error
	if !commentsEnabled {
		_, commentErr = r.idx.RefreshCommentMirror(ctx, r.store, nil)
	}
	if _, err := r.idx.RefreshMirror(ctx, r.store, r.cfg.EmbeddingProjectAllowed); err != nil {
		r.markError(err)
		return err
	}
	gen := r.emb.Generation()
	key := gen.Fingerprint()
	var portableRecipe *embedding.ArtifactIdentity
	if portable, ok := r.emb.(interface {
		ArtifactIdentity(string, string, string) (embedding.ArtifactIdentity, error)
	}); ok {
		recipe, err := portable.ArtifactIdentity("", "", r.store.InstanceUID())
		if err != nil {
			r.markError(err)
			return err
		}
		portableRecipe = &recipe
	}
	commentAllowed := r.cfg.EmbeddingProjectAllowed
	if portableRecipe != nil {
		commentAllowed = func(ctx context.Context, projectUID string) (bool, error) {
			return r.projectGenerationAllowed(ctx, projectUID, *portableRecipe, false)
		}
	}
	var pendingComments int64
	if commentsEnabled {
		_, commentErr = r.idx.RefreshCommentMirror(ctx, r.store, commentAllowed)
		if commentErr == nil {
			pendingComments, commentErr = r.idx.CommentBacklog(ctx, key)
		}
	}
	if err := r.idx.EnsureBuilding(ctx, key, gen); err != nil {
		r.markError(err)
		return err
	}
	activeKey, active, err := r.idx.ActiveGeneration(ctx)
	if err != nil {
		r.markError(err)
		return err
	}
	if !active {
		if err := r.idx.CutOver(ctx, key); err != nil {
			r.markError(err)
			return err
		}
		activeKey = key
	}
	if portableRecipe != nil {
		if _, err := r.idx.ReconcileArtifacts(ctx, key, r.store, *portableRecipe, r.cfg.EmbeddingProjectAllowed); err != nil {
			r.markError(err)
			return err
		}
	}
	// Publish the pending count before the fill so /health reports the real
	// backlog during a long backfill instead of the previous cycle's value.
	embedded, skipped, backlog, err := r.idx.Coverage(ctx, key)
	if err != nil {
		r.markError(err)
		return err
	}
	r.setCoverage(key, embedded, skipped, backlog+pendingComments)
	var fillErr error
	var eligibilityDeferred int
	if portableRecipe != nil {
		// Reconcile each project's upstream artifacts once per fill. A failed
		// connection defers its remaining documents until the next fill, while
		// successful connections still revalidate live authority per document.
		checked := make(map[string]bool)
		_, eligibilityDeferred, fillErr = r.idx.FillWithArtifactsDetailed(ctx, key, r.store, *portableRecipe, r.emb.EncodeFunc(), r.cfg.BatchSize, r.cfg.BatchOptions, r.markDocumentFilled, r.cfg.EmbeddingProjectAllowed, func(ctx context.Context, projectUID string) (bool, error) {
			previous, exists := checked[projectUID]
			if exists && !previous {
				return false, nil
			}
			allowed, err := r.projectGenerationAllowed(ctx, projectUID, *portableRecipe, !exists)
			if err == nil {
				checked[projectUID] = allowed
			}
			return allowed, err
		})
	} else {
		_, fillErr = r.idx.Fill(ctx, key, r.emb.EncodeFunc(), r.cfg.BatchSize, r.cfg.BatchOptions, r.markDocumentFilled)
	}
	if err := fillErr; err != nil {
		if embedded, skipped, backlog, coverageErr := r.idx.Coverage(ctx, key); coverageErr == nil {
			r.setCoverage(key, embedded, skipped, backlog+pendingComments)
		}
		r.markError(err)
		return err
	}
	embedded, skipped, backlog, err = r.idx.Coverage(ctx, key)
	if err != nil {
		r.markError(err)
		return err
	}
	if backlog == 0 || (eligibilityDeferred > 0 && backlog == int64(eligibilityDeferred)) {
		if err := r.idx.CutOver(ctx, key); err != nil {
			r.markError(err)
			return err
		}
		activeKey = key
	}
	r.setCoverage(key, embedded, skipped, backlog+pendingComments)
	// SQLite cannot reopen a retired generation. Keep the previous comment
	// key usable if a replacement issue fill stops short of cutover.
	if commentsEnabled && commentErr == nil && activeKey == key {
		commentErr = r.idx.FillComments(ctx, key, gen, r.store, r.emb.EncodeFunc(), r.cfg.BatchSize, r.cfg.BatchOptions, commentAllowed, r.commentProgress(backlog), r.wake)
	}
	if commentErr != nil {
		r.markError(commentErr)
		return commentErr
	}
	r.markSuccess()
	return nil
}

func (r *Reconciler) commentProgress(issueBacklog int64) func(int64) {
	return func(pending int64) {
		r.mu.Lock()
		r.health.Backlog = issueBacklog + pending
		r.mu.Unlock()
	}
}

func (r *Reconciler) markDocumentFilled(embedded bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if embedded {
		r.health.Embedded++
	} else {
		r.health.Skipped++
	}
	r.health.Backlog--
	r.recordProgressLocked(r.health.Embedded+r.health.Skipped, r.now())
}

func (r *Reconciler) markSuccess() {
	now := time.Now().UTC()
	r.mu.Lock()
	defer r.mu.Unlock()
	r.health.LastSuccessAt = &now
	r.health.LastError = ""
	r.health.FailureCause = ""
	r.health.LastErrorStatus = 0
}

func (r *Reconciler) markError(err error) {
	cause := failureCause(err)
	if cause == unknownFailureCause {
		slog.Error("search indexing failed", "err", err)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.health.LastError = err.Error()
	r.health.FailureCause = cause
	r.health.ETASeconds = nil
	if apiErr, ok := errors.AsType[*embedclient.APIError](err); ok {
		r.health.LastErrorStatus = apiErr.StatusCode
	} else {
		r.health.LastErrorStatus = 0
	}
}

var errRestoreModel = errors.New("restore local search model")

const unknownFailureCause = "Kata couldn't finish preparing search for an unknown reason."

func failureCause(err error) string {
	var state interface{ SQLState() string }
	if embedding.DiskFull(err) || vector.IsDiskFull(err) || (errors.As(err, &state) && state.SQLState() == "53100") {
		return "Not enough disk space to prepare search. Free space, then try again."
	}
	if errors.Is(err, errRestoreModel) {
		if errors.Is(err, os.ErrPermission) {
			return "Kata couldn't access the local search model. Check file and directory permissions."
		}
		if _, ok := errors.AsType[*net.OpError](err); ok {
			return "Kata couldn't download the local search model. Check the network connection. Kata will retry automatically."
		}
		return "Kata couldn't restore the local search model. Kata will retry automatically."
	}
	if credential, ok := errors.AsType[*embedding.CredentialError](err); ok {
		if credential.Provider != nil {
			switch credential.Provider.StatusCode {
			case http.StatusForbidden:
				return "The embedding provider denied access (403). Check provider permissions and model access."
			case http.StatusUnauthorized:
				return "The embedding provider requires valid credentials (401). Check the configured credentials."
			}
		}
		return "Embedding credentials need attention."
	}
	if e, ok := errors.AsType[*embedclient.APIError](err); ok {
		if e.Reason == embedclient.ReasonQuotaExhausted {
			return "The embedding provider's quota is exhausted. Check its billing and usage limits."
		}
		return fmt.Sprintf("The embedding provider returned HTTP %d.", e.StatusCode)
	}
	if e, ok := errors.AsType[*embedclient.TransportError](err); ok {
		if errors.Is(err, syscall.ECONNREFUSED) {
			return "The embedding provider refused the connection."
		}
		if e.Timeout() {
			return "The embedding provider timed out."
		}
		return "The embedding provider couldn't be reached."
	}
	return unknownFailureCause
}

func (r *Reconciler) setCoverage(generation string, embedded, skipped, backlog int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.health.Embedded = embedded
	r.health.Skipped = skipped
	r.health.Backlog = backlog
	if backlog == 0 {
		r.resetProgressLocked()
		return
	}
	processed := embedded + skipped
	total := processed + backlog
	if r.progress.generation != generation || r.progress.total != total ||
		processed < r.progress.lastProcessed || r.progress.startedAt.IsZero() {
		now := r.now()
		r.progress = embeddingProgress{
			generation:    generation,
			total:         total,
			lastProcessed: processed,
			lastAt:        now,
			startedAt:     now,
		}
		r.health.StartedAt = &now
		r.health.LastProgressAt = nil
		r.health.RatePerSecond = nil
		r.health.ETASeconds = nil
		return
	}
	if processed > r.progress.lastProcessed {
		r.recordProgressLocked(processed, r.now())
	}
}

func (r *Reconciler) recordProgressLocked(processed int64, now time.Time) {
	delta := processed - r.progress.lastProcessed
	elapsed := now.Sub(r.progress.lastAt).Seconds()
	r.progress.lastProcessed = processed
	r.progress.lastAt = now
	r.health.LastProgressAt = &now
	if delta <= 0 || elapsed <= 0 {
		return
	}
	instantRate := float64(delta) / elapsed
	if r.progress.samples == 0 {
		r.progress.rate = instantRate
	} else {
		r.progress.rate = progressRateAlpha*instantRate + (1-progressRateAlpha)*r.progress.rate
	}
	r.progress.samples++
	if r.progress.samples < 2 {
		return
	}
	rate := r.progress.rate
	r.health.RatePerSecond = &rate
	if r.health.Backlog > 0 {
		eta := int64(math.Ceil(float64(r.health.Backlog) / rate))
		r.health.ETASeconds = &eta
	} else {
		r.health.ETASeconds = nil
	}
}

func (r *Reconciler) resetProgressLocked() {
	r.progress = embeddingProgress{}
	r.health.RatePerSecond = nil
	r.health.ETASeconds = nil
	r.health.StartedAt = nil
	r.health.LastProgressAt = nil
}
