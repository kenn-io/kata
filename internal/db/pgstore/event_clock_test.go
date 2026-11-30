package pgstore

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

func openEventClockStore(t *testing.T, schema string) *Store {
	t.Helper()
	if testing.Short() {
		t.Skip("requires postgres testcontainer")
	}
	ctx := t.Context()
	dsn, cleanup := testenv.NewPostgresContainer(t, ctx)
	t.Cleanup(cleanup)
	// A table this small is scanned sequentially, and a sequential scan takes a
	// serializable lock on the whole table. Index scans match real databases.
	setup, err := sql.Open("pgx", dsn)
	require.NoError(t, err)
	_, err = setup.ExecContext(ctx, `DO $$ BEGIN
EXECUTE format('ALTER DATABASE %I SET enable_seqscan = off', current_database());
END $$`)
	require.NoError(t, err)
	require.NoError(t, setup.Close())
	store, err := OpenWithConfig(ctx, dsn, Config{Schema: schema, SchemaMode: SchemaModeBootstrap})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	return store
}

// Reading the newest clock value inside a writer's serializable snapshot takes
// a predicate lock on the clock index. Any concurrent event insert then
// conflicts with the writer, and PostgreSQL aborts one of them with 40001.
func TestCreateIssueTakesNoSerializableLockOnEventClock(t *testing.T) {
	store := openEventClockStore(t, "event_clock_predicate")
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "spoke-project")
	require.NoError(t, err)

	// PostgreSQL keeps a committed serializable transaction's predicate locks
	// while an overlapping serializable transaction stays open.
	overlap, err := store.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelSerializable})
	require.NoError(t, err)
	t.Cleanup(func() { _ = overlap.Rollback() })
	var one int
	require.NoError(t, overlap.QueryRowContext(ctx, `SELECT 1`).Scan(&one))

	_, _, err = store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID, Title: "Concurrent issue", Author: "example-actor",
	})
	require.NoError(t, err)

	var held []string
	rows, err := store.QueryContext(ctx, `SELECT DISTINCT relation::regclass::text FROM pg_locks
WHERE mode = 'SIReadLock'
  AND database = (SELECT oid FROM pg_database WHERE datname = current_database())
  AND relation IN ('events'::regclass, 'idx_events_hlc'::regclass)`)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var relation string
		require.NoError(t, rows.Scan(&relation))
		held = append(held, relation)
	}
	require.NoError(t, rows.Err())
	assert.Empty(t, held, "the writer must not read the event clock under its serializable snapshot")
}

// A local event follows a supplied timestamp inserted earlier in its own
// transaction, even when that timestamp is ahead of wall time.
func TestEventClockFollowsSuppliedTimestampInSameTransaction(t *testing.T) {
	store := openEventClockStore(t, "event_clock_supplied")
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "spoke-project")
	require.NoError(t, err)
	future := db.EventHLCTimestamp{PhysicalMS: time.Now().Add(time.Hour).UnixMilli(), Counter: 7}

	var supplied, local db.Event
	require.NoError(t, store.withSerializableTx(ctx, func(tx *sql.Tx) error {
		var err error
		supplied, err = store.insertEventTx(ctx, tx, eventInsert{
			ProjectID: project.ID, ProjectUID: project.UID, ProjectName: project.Name,
			Type: "project.metadata_updated", Actor: "example-actor", Payload: "{}", HLC: &future,
		})
		if err != nil {
			return err
		}
		local, err = store.insertEventTx(ctx, tx, eventInsert{
			ProjectID: project.ID, ProjectUID: project.UID, ProjectName: project.Name,
			Type: "project.metadata_updated", Actor: "example-actor", Payload: "{}",
		})
		return err
	}))
	assert.Equal(t, future, clockOf(supplied))
	assert.Greater(t, compareClock(clockOf(local), future), 0)

	// A later transaction reads the committed future timestamp.
	_, after, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID, Title: "After the supplied timestamp", Author: "example-actor",
	})
	require.NoError(t, err)
	assert.Greater(t, compareClock(clockOf(after), clockOf(local)), 0)
}

func clockOf(event db.Event) db.EventHLCTimestamp {
	return db.EventHLCTimestamp{PhysicalMS: event.HLCPhysicalMS, Counter: event.HLCCounter}
}

