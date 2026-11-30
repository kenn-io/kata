package pgstore_test

import (
	"context"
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

func replaceParentOp(
	ctx context.Context,
	t *testing.T,
	store *pgstore.Store,
	projectID int64,
	child db.Issue,
	newParent db.Issue,
) func() error {
	t.Helper()
	oldParent, _, createErr := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: projectID, Title: "old-parent", Author: "worker",
	})
	require.NoError(t, createErr)
	oldLink, _, linkErr := store.CreateLinkAndEvent(ctx,
		db.CreateLinkParams{FromIssueID: child.ID, ToIssueID: oldParent.ID, Type: "parent", Author: "worker"},
		db.LinkEventParams{
			EventType: "issue.linked", EventIssueID: child.ID,
			FromShortID: child.ShortID, FromUID: child.UID,
			ToShortID: oldParent.ShortID, ToUID: oldParent.UID, Actor: "worker",
		},
	)
	require.NoError(t, linkErr)
	return func() error {
		_, runErr := store.ReplaceParentAndEvents(ctx, db.ReplaceParentAndEventsParams{
			ExpectedParentLinkID:  oldLink.ID,
			ExpectedParentIssueID: oldParent.ID,
			Link: db.CreateLinkParams{
				FromIssueID: child.ID, ToIssueID: newParent.ID, Type: "parent", Author: "worker",
			},
			UnlinkEvent: db.LinkEventParams{
				EventType: "issue.unlinked", EventIssueID: child.ID,
				FromShortID: child.ShortID, FromUID: child.UID,
				ToShortID: oldParent.ShortID, ToUID: oldParent.UID, Actor: "worker",
			},
			LinkEvent: db.LinkEventParams{
				EventType: "issue.linked", EventIssueID: child.ID,
				FromShortID: child.ShortID, FromUID: child.UID,
				ToShortID: newParent.ShortID, ToUID: newParent.UID, Actor: "worker",
			},
		})
		return runErr
	}
}

// TestSharedTargetLinkWritesDoNotDeadlockOnLockUpgrade pins that
// EditIssueAtomic and ReplaceParentAndEvents acquire FOR UPDATE on link targets
// upfront instead of taking FOR SHARE first and later upgrading to FOR UPDATE.
// With a shared-to-exclusive upgrade, holding FOR SHARE on the target while the
// write runs and then upgrading the holder's lock deadlocks with 40P01 (either
// failing the unretried holder or incrementing pg_stat_database deadlocks while
// withSerializableTx silently retries).
func TestSharedTargetLinkWritesDoNotDeadlockOnLockUpgrade(t *testing.T) {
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

	cases := []struct {
		name  string
		setup func(*testing.T, db.Issue, db.Issue) func() error
	}{
		{
			name: "EditIssueAtomic",
			setup: func(_ *testing.T, source, target db.Issue) func() error {
				return func() error {
					_, runErr := store.EditIssueAtomic(ctx, db.EditIssueAtomicParams{
						IssueID:                 source.ID,
						Actor:                   "worker",
						AddBlocks:               []int64{target.ID},
						ExpectedLinkProjectUIDs: map[int64]string{target.ID: project.UID},
					})
					return runErr
				}
			},
		},
		{
			name: "ReplaceParentAndEvents",
			setup: func(t *testing.T, child, newParent db.Issue) func() error {
				return replaceParentOp(ctx, t, store, project.ID, child, newParent)
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			source, _, createErr := store.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: project.ID, Title: tc.name + "-source", Author: "worker",
			})
			require.NoError(t, createErr)
			target, _, createErr := store.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: project.ID, Title: tc.name + "-shared-target", Author: "worker",
			})
			require.NoError(t, createErr)
			op := tc.setup(t, source, target)

			deadlocksBefore := pgDatabaseDeadlocks(ctx, t, store)

			// Hold FOR SHARE on target (modeling a concurrent reader/validator
			// before lock upgrade). The write must block trying to acquire FOR
			// UPDATE on target without taking FOR SHARE first, so upgrading
			// holder to FOR UPDATE completes cleanly with zero deadlocks.
			holder, beginErr := store.BeginTx(ctx, nil)
			require.NoError(t, beginErr)
			defer func() { _ = holder.Rollback() }()
			_, execErr := holder.ExecContext(ctx, `SELECT 1 FROM issues WHERE id = $1 FOR SHARE`, target.ID)
			require.NoError(t, execErr)

			opErrCh := make(chan error, 1)
			go func() {
				opErrCh <- op()
			}()

			select {
			case opErr := <-opErrCh:
				require.NoError(t, opErr)
				require.NoError(t, holder.Commit())
				t.Fatalf("%s completed while holder still held FOR SHARE on target", tc.name)
			case <-time.After(300 * time.Millisecond): //nolint:kennlint // deadlinetest: absence window; holder holds FOR SHARE on target, so the write stays blocked on FOR UPDATE
			}

			_, upgradeErr := holder.ExecContext(ctx,
				`UPDATE issues SET revision = revision + 1 WHERE id = $1`, target.ID)
			if upgradeErr == nil {
				upgradeErr = holder.Commit()
			}
			opErr := <-opErrCh

			assert.NoError(t, upgradeErr, "holder lock upgrade must not deadlock against %s", tc.name)
			assert.NoError(t, opErr, "%s must succeed after holder commits", tc.name)
			require.Equal(t, deadlocksBefore, pgDatabaseDeadlocks(ctx, t, store),
				"%s lock upgrade must record zero PostgreSQL deadlocks", tc.name)
		})
	}
}

