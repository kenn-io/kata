package sqlitestore

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"time"

	"go.kenn.io/kata/internal/testenv/sqlcount"
)

// LinksChangedPayloadForTest exposes linksChangedPayload to external tests so
// they can pin the exact wire bytes without making the function public.
var LinksChangedPayloadForTest = linksChangedPayload

// InstallEnrollmentRotationStageForTest observes the transaction after its
// replacement lookup without adding a production Store method.
func InstallEnrollmentRotationStageForTest(
	store *Store,
	stage func(context.Context) error,
) func() {
	previous := store.rotationStage
	store.rotationStage = stage
	return func() {
		store.rotationStage = previous
	}
}

// InstallExternalRootClockForTest freezes the binding transaction clock and
// returns a restore function for deterministic millisecond-boundary tests.
func InstallExternalRootClockForTest(store *Store, now func() time.Time) func() {
	previous := store.externalRootNow
	store.externalRootNow = now
	return func() { store.externalRootNow = previous }
}

func InstallRelayHistoryFullScanObserverForTest(store *Store, observe func()) func() {
	previous := store.relayHistoryFullScanObserver
	store.relayHistoryFullScanObserver = observe
	return func() { store.relayHistoryFullScanObserver = previous }
}

// MaterializeFederatedProjectOnceForTest runs one materialization attempt
// without RetryTransient, so tests can observe a lost writer race directly.
func MaterializeFederatedProjectOnceForTest(ctx context.Context, store *Store, projectID int64) error {
	return store.materializeFederatedProject(ctx, projectID)
}

const EventSelectForTest = eventSelect

var ScanEventForTest = scanEvent

// WithSinglePoolForTest directs all reads and writes through a test's
// instrumented or connection-limited pool.
func (d Store) WithSinglePoolForTest(pool *sql.DB) *Store {
	d.DB, d.readPool, d.readQ = pool, nil, pool
	return &d
}

// CountStatementsForTest wraps the SQLite driver used by stores opened after
// this call, so they count statements run under a sqlcount.Counter context.
func CountStatementsForTest() func() {
	previous := registeredSQLiteDriver
	registeredSQLiteDriver = func() (driver.Driver, error) {
		inner, err := previous()
		if err != nil {
			return nil, err
		}
		return sqlcount.WrapDriver(inner), nil
	}
	return func() { registeredSQLiteDriver = previous }
}

// SetLookalikeLargeStoreThresholdForTest overrides the issue-count threshold
// that activates large-store title prefiltering in SearchFTSAny.
func SetLookalikeLargeStoreThresholdForTest(store *Store, threshold int) {
	store.lookalikeLargeStoreThreshold = threshold
}

// SetLabelsByIssuesChunkSizeForTest overrides the IN-clause chunk size used by
// LabelsByIssues so tests can exercise multi-chunk merging with small fixtures.
func SetLabelsByIssuesChunkSizeForTest(store *Store, chunkSize int) {
	store.labelsByIssuesChunkSize = chunkSize
}

// ProjectIssueMutationIdempotencyQueryForTest exposes the project-scoped
// receipt lookup so plan tests explain the exact statement the store runs.
func ProjectIssueMutationIdempotencyQueryForTest(eventType string) (string, error) {
	return issueMutationIdempotencyQuery("e.project_id", eventType)
}

const NextClaimReceiptQueryForTest = nextClaimReceiptQuery
const NextClaimRewritesQueryForTest = nextClaimRewritesQuery

var ReadyQueryForTest = buildReadyIssuesQuery
var ReadyGlobalQueryForTest = buildReadyIssuesGlobalQuery