func compareClock(a, b db.EventHLCTimestamp) int {
	return cmp.Or(cmp.Compare(a.PhysicalMS, b.PhysicalMS), cmp.Compare(a.Counter, b.Counter))
}

func TestEventClockRelayResetInSameTransaction(t *testing.T) {
	store := openEventClockStore(t, "event_clock_reset")
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "spoke-project")
	require.NoError(t, err)
	future := db.EventHLCTimestamp{PhysicalMS: time.Now().Add(time.Hour).UnixMilli(), Counter: 3}
	var local db.Event
	err = store.withSerializableTx(ctx, func(tx *sql.Tx) error {
		if err := lockEventSequenceTx(ctx, tx); err != nil {
			return err
		}
		err := (relayResetBackend{d: store, tx: tx}).InsertRelayResetEvent(ctx, project.ID, db.RemoteEvent{
			EventUID: "01KATA00000000000000000013", OriginInstanceUID: "01KATA00000000000000000014", ProjectName: project.Name,
			Type: "project.metadata_updated", Actor: "example-actor", Payload: []byte("{}"),
			HLCPhysicalMS: future.PhysicalMS, HLCCounter: future.Counter, ContentHash: strings.Repeat("a", 64), CreatedAt: time.Now(),
		})
		if err != nil {
			return err
		}
		local, err = store.insertEventTx(ctx, tx, eventInsert{ProjectID: project.ID, ProjectUID: project.UID, ProjectName: project.Name, Type: "project.metadata_updated", Actor: "example-actor", Payload: "{}"})
		return err
	})
	require.NoError(t, err)
	require.Greater(t, compareClock(clockOf(local), future), 0)
}

func TestEventClockQueuedDDLIsRetryable(t *testing.T) {
	store := openEventClockStore(t, "event_clock_ddl")
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "spoke-project")
	require.NoError(t, err)
	insert := eventInsert{ProjectID: project.ID, ProjectUID: project.UID, ProjectName: project.Name, Type: "project.metadata_updated", Actor: "example-actor", Payload: "{}"}
	ddlCtx, cancelDDL := context.WithTimeout(ctx, 5*time.Second)
	defer cancelDDL()
	done := make(chan error, 1)
	attempts := 0
	var first, second db.Event
	err = store.withSerializableTx(ctx, func(tx *sql.Tx) error {
		attempts++
		if attempts == 2 {
			if err := <-done; err != nil {
				return err
			}
		}
		var err error
		first, err = store.insertEventTx(ctx, tx, insert)
		if err != nil {
			return err
		}
		if attempts == 1 {
			go func() {
				ddl, err := store.BeginTx(ddlCtx, nil)
				if err == nil {
					_, err = ddl.ExecContext(ddlCtx, `LOCK TABLE events IN ACCESS EXCLUSIVE MODE`)
					if err == nil {
						err = ddl.Commit()
					} else {
						_ = ddl.Rollback()
					}
				}
				done <- err
			}()
			waitCtx, cancelWait := context.WithTimeout(ctx, 3*time.Second)
			defer cancelWait()
			ticker := time.NewTicker(10 * time.Millisecond)
			defer ticker.Stop()
			for {
				var count int
				if err := store.QueryRowContext(waitCtx, `SELECT count(*) FROM pg_locks WHERE relation='events'::regclass AND mode='AccessExclusiveLock' AND NOT granted`).Scan(&count); err != nil {
					return err
				}
				if count > 0 {
					break
				}
				select {
				case <-waitCtx.Done():
					return waitCtx.Err()
				case <-ticker.C:
				}
			}
			writeCtx, cancel := context.WithTimeout(ctx, time.Second)
			defer cancel()
			_, err = store.insertEventTx(writeCtx, tx, insert)
			require.Error(t, err)
			require.True(t, IsTransient(err), "expected transient lock error, got %v", err)
			return err
		}
		second, err = store.insertEventTx(ctx, tx, insert)
		return err
	})
	require.NoError(t, err)
	require.Equal(t, 2, attempts)
	require.Greater(t, compareClock(clockOf(second), clockOf(first)), 0)
	var count int
	require.NoError(t, store.QueryRowContext(ctx, `SELECT count(*) FROM events WHERE type='project.metadata_updated'`).Scan(&count))
	require.Equal(t, 2, count)
}

