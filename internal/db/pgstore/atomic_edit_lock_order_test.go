package pgstore_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/pgstore"
	"go.kenn.io/kata/internal/testenv"
)

func pgDatabaseDeadlocks(ctx context.Context, t *testing.T, store *pgstore.Store) int64 {
	t.Helper()
	_, err := store.ExecContext(ctx, `SELECT pg_stat_force_next_flush()`)
	require.NoError(t, err)
	var deadlocks int64
	err = store.QueryRowContext(ctx,
		`SELECT deadlocks FROM pg_stat_database WHERE datname = current_database()`).Scan(&deadlocks)
	require.NoError(t, err)
	return deadlocks
}

// TestEditIssueAtomicSharedTargetDoesNotDeadlockOnLockUpgrade pins that
// EditIssueAtomic acquires FOR UPDATE on link targets upfront instead of taking
// FOR SHARE first and later upgrading to FOR UPDATE when bumping revisions.
// With a shared-to-exclusive upgrade, holding FOR SHARE on the target while
// EditIssueAtomic runs and then upgrading the holder's lock deadlocks with
// 40P01 (either failing the unretried holder or incrementing pg_stat_database
// deadlocks while withSerializableTx silently retries).
func TestEditIssueAtomicSharedTargetDoesNotDeadlockOnLockUpgrade(t *testing.T) {
	if testing.Short() {
		t.Skip("requires postgres testcontainer")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	dsn, cleanup := testenv.NewPostgresContainer(t, ctx)
	t.Cleanup(cleanup)

	store, err := pgstore.OpenWithConfig(ctx, dsn, pgstore.Config{
		Schema: "atomic_edit_lock_order_store", SchemaMode: pgstore.SchemaModeBootstrap,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	project, err := store.CreateProject(ctx, "spoke-project")
	require.NoError(t, err)
	source, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID, Title: "source", Author: "worker",
	})
	require.NoError(t, err)
	target, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID, Title: "shared-target", Author: "worker",
	})
	require.NoError(t, err)

	deadlocksBefore := pgDatabaseDeadlocks(ctx, t, store)

	// Hold FOR SHARE on target (modeling a concurrent reader/validator before
	// lock upgrade). EditIssueAtomic must block trying to acquire FOR UPDATE on
	// target without taking FOR SHARE first, so upgrading holder to FOR UPDATE
	// completes cleanly with zero deadlocks.
	holder, err := store.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = holder.Rollback() }()
	_, err = holder.ExecContext(ctx, `SELECT 1 FROM issues WHERE id = $1 FOR SHARE`, target.ID)
	require.NoError(t, err)

	editErrCh := make(chan error, 1)
	go func() {
		_, editErr := store.EditIssueAtomic(ctx, db.EditIssueAtomicParams{
			IssueID:                 source.ID,
			Actor:                   "worker",
			AddBlocks:               []int64{target.ID},
			ExpectedLinkProjectUIDs: map[int64]string{target.ID: project.UID},
		})
		editErrCh <- editErr
	}()

	select {
	case editErr := <-editErrCh:
		require.NoError(t, editErr)
		require.NoError(t, holder.Commit())
		t.Fatal("EditIssueAtomic completed while holder still held FOR SHARE on target")
	case <-time.After(300 * time.Millisecond): //nolint:kennlint // deadlinetest: absence window; holder holds FOR SHARE on target, so EditIssueAtomic stays blocked on FOR UPDATE
	}

	_, upgradeErr := holder.ExecContext(ctx,
		`UPDATE issues SET revision = revision + 1 WHERE id = $1`, target.ID)
	if upgradeErr == nil {
		upgradeErr = holder.Commit()
	}
	editErr := <-editErrCh

	assert.NoError(t, upgradeErr, "holder lock upgrade must not deadlock against EditIssueAtomic")
	assert.NoError(t, editErr, "EditIssueAtomic must succeed after holder commits")
	require.Equal(t, deadlocksBefore, pgDatabaseDeadlocks(ctx, t, store),
		"EditIssueAtomic lock upgrade must record zero PostgreSQL deadlocks")

	// Also verify concurrent EditIssueAtomic writers sharing one target incur
	// zero PostgreSQL deadlocks.
	const sharedTargetSources = 4
	sources := make([]db.Issue, 0, sharedTargetSources)
	for range sharedTargetSources {
		src, _, createErr := store.CreateIssue(ctx, db.CreateIssueParams{
			ProjectID: project.ID, Title: "shared-target-source", Author: "worker",
		})
		require.NoError(t, createErr)
		sources = append(sources, src)
	}
	targetBefore, err := store.IssueByID(ctx, target.ID)
	require.NoError(t, err)

	start := make(chan struct{})
	errs := make(chan error, sharedTargetSources)
	var ready sync.WaitGroup
	ready.Add(sharedTargetSources)
	for _, src := range sources {
		go func(srcIssue db.Issue) {
			ready.Done()
			<-start
			_, runErr := store.EditIssueAtomic(ctx, db.EditIssueAtomicParams{
				IssueID:                 srcIssue.ID,
				Actor:                   "worker",
				AddBlocks:               []int64{target.ID},
				ExpectedLinkProjectUIDs: map[int64]string{target.ID: project.UID},
			})
			errs <- runErr
		}(src)
	}
	ready.Wait()
	close(start)
	for range sharedTargetSources {
		require.NoError(t, <-errs)
	}

	targetAfter, err := store.IssueByID(ctx, target.ID)
	require.NoError(t, err)
	require.Equal(t, targetBefore.Revision+sharedTargetSources, targetAfter.Revision)
	require.Equal(t, deadlocksBefore, pgDatabaseDeadlocks(ctx, t, store),
		"concurrent shared-target EditIssueAtomic calls must record zero PostgreSQL deadlocks")
}
