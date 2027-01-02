package pgstore

import (
	"context"
	"database/sql/driver"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv/sqlcount"
)

const BatchProjectStatsSQLForTest = batchProjectStatsSQL

// BuildListAllIssuesQueryForTest returns the exact SQL and arguments
// ListAllIssues runs, so benchmarks can explain the plan they time.
func BuildListAllIssuesQueryForTest(ctx context.Context, params db.ListAllIssuesParams) (string, []any) {
	return buildListAllIssuesQuery(ctx, params, false)
}

// NewStoreForTesting builds a Store with the given dsn but no live *sql.DB.
// EXPORTED FOR TESTS ONLY — production callers cannot reach this. Used by
// Path() redaction tests that don't need to open a real connection.
func NewStoreForTesting(dsn string) *Store {
	return &Store{dsn: dsn}
}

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

const EventSelectForTest = eventSelect

var ScanEventForTest = scanEvent

// SetStatementTimeoutForTest shortens the per-statement limit for connections
// opened after the call. A test that calls it must not run in parallel.
func SetStatementTimeoutForTest(t testing.TB, timeout string) {
	t.Helper()
	old := statementTimeout
	statementTimeout = timeout
	t.Cleanup(func() { statementTimeout = old })
}

// FederationFoldEventsQueryForTest returns the SQL and arguments that the
// federation fold runs for projectID, so cost tests can EXPLAIN it.
var FederationFoldEventsQueryForTest = federationFoldEventsQuery

// FederationFoldEventsScopedQueryForTest returns the scoped fold SQL and
// arguments for issueScope so cost tests can EXPLAIN it.
var FederationFoldEventsScopedQueryForTest = federationFoldEventsQueryScoped

// FederationScopedLinkEventsByUIDsQueryForTest exposes the scoped link-event
// query so PostgreSQL plan tests can EXPLAIN it before and after ANALYZE.
var FederationScopedLinkEventsByUIDsQueryForTest = federationScopedLinkEventsByUIDsQuery

// WithScopedLinkEventFetchObserverForTest attaches an observer invoked with the
// queried UIDs and fetched event count each time federationScopedLinkEventsByUIDs
// runs under the returned context.
func WithScopedLinkEventFetchObserverForTest(ctx context.Context, observe func(uids []string, fetched int)) context.Context {
	return context.WithValue(ctx, scopedLinkEventFetchObserverKey{}, observe)
}

// FederationScopedLinkBaselineEventsQueryForTest exposes the scoped link
// baseline query so PostgreSQL plan tests can EXPLAIN it before and after ANALYZE.
var FederationScopedLinkBaselineEventsQueryForTest = federationScopedLinkBaselineEventsQuery

// FederationGroupAuthorRewriteEventsQueryForTest exposes the project-event
// author-rewrite lookup so plan tests verify idx_events_project_events usage.
var FederationGroupAuthorRewriteEventsQueryForTest = federationGroupAuthorRewriteEventsQuery

// RelayRootLinkPeersQueryForTest exposes the relay baseline link-peer expansion
// query so plan tests verify it deduplicates matched events before unnesting.
const RelayRootLinkPeersQueryForTest = relayRootLinkPeersQuery

// CountStatementsForTest wraps the connections of stores opened after this
// call, so they count statements run under a sqlcount.Counter context.
func CountStatementsForTest() func() {
	previous := wrapPostgresConnector
	wrapPostgresConnector = func(connector driver.Connector) driver.Connector {
		return sqlcount.WrapConnector(previous(connector))
	}
	return func() { wrapPostgresConnector = previous }
}

// CapturedQueryForTest holds one SQL statement and its bound arguments observed
// on a test Store.
type CapturedQueryForTest struct {
	SQL  string
	Args []any
}

type queryRecorderKey struct{}

// QueryRecorderForTest collects SQL statements executed under contexts returned
// by Context, keeping concurrent setup or background queries separate.
type QueryRecorderForTest struct {
	mu      sync.Mutex
	queries []CapturedQueryForTest
}

// Context marks ctx so traced connections record its statements into r.
func (r *QueryRecorderForTest) Context(ctx context.Context) context.Context {
	return context.WithValue(ctx, queryRecorderKey{}, r)
}

// Reset clears previously recorded statements.
func (r *QueryRecorderForTest) Reset() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.queries = nil
}

// Queries returns a snapshot of recorded statements.
func (r *QueryRecorderForTest) Queries() []CapturedQueryForTest {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]CapturedQueryForTest, len(r.queries))
	copy(out, r.queries)
	return out
}

func (r *QueryRecorderForTest) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if target, _ := ctx.Value(queryRecorderKey{}).(*QueryRecorderForTest); target == r {
		args := make([]any, 0, len(data.Args))
		for _, arg := range data.Args {
			switch arg.(type) {
			case pgx.QueryExecMode, pgx.QueryResultFormats, pgx.QueryResultFormatsByOID, pgx.QueryRewriter:
				continue
			default:
				args = append(args, arg)
			}
		}
		r.mu.Lock()
		r.queries = append(r.queries, CapturedQueryForTest{SQL: data.SQL, Args: args})
		r.mu.Unlock()
	}
	return ctx
}

func (r *QueryRecorderForTest) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// AttachQueryRecorderForTest replaces store's primary and event-clock pools
// with pgx-traced pools scoped to this store so parallel plan tests can inspect
// the exact SQL executed by production Store methods.
func AttachQueryRecorderForTest(t testing.TB, store *Store, dsn string, pgConfig Config) *QueryRecorderForTest {
	t.Helper()
	connConfig, err := pgx.ParseConfig(dsn)
	require.NoError(t, err)
	if connConfig.RuntimeParams == nil {
		connConfig.RuntimeParams = map[string]string{}
	}
	connConfig.RuntimeParams["application_name"] = "kata"
	connConfig.RuntimeParams["statement_timeout"] = statementTimeout
	connConfig.RuntimeParams["idle_in_transaction_session_timeout"] = "60s"
	connConfig.RuntimeParams["search_path"] = quoteIdentifier(pgConfig.Schema)
	recorder := &QueryRecorderForTest{}
	connConfig.Tracer = recorder

	pools := pgConfig.resolvePoolSizes()
	primary := newPostgresPool(*connConfig, pools.maxOpen, pools.maxIdle)
	clock := newPostgresPool(*connConfig, eventClockMaxOpenConns, eventClockMaxIdleConns)
	require.NoError(t, primary.PingContext(t.Context()))

	oldPrimary := store.DB
	oldClock := store.eventClockDB
	store.DB = primary
	store.eventClockDB = clock
	require.NoError(t, oldPrimary.Close())
	if oldClock != nil {
		require.NoError(t, oldClock.Close())
	}
	return recorder
}

// ProjectIssueMutationIdempotencyQueryForTest exposes the project-scoped
// receipt lookup so plan tests explain the exact statement the store runs.
func ProjectIssueMutationIdempotencyQueryForTest(eventType string) (string, error) {
	return issueMutationIdempotencyQuery("e.project_id", eventType)
}
