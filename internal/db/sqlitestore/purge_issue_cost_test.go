package sqlitestore

import (
	"fmt"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

// TestPurgeIssue_PageBudget verifies that purging one issue seeks only that
// issue's events via existing indexes rather than scanning the whole events
// table.
func TestPurgeIssue_PageBudget(t *testing.T) {
	ctx := t.Context()
	d, project := seedPurgeProjectWithEvents(t, 1, 1_500)
	target, _, err := d.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID, Title: "Target issue", Author: "tester",
	})
	require.NoError(t, err)

	conn := pageCountingConn(t, d)
	_, err = conn.ExecContext(ctx, "BEGIN IMMEDIATE")
	require.NoError(t, err)
	defer func() { _, _ = conn.ExecContext(ctx, "ROLLBACK") }()

	cronPullPageFetches(t, conn, true)
	_, err = purgeCascade(ctx, conn, target, project.Name, "tester", nil, d.InstanceUID())
	require.NoError(t, err)
	pages := cronPullPageFetches(t, conn, false)
	t.Logf("purge 1 issue amid 1.5k unrelated events: %d page fetches", pages)
	require.LessOrEqual(t, pages, 300, "issue purge must use event indexes instead of scanning unrelated events")
}

// TestPurgeIssue_FlattenedEventCleanupBranches verifies all four top-level OR
// branches of purgeEventsCleanupWhere (issue_id, detached issue_uid,
// related_issue_id, detached related_issue_uid) plus retention of
// issue.links_changed and issue.commented peer events.
func TestPurgeIssue_FlattenedEventCleanupBranches(t *testing.T) {
	ctx := t.Context()
	d, err := Open(ctx, filepath.Join(t.TempDir(), "test.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, d.Close()) })
	project, err := d.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	target, _, err := d.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID, Title: "Target", Author: "tester",
	})
	require.NoError(t, err)
	peer, _, err := d.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID, Title: "Peer", Author: "tester",
	})
	require.NoError(t, err)

	insertEvent := func(uid string, issueID any, issueUID any, relID any, relUID any, evType string) int64 {
		t.Helper()
		res, err := d.ExecContext(ctx, `INSERT INTO events(
			uid, origin_instance_uid, project_id, project_name,
			issue_id, issue_uid, related_issue_id, related_issue_uid,
			type, actor, payload, hlc_physical_ms, hlc_counter, content_hash
		) VALUES (?, '01INST00000000000000000000', ?, ?, ?, ?, ?, ?, ?, 'tester', '{}', 10, 0, ?)`,
			uid, project.ID, project.Name, issueID, issueUID, relID, relUID, evType, fmt.Sprintf("%064s", uid))
		require.NoError(t, err)
		id, err := res.LastInsertId()
		require.NoError(t, err)
		return id
	}

	// Four events that MUST be deleted (one per OR branch; target's own
	// issue.created event already exercises the issue_id branch too).
	delIssueUID := insertEvent("01EV0000000000000000000001", nil, target.UID, nil, nil, "issue.updated")
	delRelID := insertEvent("01EV0000000000000000000002", peer.ID, peer.UID, target.ID, nil, "link.added")
	delRelUID := insertEvent("01EV0000000000000000000003", peer.ID, peer.UID, nil, target.UID, "link.added")

	// Two peer events referencing target that MUST be preserved (with
	// related_issue_id detached to NULL).
	keepLinksChanged := insertEvent("01EV0000000000000000000004", peer.ID, peer.UID, target.ID, target.UID, "issue.links_changed")
	keepCommented := insertEvent("01EV0000000000000000000005", peer.ID, peer.UID, target.ID, target.UID, "issue.commented")

	pl, err := d.PurgeIssue(ctx, target.ID, "tester", nil)
	require.NoError(t, err)
	require.Equal(t, int64(4), pl.EventCount) // issue.created + 3 inserted delete branches

	for _, deletedID := range []int64{delIssueUID, delRelID, delRelUID} {
		var count int
		require.NoError(t, d.QueryRowContext(ctx, `SELECT count(*) FROM events WHERE id = ?`, deletedID).Scan(&count))
		require.Zero(t, count, "event %d should have been deleted", deletedID)
	}
	for _, keptID := range []int64{keepLinksChanged, keepCommented} {
		var relID *int64
		var relUID string
		require.NoError(t, d.QueryRowContext(ctx, `SELECT related_issue_id, related_issue_uid FROM events WHERE id = ?`, keptID).Scan(&relID, &relUID))
		require.Nil(t, relID, "event %d should detach related_issue_id", keptID)
		require.Equal(t, target.UID, relUID, "event %d should retain related_issue_uid", keptID)
	}
}

func BenchmarkPurgeIssue(b *testing.B) {
	for _, historyEvents := range []int{2_000, 20_000} {
		b.Run(fmt.Sprintf("events=%d", historyEvents), func(b *testing.B) {
			ctx := b.Context()
			store, err := Open(ctx, filepath.Join(b.TempDir(), "bench.db"))
			require.NoError(b, err)
			b.Cleanup(func() { require.NoError(b, store.Close()) })
			project, err := store.CreateProject(ctx, "example-project")
			require.NoError(b, err)
			_, err = store.ExecContext(ctx, `WITH RECURSIVE n(x) AS (VALUES(1) UNION ALL SELECT x+1 FROM n WHERE x <= ?)
				INSERT INTO events(uid, origin_instance_uid, project_id, project_name, issue_id, issue_uid, type, actor, payload, hlc_physical_ms, hlc_counter, content_hash)
				SELECT printf('01EV%022d', x), '01INST00000000000000000000', ?, ?, NULL, printf('01OT%022d', x), 'issue.updated', 'tester', '{}', x, 0, printf('%064d', x) FROM n`,
				historyEvents, project.ID, project.Name)
			require.NoError(b, err)
			_, err = store.ExecContext(ctx, "ANALYZE events")
			require.NoError(b, err)

			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				b.StopTimer()
				target, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
					ProjectID: project.ID, Title: "Purge target", Author: "tester",
				})
				require.NoError(b, err)
				b.StartTimer()

				pl, err := store.PurgeIssue(ctx, target.ID, "tester", nil)
				require.NoError(b, err)
				require.Equal(b, int64(1), pl.EventCount)
			}
		})
	}
}
