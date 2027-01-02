package issueapi

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db/sqlitestore"
)

// BenchmarkDigestLargeHistory measures project digest latency and allocations
// across 1-day, 30-day, and 1-year windows as event history grows.
func BenchmarkDigestLargeHistory(b *testing.B) {
	now := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	const spanDays = 360
	bigBody := strings.Repeat("x", 2048)

	for _, issuesCount := range []int{2000, 16000} {
		b.Run(fmt.Sprintf("issues=%d", issuesCount), func(b *testing.B) {
			ctx := b.Context()
			store, err := sqlitestore.Open(ctx, filepath.Join(b.TempDir(), "bench.db"))
			require.NoError(b, err)
			b.Cleanup(func() { require.NoError(b, store.Close()) })
			project, err := store.CreateProject(ctx, "example-project")
			require.NoError(b, err)

			// Seed issues and 6 events per issue spread evenly across 360 days:
			// created, commented, updated, labeled, assigned, closed.
			// Use direct SQL seeding matching the canonical format so setup stays fast.
			start := now.Add(-spanDays * 24 * time.Hour)
			stepSec := int64(spanDays*24*3600) / int64(issuesCount)
			createdPayload := fmt.Sprintf(`{"title":"Task","body":%q,"labels":["bug"],"owner":"worker-a"}`, bigBody)
			commentPayload := fmt.Sprintf(`{"body":%q}`, bigBody)
			updatePayload := fmt.Sprintf(`{"body":{"from":"old","to":%q}}`, bigBody)
			labelPayload := `{"label":"triage"}`
			assignPayload := `{"owner":"worker-b"}`
			closePayload := fmt.Sprintf(`{"reason":"done","message":%q}`, bigBody)

			_, err = store.ExecContext(ctx, `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < ?)
INSERT INTO issues(uid, project_id, short_id, title, body, status, closed_reason, owner, author, created_at, updated_at, closed_at)
SELECT printf('01D5%022d', i), ?, printf('%06d', i), 'Task', 'body', 'closed', 'done', 'worker-b', 'worker-a',
       strftime('%Y-%m-%dT%H:%M:%S.000Z', datetime(?, '+' || ((i-1)*?) || ' seconds')),
       strftime('%Y-%m-%dT%H:%M:%S.000Z', datetime(?, '+' || ((i-1)*?) || ' seconds')),
       strftime('%Y-%m-%dT%H:%M:%S.000Z', datetime(?, '+' || ((i-1)*?) || ' seconds'))
  FROM n`,
				issuesCount, project.ID,
				start.Format(time.RFC3339), stepSec,
				start.Format(time.RFC3339), stepSec,
				start.Format(time.RFC3339), stepSec)
			require.NoError(b, err)

			baseHLC := start.UnixMilli()
			eventTypes := []struct {
				offset  int
				typ     string
				actor   string
				payload string
			}{
				{0, "issue.created", "worker-a", createdPayload},
				{1, "issue.commented", "worker-a", commentPayload},
				{2, "issue.updated", "worker-b", updatePayload},
				{3, "issue.labeled", "worker-b", labelPayload},
				{4, "issue.assigned", "worker-b", assignPayload},
				{5, "issue.closed", "worker-b", closePayload},
			}
			for _, ev := range eventTypes {
				_, err = store.ExecContext(ctx, `INSERT INTO events(
  uid, origin_instance_uid, project_id, project_name, issue_id, issue_uid,
  type, actor, payload, hlc_physical_ms, hlc_counter, content_hash, created_at)
SELECT printf('01E%d%022d', ?, i.id), ?, ?, ?, i.id, i.uid,
       ?, ?, ?, ? + i.id*10 + ?, 0, printf('%064d', i.id*10 + ?), i.created_at
  FROM issues i WHERE i.project_id = ?`,
					ev.offset, store.InstanceUID(), project.ID, project.Name,
					ev.typ, ev.actor, ev.payload, baseHLC, ev.offset, ev.offset, project.ID)
				require.NoError(b, err)
			}
			_, err = store.ExecContext(ctx, `ANALYZE`)
			require.NoError(b, err)

			config := httpd.Config{DB: store, InsecureReadonly: true}
			untilStr := now.Add(time.Minute).Format(time.RFC3339)
			for _, win := range []struct {
				name string
				days int
			}{
				{"1d", 1},
				{"30d", 30},
				{"365d", 365},
			} {
				sinceStr := now.Add(-time.Duration(win.days) * 24 * time.Hour).Format(time.RFC3339)
				b.Run(win.name, func(b *testing.B) {
					b.ReportAllocs()
					b.ResetTimer()
					for b.Loop() {
						resp, err := doDigest(ctx, config, project.ID, sinceStr, untilStr, nil)
						require.NoError(b, err)
						require.Positive(b, resp.Body.EventCount)
					}
				})
			}
		})
	}
}
