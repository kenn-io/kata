package pgstore

import (
	"context"
	"crypto/rand"
	"database/sql"
	"database/sql/driver"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

const federationRunnerLeasePollInterval = 100 * time.Millisecond

type federationRunnerLeaseState struct {
	// A lease connection is a single PostgreSQL session. Serialize every query
	// and release operation so the runner and its monitor never drive pgx on
	// that session concurrently.
	mu sync.Mutex
	// held is stored under mu. FederationSyncRetries and saves read it without
	// mu, so a status request or save never waits behind a stuck lease check.
	held atomic.Pointer[federationLease]
}

// federationLease is one won runner lease. The pointer to it is published whole,
// so a reader never sees a session without its token.
type federationLease struct {
	conn *sql.Conn
	// token is random per lease. Saves write only while the token row still
	// holds it, which keeps a former leader's late save from replacing its
	// successor's.
	token string
	// pid is the lease session's backend pid, stamped on each save.
	pid int64
}

var errFederationLeaseHeld = errors.New("postgres federation runner lease already held by this store")

// federationRunnerLockMatch selects the pg_locks row of the runner lock named
// by $1 on the current database. The query adds its own pid filter, if any.
const federationRunnerLockMatch = `locktype = 'advisory'
			   AND granted
			   AND classid = (pg_catalog.hashtext(pg_catalog.current_database())::bigint & 4294967295)
			   AND objid = (pg_catalog.hashtext($1)::bigint & 4294967295)`

// AcquireFederationRunnerLease elects one federation runner for this
// PostgreSQL database/schema pair. The advisory lock is session-scoped and is
// held across each runner's complete poll/apply/cursor cycle.
// The boolean reports whether another runner held the lock during this call.
func (s *Store) AcquireFederationRunnerLease(ctx context.Context) (func() error, bool, error) {
	lockName := "kata:federation:runner:" + s.schema
	standby := false
	for {
		conn, err := s.Conn(ctx)
		if err != nil {
			if stop := failedFederationLeaseStep(ctx, err, "reserve postgres federation runner lease connection"); stop != nil {
				return nil, standby, stop
			}
			continue
		}
		var acquired bool
		err = conn.QueryRowContext(ctx, `
		SELECT pg_catalog.pg_try_advisory_lock(
			pg_catalog.hashtext(pg_catalog.current_database()),
			pg_catalog.hashtext($1)
		)`, lockName).Scan(&acquired)
		if err != nil {
			_ = conn.Close()
			if stop := failedFederationLeaseStep(ctx, err, "try postgres federation runner lease"); stop != nil {
				return nil, standby, stop
			}
			continue
		}
		if !acquired {
			standby = true
			_ = conn.Close()
			if waitErr := waitForFederationRunnerLeaseRetry(ctx); waitErr != nil {
				return nil, standby, waitErr
			}
			continue
		}

		lease, err := s.publishFederationLease(ctx, conn)
		if errors.Is(err, errFederationLeaseHeld) {
			return nil, standby, err
		}
		if err != nil {
			if stop := failedFederationLeaseStep(ctx, err, "write postgres federation runner lease token"); stop != nil {
				return nil, standby, stop
			}
			continue
		}

		var once sync.Once
		var releaseErr error
		return func() error {
			once.Do(func() {
				s.federationLease.mu.Lock()
				defer s.federationLease.mu.Unlock()
				s.federationLease.held.CompareAndSwap(lease, nil)
				// A canceled lock check can break the connection, so sending an
				// unlock query here can fail during normal shutdown.
				releaseErr = discardFederationLeaseConn(lease.conn)
				if errors.Is(releaseErr, driver.ErrBadConn) || errors.Is(releaseErr, sql.ErrConnDone) {
					// ErrBadConn requests disposal; ErrConnDone means database/sql
					// already disposed of the session after a failed query.
					releaseErr = nil
				}
			})
			return releaseErr
		}, standby, nil
	}
}

// failedFederationLeaseStep returns the error that ends the acquire loop after
// a failed step, or nil when the loop should try again after a short wait.
func failedFederationLeaseStep(ctx context.Context, err error, step string) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if !isFederationRunnerLeaseRetryable(err) {
		return fmt.Errorf("%s: %w", step, mapSQLError(err, nil))
	}
	return waitForFederationRunnerLeaseRetry(ctx)
}

// federationLeaseTokenKey names the meta row that holds the current lease's
// token. Export leaves it out.
const federationLeaseTokenKey = "federation_runner_lease"

// publishFederationLease records a new token for the lease won on conn, then
// publishes the lease. The advisory lock belongs to conn's session, so any
// failure discards that session rather than returning it to the pool with the
// lock still held. A token write waits behind a former leader's save in flight.
func (s *Store) publishFederationLease(ctx context.Context, conn *sql.Conn) (*federationLease, error) {
	if s.federationLease.held.Load() != nil {
		// Writing a token now would void the lease this store still holds.
		_ = discardFederationLeaseConn(conn)
		return nil, errFederationLeaseHeld
	}
	secret := make([]byte, 16)
	if _, err := rand.Read(secret); err != nil {
		_ = discardFederationLeaseConn(conn)
		return nil, fmt.Errorf("create federation runner lease token: %w", err)
	}
	lease := &federationLease{conn: conn, token: hex.EncodeToString(secret)}
	err := conn.QueryRowContext(ctx, `INSERT INTO meta(key,value) VALUES($1,$2)
		ON CONFLICT(key) DO UPDATE SET value=excluded.value
		RETURNING pg_catalog.pg_backend_pid()`, federationLeaseTokenKey, lease.token).Scan(&lease.pid)
	if err != nil {
		_ = discardFederationLeaseConn(conn)
		return nil, err
	}
	s.federationLease.mu.Lock()
	defer s.federationLease.mu.Unlock()
	if !s.federationLease.held.CompareAndSwap(nil, lease) {
		_ = discardFederationLeaseConn(conn)
		return nil, errFederationLeaseHeld
	}
	return lease, nil
}

// discardFederationLeaseConn ends the lease session, which releases its
// advisory lock.
func discardFederationLeaseConn(conn *sql.Conn) error {
	return conn.Raw(func(any) error { return driver.ErrBadConn })
}

func isFederationRunnerLeaseRetryable(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, driver.ErrBadConn) || pgconn.SafeToRetry(err) || IsTransient(err) {
		return true
	}
	var state interface{ SQLState() string }
	if !errors.As(err, &state) {
		return false
	}
	code := state.SQLState()
	return strings.HasPrefix(code, "08") || code == "57P01" || code == "57P02" || code == "57P03"
}

// ValidateFederationRunnerLease verifies the exact session used to acquire
// leadership is still alive and owns the schema's advisory lock.
func (s *Store) ValidateFederationRunnerLease(ctx context.Context) error {
	s.federationLease.mu.Lock()
	defer s.federationLease.mu.Unlock()
	lease := s.federationLease.held.Load()
	if lease == nil {
		return errors.New("postgres federation runner lease is not held")
	}
	lockName := "kata:federation:runner:" + s.schema
	var held bool
	err := lease.conn.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1
			  FROM pg_catalog.pg_locks
			 WHERE pid = pg_catalog.pg_backend_pid()
			   AND `+federationRunnerLockMatch+`
		)`, lockName).Scan(&held)
	if err != nil {
		return fmt.Errorf("validate postgres federation runner lease: %w", err)
	}
	if !held {
		return errors.New("postgres federation runner lease was lost")
	}
	return nil
}

func waitForFederationRunnerLeaseRetry(ctx context.Context) error {
	timer := time.NewTimer(federationRunnerLeasePollInterval)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
