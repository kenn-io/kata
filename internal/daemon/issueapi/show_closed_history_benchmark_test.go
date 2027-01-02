package issueapi

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
)

// BenchmarkShowClosedIssueHistory shows a closed issue whose history holds many
// 13 KB metadata edits. The cost must not rise with their number.
func BenchmarkShowClosedIssueHistory(b *testing.B) {
	for _, count := range []int{1000, 20000} {
		b.Run(fmt.Sprintf("edits=%d", count), func(b *testing.B) {
			ctx := b.Context()
			store, err := sqlitestore.Open(ctx, filepath.Join(b.TempDir(), "bench.db"))
			require.NoError(b, err)
			b.Cleanup(func() { require.NoError(b, store.Close()) })
			project, err := store.CreateProject(ctx, "example-project")
			require.NoError(b, err)
			issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Shared table", Author: "worker"})
			require.NoError(b, err)
			issue, _, _, err = store.CloseIssue(ctx, issue.ID, "done", "worker", "Finished", nil)
			require.NoError(b, err)
			payload := `{"diff":{"table.row":{"from":null,"to":"` + strings.Repeat("x", 13000) + `"}}}`
			_, err = store.ExecContext(ctx, `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < ?)
 INSERT INTO events(uid,origin_instance_uid,project_id,project_name,issue_id,issue_uid,type,actor,payload,hlc_physical_ms,hlc_counter,content_hash)
 SELECT printf('01M6%022d',i), ?, ?, ?, ?, ?, 'issue.metadata_updated', 'worker', ?, ?+i, 0, printf('%064d',i) FROM n`,
				count, store.InstanceUID(), project.ID, project.Name, issue.ID, issue.UID, payload, issue.UpdatedAt.UnixMilli())
			require.NoError(b, err)
			config := httpd.Config{DB: store, InsecureReadonly: true}
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				shown, err := HydrateShowIssueResponse(ctx, config, issue, false)
				require.NoError(b, err)
				require.NotEmpty(b, shown.Body.CloseEventUID)
			}
		})
	}
}
