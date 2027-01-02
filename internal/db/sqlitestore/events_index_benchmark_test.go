package sqlitestore_test

import (
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
)

// BenchmarkEventsAfterRareType measures project-scoped event listing with a
// rare type filter and a common type filter as project history grows.
func BenchmarkEventsAfterRareType(b *testing.B) {
	for _, count := range []int{10000, 100000} {
		b.Run(fmt.Sprintf("events=%d", count), func(b *testing.B) {
			ctx := b.Context()
			store, err := sqlitestore.Open(ctx, filepath.Join(b.TempDir(), "bench.db"))
			require.NoError(b, err)
			b.Cleanup(func() { require.NoError(b, store.Close()) })
			project, err := store.CreateProject(ctx, "example-project")
			require.NoError(b, err)
			issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: project.ID, Title: "Target", Author: "worker",
			})
			require.NoError(b, err)

			baseHLC := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC).UnixMilli()
			_, err = store.ExecContext(ctx, `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < ?)
INSERT INTO events(
  uid, origin_instance_uid, project_id, project_name, issue_id, issue_uid,
  type, actor, payload, hlc_physical_ms, hlc_counter, content_hash, created_at)
SELECT printf('01R1%022d', i), ?, ?, ?, ?, ?,
       CASE WHEN i IN (?, ?) THEN 'issue.reopened' ELSE 'issue.commented' END,
       'worker', '{"body":"hello"}', ? + i, 0, printf('%064d', i), '2026-06-01T00:00:00.000Z'
  FROM n`,
				count, store.InstanceUID(), project.ID, project.Name, issue.ID, issue.UID,
				count/2, count-1, baseHLC)
			require.NoError(b, err)
			_, err = store.ExecContext(ctx, `ANALYZE`)
			require.NoError(b, err)

			hwm, err := store.MaxEventID(ctx)
			require.NoError(b, err)

			b.Run("rare_type_prefix", func(b *testing.B) {
				params := db.EventsAfterParams{
					ProjectID:  project.ID,
					ThroughID:  hwm,
					TypeFilter: db.EventTypeFilter{Prefixes: []string{"issue.reopened"}},
					Limit:      50,
				}
				b.ReportAllocs()
				b.ResetTimer()
				for b.Loop() {
					got, err := store.EventsAfter(ctx, params)
					require.NoError(b, err)
					require.Len(b, got, 2)
				}
			})

			b.Run("common_type_prefix", func(b *testing.B) {
				params := db.EventsAfterParams{
					ProjectID:  project.ID,
					ThroughID:  hwm,
					TypeFilter: db.EventTypeFilter{Prefixes: []string{"issue.commented"}},
					Limit:      50,
				}
				b.ReportAllocs()
				b.ResetTimer()
				for b.Loop() {
					got, err := store.EventsAfter(ctx, params)
					require.NoError(b, err)
					require.Len(b, got, 50)
				}
			})

			b.Run("write_comment", func(b *testing.B) {
				b.ReportAllocs()
				b.ResetTimer()
				for b.Loop() {
					_, _, err := store.CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Author: "worker", Body: "benchmark note"})
					require.NoError(b, err)
				}
			})
		})
	}
}