func TestEventClockAcrossStoresRollbackAndReopen(t *testing.T) {
	store := openEventClockStore(t, "event_clock_stores")
	ctx := t.Context()
	other, err := OpenWithConfig(ctx, store.dsn, Config{Schema: "event_clock_stores", SchemaMode: SchemaModeBootstrap})
	require.NoError(t, err)
	t.Cleanup(func() {
		if other != nil {
			_ = other.Close()
		}
	})
	project, err := store.CreateProject(ctx, "spoke-project")
	require.NoError(t, err)
	var previous db.Event
	for i := range 20 {
		writer := store
		if i%2 != 0 {
			writer = other
		}
		_, event, err := writer.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: fmt.Sprintf("issue-%d", i), Author: "example-actor"})
		require.NoError(t, err)
		if i > 0 {
			require.Greater(t, event.ID, previous.ID)
			require.Greater(t, compareClock(clockOf(event), clockOf(previous)), 0)
		}
		previous = event
	}
	store.SetMaxOpenConns(1)
	tx, err := store.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelSerializable})
	require.NoError(t, err)
	future := db.EventHLCTimestamp{PhysicalMS: time.Now().Add(time.Hour).UnixMilli(), Counter: 7}
	_, err = store.insertEventTx(ctx, tx, eventInsert{ProjectID: project.ID, ProjectUID: project.UID, ProjectName: project.Name, Type: "project.metadata_updated", Actor: "example-actor", Payload: "{}", HLC: &future})
	require.NoError(t, err)
	require.NoError(t, tx.Rollback())
	_, after, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "after rollback", Author: "example-actor"})
	require.NoError(t, err)
	require.Greater(t, compareClock(clockOf(after), clockOf(previous)), 0)
	require.Less(t, compareClock(clockOf(after), future), 0)
	require.NoError(t, other.Close())
	other, err = OpenWithConfig(ctx, store.dsn, Config{Schema: "event_clock_stores", SchemaMode: SchemaModeBootstrap})
	require.NoError(t, err)
	_, reopened, err := other.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "after reopen", Author: "example-actor"})
	require.NoError(t, err)
	require.Greater(t, compareClock(clockOf(reopened), clockOf(after)), 0)
}

func TestEventClockFollowsReplay(t *testing.T) {
	store := openEventClockStore(t, "event_clock_replay")
	ctx := t.Context()
	const projectUID = "01KATA00000000000000000012"
	const eventUID = "01KATA00000000000000000013"
	const instanceUID = "01KATA00000000000000000014"
	const createdAt = "2026-07-15T12:00:00.000Z"
	future := time.Now().Add(time.Hour).UnixMilli()
	payload := jsontext.Value(`{"name":"spoke-project"}`)
	hash, err := db.EventContentHash(db.EventHashInput{UID: eventUID, OriginInstanceUID: instanceUID, ProjectUID: projectUID, ProjectName: "spoke-project", Type: "project.created", Actor: "example-actor", HLCPhysicalMS: future, CreatedAt: createdAt, Payload: payload})
	require.NoError(t, err)
	require.NoError(t, store.ImportReplay(ctx, []db.ImportRecord{
		&db.MetaKV{Key: "instance_uid", Value: instanceUID},
		&db.ProjectExport{ID: 12, UID: projectUID, Name: "spoke-project", CreatedAt: createdAt, Metadata: jsontext.Value(`{}`), Revision: 1},
		&db.EventExport{ID: 13, UID: eventUID, OriginInstanceUID: instanceUID, ProjectID: 12, ProjectUID: projectUID, ProjectName: "spoke-project", Type: "project.created", Actor: "example-actor", Payload: payload, HLCPhysicalMS: future, ContentHash: hash, CreatedAt: createdAt},
	}, db.ImportOptions{}))
	_, event, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: 12, Title: "after replay", Author: "example-actor"})
	require.NoError(t, err)
	require.Greater(t, compareClock(clockOf(event), db.EventHLCTimestamp{PhysicalMS: future}), 0)
}
