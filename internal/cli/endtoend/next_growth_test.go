package endtoend

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli/realdaemon"
)

// BenchmarkNextReady measures allocations and throughput of `kata next` across
// queue sizes. Each store's TestReadyPriorityUsesOrderedIndexes covers SQL
// scans and sorts in unit tests.
func BenchmarkNextReady(b *testing.B) {
	for _, all := range []bool{false, true} {
		scope := "project"
		if all {
			scope = "all"
		}
		for _, size := range []int{1000, 10000} {
			b.Run(fmt.Sprintf("%s/%d", scope, size), func(b *testing.B) {
				env, dir, projectID := realdaemon.SetupCLIWorkspace(b)
				_, err := env.DB.ExecContext(b.Context(), `WITH RECURSIVE n(x) AS (
    VALUES(1) UNION ALL SELECT x+1 FROM n WHERE x<?
)
INSERT INTO issues(uid,project_id,short_id,title,author,priority,updated_at)
SELECT printf('%026d',x),?,substr(printf('%026d',x),-4),'ordinary ready issue','tester',3,'2026-01-02T00:00:00Z'
FROM n`, size, projectID)
				require.NoError(b, err)
				args := []string{"next", "--json"}
				if all {
					args = append(args, "--all")
				}
				b.ReportAllocs()
				for b.Loop() {
					var out string
					if all {
						out = realdaemon.RequireCmdOutput(b, env, args...)
					} else {
						out = realdaemon.RunCLI(b, env, dir, args...)
					}
					require.Contains(b, out, `"issue":{`)
				}
			})
		}
	}
}