// TestLinkWritesFollowProjectBeforeIssueLockOrder pins that EditIssueAtomic,
// CreateLinkAndEvent, DeleteLinkAndEvent, and ReplaceParentAndEvents lock
// involved projects FOR SHARE before locking issues FOR UPDATE, matching
// ImportBatch's project-before-issue lock order. Locking issues before projects
// causes a 40P01 deadlock against a transaction holding projects FOR UPDATE
// that then locks a target issue.
func TestLinkWritesFollowProjectBeforeIssueLockOrder(t *testing.T) {
	if testing.Short() {
		t.Skip("requires postgres testcontainer")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	dsn, cleanup := testenv.NewPostgresContainer(t, ctx)
	t.Cleanup(cleanup)

	store, err := pgstore.OpenWithConfig(ctx, dsn, pgstore.Config{
		Schema: "link_project_lock_order_store", SchemaMode: pgstore.SchemaModeBootstrap,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	project, err := store.CreateProject(ctx, "spoke-project")
	require.NoError(t, err)

	cases := []struct {
		name  string
		setup func(*testing.T, db.Issue, db.Issue) func() error
	}{
		{
			name: "EditIssueAtomic",
			setup: func(_ *testing.T, source, target db.Issue) func() error {
				return func() error {
					_, runErr := store.EditIssueAtomic(ctx, db.EditIssueAtomicParams{
						IssueID:                 source.ID,
						Actor:                   "worker",
						AddBlocks:               []int64{target.ID},
						ExpectedLinkProjectUIDs: map[int64]string{target.ID: project.UID},
					})
					return runErr
				}
			},
		},
		{
			name: "CreateLinkAndEvent",
			setup: func(_ *testing.T, source, target db.Issue) func() error {
				return func() error {
					_, _, runErr := store.CreateLinkAndEvent(ctx,
						db.CreateLinkParams{FromIssueID: source.ID, ToIssueID: target.ID, Type: "blocks", Author: "worker"},
						db.LinkEventParams{
							EventType: "issue.linked", EventIssueID: source.ID,
							FromShortID: source.ShortID, FromUID: source.UID,
							ToShortID: target.ShortID, ToUID: target.UID, Actor: "worker",
						},
					)
					return runErr
				}
			},
		},
		{
			name: "DeleteLinkAndEvent",
			setup: func(t *testing.T, source, target db.Issue) func() error {
				t.Helper()
				link, _, linkErr := store.CreateLinkAndEvent(ctx,
					db.CreateLinkParams{FromIssueID: source.ID, ToIssueID: target.ID, Type: "blocks", Author: "worker"},
					db.LinkEventParams{
						EventType: "issue.linked", EventIssueID: source.ID,
						FromShortID: source.ShortID, FromUID: source.UID,
						ToShortID: target.ShortID, ToUID: target.UID, Actor: "worker",
					},
				)
				require.NoError(t, linkErr)
				return func() error {
					_, runErr := store.DeleteLinkAndEvent(ctx, link, db.LinkEventParams{
						EventType: "issue.unlinked", EventIssueID: source.ID,
						FromShortID: source.ShortID, FromUID: source.UID,
						ToShortID: target.ShortID, ToUID: target.UID, Actor: "worker",
					})
					return runErr
				}
			},
		},
		{
			name: "ReplaceParentAndEvents",
			setup: func(t *testing.T, child, newParent db.Issue) func() error {
				return replaceParentOp(ctx, t, store, project.ID, child, newParent)
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			source, _, createErr := store.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: project.ID, Title: tc.name + "-source", Author: "worker",
			})
			require.NoError(t, createErr)
			target, _, createErr := store.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: project.ID, Title: tc.name + "-target", Author: "worker",
			})
			require.NoError(t, createErr)
			op := tc.setup(t, source, target)

			deadlocksBefore := pgDatabaseDeadlocks(ctx, t, store)

			// Hold projects FOR UPDATE (modeling ImportBatch's first lock).
			// The link write must block on projects FOR SHARE before taking any
			// issue lock so locking target FOR UPDATE in projectHolder succeeds
			// with zero deadlocks.
			projectHolder, beginErr := store.BeginTx(ctx, nil)
			require.NoError(t, beginErr)
			defer func() { _ = projectHolder.Rollback() }()
			_, execErr := projectHolder.ExecContext(ctx,
				`SELECT 1 FROM projects WHERE id = $1 FOR UPDATE`, project.ID)
			require.NoError(t, execErr)

			opErrCh := make(chan error, 1)
			go func() {
				opErrCh <- op()
			}()

			select {
			case opErr := <-opErrCh:
				require.NoError(t, opErr)
				require.NoError(t, projectHolder.Commit())
				t.Fatalf("%s completed while projectHolder held projects FOR UPDATE", tc.name)
			case <-time.After(300 * time.Millisecond): //nolint:kennlint // deadlinetest: absence window; projectHolder holds projects FOR UPDATE, so the link write stays blocked on projects FOR SHARE
			}

			_, issueLockErr := projectHolder.ExecContext(ctx,
				`SELECT 1 FROM issues WHERE id = $1 FOR UPDATE`, target.ID)
			if issueLockErr == nil {
				issueLockErr = projectHolder.Commit()
			}
			opErr := <-opErrCh

			assert.NoError(t, issueLockErr, "project-first holder must lock target issue without deadlocking against %s", tc.name)
			assert.NoError(t, opErr, "%s must succeed after project-first holder commits", tc.name)
			require.Equal(t, deadlocksBefore, pgDatabaseDeadlocks(ctx, t, store),
				"%s against project-first holder must record zero PostgreSQL deadlocks", tc.name)
		})
	}
}
